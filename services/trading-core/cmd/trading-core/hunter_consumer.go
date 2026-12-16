package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AGR55/QvaApp/services/shared/decimal"
	"github.com/AGR55/QvaApp/services/trading-core/internal/core"
	"github.com/AGR55/QvaApp/services/trading-core/internal/handoff"
	"github.com/AGR55/QvaApp/services/trading-core/internal/magda"
	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/postgres"
	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/qvapay"
	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/vault"
	"github.com/AGR55/QvaApp/services/trading-core/internal/runtimeconfig"
)

type hunterConsumer struct {
	pool *pgxpool.Pool
	// configMu protege config y configErr: reloadRuntime reemplaza el snapshot
	// mientras consume lo lee desde otro goroutine.
	configMu          sync.RWMutex
	config            core.Config
	configErr         error
	runtime           runtimeConfigLoader
	runtimeAt         atomic.Int64
	runtimeVersion    atomic.Int64
	logger            *slog.Logger
	worker            string
	magda             *magda.Bridge
	partnerFiat       partnerFiatSource
	coverer           *magda.Coverer
	handoff           *handoffService
	fiatWake          chan struct{}
	lastPublishedFiat atomic.Value
	shadowRepo        *postgres.ShadowRepository
	operationRepo     *postgres.CoreOperationRepository
	localOps          *postgres.LocalOperationRepository
	processed         atomic.Uint64
	allowed           atomic.Uint64
	blocked           atomic.Uint64
	executions        atomic.Uint64
	operations        atomic.Uint64
	failed            atomic.Uint64
	pending           atomic.Int64
	applied           atomic.Uint64
	trader            *autoTrader
	reconciler        *operationReconciler
	exclusions        *postgres.OfferExclusionRepository
	notifier          *operationNotifier
	notifications     *notificationDispatcher
	decisions         *decisionWriter
	applyQueue        chan executionTask
	chat              operationChat
	identityMu        sync.Mutex
	ownerUUID         string

	ingestQueue chan candidateIngest
	ingestMu    sync.Mutex

	excludedMu sync.RWMutex
	excluded   map[string]struct{}
	excludedAt time.Time

	rejectedMu          sync.Mutex
	rejected            map[string]time.Time
	requirementsBlocked map[string]time.Time

	applyCooldownUntil atomic.Int64
	applyCooldownCount atomic.Uint64

	blockedNotifyMu sync.Mutex
	blockedNotified map[string]time.Time

	balanceMu    sync.Mutex
	balanceValue decimal.Value
	balanceAt    time.Time

	controlMu        sync.Mutex
	controlAt        time.Time
	controlPaused    bool
	controlEmergency bool
	usageMu          sync.Mutex
	usageValue       core.Usage
	usageAt          time.Time
}

type executionTask struct {
	eventID  string
	payload  hunterPayload
	amount   decimal.Value
	receive  decimal.Value
	flexible bool
}

type hunterPayload struct {
	OfferUUID string `json:"offerUuid"`
	Coin      string `json:"coin"`
	Side      string `json:"side"`
	Decision  string `json:"decision"`
	Amount    string `json:"amount"`
	Receive   string `json:"receive"`
	Rate      string `json:"rate"`
	// Metadatos de ofertas por rango: el core dimensiona el importe antes de
	// decidir en vez de aplicar el total publicado.
	OfferKind        string `json:"offerKind,omitempty"`
	Available        string `json:"available,omitempty"`
	OrderMin         string `json:"orderMin,omitempty"`
	OrderMax         string `json:"orderMax,omitempty"`
	OfferType        string `json:"offerType,omitempty"`
	CounterpartyID   string `json:"counterpartyId,omitempty"`
	CounterpartyName string `json:"counterpartyName,omitempty"`
	ObservedAt       int64  `json:"observedAt"`
	Source           string `json:"source,omitempty"`
	// ReceivedAt es cuándo el hunter recibió la oferta del feed (epoch ms).
	ReceivedAt int64 `json:"receivedAt,omitempty"`
	// EventID lo asigna el hunter para el camino directo sin BD.
	EventID string `json:"eventId,omitempty"`
}

func newHunterConsumer(pool *pgxpool.Pool, logger *slog.Logger) *hunterConsumer {
	worker := strings.TrimSpace(os.Getenv("HUNTER_CONSUMER_WORKER"))
	if worker == "" {
		worker = "trading-core"
	}
	config, configErr := core.LoadConfig(envOrDefault("CORE_CONFIG_FILE", "/config/core-config.json"))
	if configErr != nil {
		logger.Warn("configuración core no disponible; el consumidor fallará eventos", "error", configErr)
	}
	consumer := &hunterConsumer{
		pool: pool, logger: logger, worker: worker, config: config,
		configErr: configErr, runtime: &runtimeconfig.Repository{Pool: pool},
		shadowRepo:    postgres.NewShadowRepository(pool),
		operationRepo: postgres.NewCoreOperationRepository(pool),
		localOps:      postgres.NewLocalOperationRepository(pool),
	}
	consumer.applyQueue = make(chan executionTask, 1024)
	consumer.ingestQueue = make(chan candidateIngest, 512)
	consumer.fiatWake = make(chan struct{}, 1)
	consumer.rejected = map[string]time.Time{}
	consumer.requirementsBlocked = map[string]time.Time{}
	consumer.blockedNotified = map[string]time.Time{}
	consumer.trader = buildAutoTrader(logger)
	consumer.notifier = newOperationNotifier()
	consumer.notifications = newNotificationDispatcher(consumer.notifier, logger)
	consumer.decisions = newDecisionWriter(logger)
	consumer.exclusions = postgres.NewOfferExclusionRepository(pool)
	if consumer.trader != nil {
		// El mensaje al chat P2P no debe retrasar el aviso al administrador ni
		// retener al worker de apply mientras QvaPay responde.
		consumer.trader.onApplied = func(ctx context.Context, operationID, offerUUID, orderUUID, offerType string) {
			go consumer.sendApplyMessage(ctx, operationID, offerUUID, orderUUID, offerType)
		}
	}
	if token, ok := decryptQvaToken(logger); ok {
		if reader, err := qvapay.New(envOrDefault("QVAPAY_API_BASE_URL", "https://api.qvapay.com"), token); err == nil {
			consumer.reconciler = &operationReconciler{
				pool: pool, reader: reader, repo: consumer.operationRepo,
				localOps:       consumer.localOps,
				fiat:           &runtimeconfig.Repository{Pool: pool},
				exclusions:     consumer.exclusions,
				logger:         logger,
				runtimeRefresh: consumer.invalidateAfterFiat,
				usageRefresh:   consumer.invalidateUsage,
			}
			logger.Info("conciliador QvaPay habilitado")
		} else {
			logger.Warn("conciliador QvaPay deshabilitado", "error", err)
		}
		if chatClient, err := qvapay.NewChatClient(
			envOrDefault("QVAPAY_API_BASE_URL", "https://api.qvapay.com"), token,
		); err == nil {
			consumer.chat = chatClient
		} else {
			logger.Warn("chat P2P deshabilitado: no se enviará el mensaje automático", "error", err)
		}
	}
	return consumer
}

// operationChat aísla el envío del mensaje automático para poder probarlo.
type operationChat interface {
	SendChat(ctx context.Context, offerUUID, order, message string) (qvapay.ChatMessage, error)
}

type runtimeConfigLoader interface {
	Load(ctx context.Context) (runtimeconfig.Config, int64, error)
}

type partnerFiatSource interface {
	PartnerFiat(coin string) decimal.Value
}

// sendApplyMessage publica en el chat P2P el mensaje configurado desde la web
// justo después de una aplicación real confirmada.
func (consumer *hunterConsumer) sendApplyMessage(
	ctx context.Context,
	operationID, offerUUID, orderUUID, offerType string,
) {
	if consumer == nil || consumer.chat == nil {
		return
	}
	config, _, err := consumer.runtime.Load(ctx)
	if err != nil {
		if consumer.logger != nil {
			consumer.logger.Warn("no se pudo leer el mensaje automático configurado",
				"operation_id", operationID, "offer_uuid", offerUUID, "error", err)
		}
		return
	}
	message := strings.TrimSpace(config.Automation.WelcomeMessage)
	if message == "" {
		return
	}
	message = appendApplyInstructions(message, offerType)
	if runes := []rune(message); len(runes) > 599 {
		message = string(runes[:599])
	}
	sendCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	sent, sendErr := consumer.chat.SendChat(sendCtx, offerUUID, orderUUID, message)
	if sendErr != nil {
		if consumer.logger != nil {
			consumer.logger.Warn("no se pudo enviar el mensaje automático al chat P2P",
				"operation_id", operationID, "offer_uuid", offerUUID, "error", sendErr)
		}
		if consumer.notifications != nil {
			consumer.notifications.Enqueue(ctx, fmt.Sprintf(
				"⚠️ La operación %s se aplicó, pero no se pudo enviar el mensaje automático al chat P2P.",
				offerUUID), "apply-chat:"+offerUUID)
		} else if consumer.notifier != nil {
			_ = consumer.notifier.Send(ctx, fmt.Sprintf(
				"⚠️ La operación %s se aplicó, pero no se pudo enviar el mensaje automático al chat P2P.",
				offerUUID), "apply-chat:"+offerUUID)
		}
		return
	}
	if consumer.logger != nil {
		consumer.logger.Info("mensaje automático enviado al chat P2P",
			"operation_id", operationID, "offer_uuid", offerUUID,
			"order_uuid", orderUUID, "message_id", sent.ID)
	}
}

// appendApplyInstructions añade al saludo las instrucciones operativas de la
// operación sin superar el límite de 599 caracteres del chat P2P.
func appendApplyInstructions(message, offerType string) string {
	suffix := "Cuando realices el pago, márcalo en QvaPay. Al finalizar, recuerda valorar."
	if strings.EqualFold(strings.TrimSpace(offerType), "sell") {
		// Mi compra: la contraparte vende QUSD. Sólo esta operación permite
		// cancelación automática por petición en el chat.
		suffix = "Si deseas cancelar, escribe «cancelar» en este chat; la cancelación requiere confirmación. Realizaré el pago y lo marcaré en QvaPay. Al finalizar, recuerda valorar."
	}
	lower := strings.ToLower(message)
	if strings.Contains(lower, strings.ToLower(suffix)) {
		return message
	}
	addition := "\n\n" + suffix
	base := []rune(message)
	additionRunes := []rune(addition)
	if len(base)+len(additionRunes) > 599 {
		keep := 599 - len(additionRunes)
		if keep < 0 {
			keep = 0
		}
		if len(base) > keep {
			base = base[:keep]
		}
	}
	return string(base) + addition
}

func decryptQvaToken(logger *slog.Logger) (string, bool) {
	tokenCipher := strings.TrimSpace(os.Getenv("QVA_TOKEN_CIPHERTEXT"))
	key := strings.TrimSpace(os.Getenv("LOCAL_ENCRYPTION_KEY"))
	if tokenCipher == "" || key == "" {
		return "", false
	}
	vaultClient, err := vault.New(key)
	if err != nil {
		logger.Warn("token QvaPay no disponible: clave inválida", "error", err)
		return "", false
	}
	token, err := vaultClient.Decrypt(tokenCipher)
	if err != nil {
		logger.Warn("token QvaPay no disponible: descifrado falló", "error", err)
		return "", false
	}
	return token, true
}

func buildAutoTrader(logger *slog.Logger) *autoTrader {
	enabled, _ := strconv.ParseBool(strings.TrimSpace(os.Getenv("CORE_AUTOTRADE")))
	if !enabled {
		return nil
	}
	dryRun := true
	if raw := strings.TrimSpace(os.Getenv("CORE_AUTOTRADE_DRY_RUN")); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			logger.Warn("CORE_AUTOTRADE_DRY_RUN inválido; se usa true", "error", err)
		} else {
			dryRun = parsed
		}
	}
	trader := &autoTrader{dryRun: dryRun, logger: logger}
	if dryRun {
		logger.Info("autotrade habilitado en dry-run")
		return trader
	}
	token, ok := decryptQvaToken(logger)
	if !ok {
		logger.Warn("autotrade live deshabilitado: token no disponible")
		return nil
	}
	client := qvapay.NewMutationClient(envOrDefault("QVAPAY_API_BASE_URL", "https://api.qvapay.com"), token)
	client.Enable()
	trader.executor = &qvapayTradeExecutor{client: client}
	logger.Info("autotrade LIVE habilitado")
	return trader
}

func (consumer *hunterConsumer) run(ctx context.Context) {
	repository := postgres.NewHunterEventRepository(consumer.pool)
	if reset, err := repository.ResetClaimed(ctx, postgres.NowMS()); err != nil {
		consumer.logger.Warn("no se pudieron liberar eventos reclamados", "error", err)
	} else if reset > 0 {
		consumer.logger.Warn("eventos reclamados devueltos a la cola", "count", reset)
	}
	consumer.refreshBalance(ctx)
	consumer.refreshExclusions(ctx)
	if consumer.magda != nil {
		go consumer.magda.Run(ctx)
		fiatRepo := &runtimeconfig.Repository{Pool: consumer.pool}
		coverer := magda.NewCoverer(
			consumer.magda,
			fiatRepo,
			newPostgresCoverStore(consumer.pool),
			consumer.logger,
			consumer.notifyMagda,
		)
		coverer.SetLocalReader(fiatRepo)
		if err := coverer.Load(ctx); err != nil {
			consumer.logger.Warn("no se pudieron recuperar coberturas fiat pendientes", "error", err)
		}
		coverer.SetOnCredit(consumer.invalidateAfterFiat)
		consumer.coverer = coverer
		if consumer.reconciler != nil {
			consumer.reconciler.coverage = coverer
		}
		go coverer.Run(ctx)
		handoffService := newHandoffService(
			consumer.magda,
			postgres.NewOfferHandoffRepository(consumer.pool),
			consumer.exclusions,
			consumer.refreshExclusions,
			consumer.notifyMagda,
			consumer.logger,
		)
		consumer.handoff = handoffService
		go handoffService.Run(ctx)
		go consumer.runFiatPublisher(ctx)
	}
	go consumer.runBalanceRefresher(ctx)
	go consumer.runExclusionLoop(ctx)
	go consumer.runtimeRefreshLoop(ctx)
	if consumer.decisions != nil {
		go consumer.decisions.run(ctx)
	}
	go consumer.runIngest(ctx)
	if consumer.notifications != nil {
		go consumer.notifications.Run(ctx)
	}
	// Recupera reserved/submitted antes de arrancar el conciliador para que
	// este encuentre ya marcadas como inciertas las enviadas sin confirmar.
	consumer.recoverStaleOperations(ctx)
	if consumer.reconciler != nil {
		go consumer.reconciler.loop(ctx)
	}
	if consumer.trader != nil {
		workers := applyConcurrency()
		for index := 0; index < workers; index++ {
			go consumer.applyWorker(ctx)
		}
		consumer.logger.Info("ejecución de applies en paralelo", "workers", workers)
	}
	wake := make(chan struct{}, 1)
	if databaseURL := strings.TrimSpace(os.Getenv("DATABASE_URL")); databaseURL != "" {
		go listenHunterEvents(ctx, databaseURL, wake, consumer.logger)
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	lastPending := time.Time{}
	for {
		consumer.reloadRuntime(ctx, time.Now())
		events, err := repository.Claim(ctx, consumer.worker, postgres.NowMS(), 500)
		if err != nil {
			if ctx.Err() == nil {
				consumer.logger.Warn("claim de hunter_events falló", "error", err)
			}
		} else {
			for _, event := range events {
				consumer.consume(ctx, repository, event)
			}
		}
		if time.Since(lastPending) > 5*time.Second {
			lastPending = time.Now()
			if pending, err := repository.Pending(ctx); err == nil {
				consumer.pending.Store(pending)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-ticker.C:
		}
	}
}

func applyConcurrency() int {
	raw := strings.TrimSpace(os.Getenv("CORE_APPLY_CONCURRENCY"))
	if raw == "" {
		return 6
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 1 {
		return 6
	}
	if value > 6 {
		return 6
	}
	return value
}

// defaultFastApplyMS evita la relectura remota en eventos recién recibidos.
// La relectura añade una llamada a QvaPay justo antes de la mutación y amplía
// la ventana en la que otro bot puede tomar la oferta. QvaPay sigue validando
// la aplicación de forma autoritativa.
const defaultFastApplyMS = 1500

func fastApplyWindow() time.Duration {
	raw := strings.TrimSpace(os.Getenv("CORE_FAST_APPLY_MS"))
	if raw == "" {
		return time.Duration(defaultFastApplyMS) * time.Millisecond
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 || value > 5000 {
		return time.Duration(defaultFastApplyMS) * time.Millisecond
	}
	return time.Duration(value) * time.Millisecond
}

const (
	rejectedOfferTTL     = 5 * time.Minute
	requirementsBlockTTL = 30 * time.Minute
)

func definitiveEligibilityReason(reason string) bool {
	reason = strings.ToLower(reason)
	return strings.Contains(reason, "requisitos") ||
		strings.Contains(reason, "vip") ||
		strings.Contains(reason, "propia")
}

func definitiveApplyRejection(err error) bool {
	var mutationError *qvapay.MutationError
	if !errors.As(err, &mutationError) {
		return false
	}
	if isQvaPayApplicationLimit(mutationError) {
		// Es un límite temporal de la cuenta, no una oferta inválida: no se
		// debe marcar la oferta como rechazada ni impedir reintentarla.
		return false
	}
	switch mutationError.Status {
	case 400, 403, 409, 422:
		return true
	default:
		return false
	}
}

func isQvaPayApplicationLimit(err *qvapay.MutationError) bool {
	if err == nil || err.Status != 400 {
		return false
	}
	body := strings.ToLower(err.Body)
	return strings.Contains(body, "más de 10 ofertas") ||
		strings.Contains(body, "mas de 10 ofertas") ||
		strings.Contains(body, "more than 10 offers")
}

func (consumer *hunterConsumer) markRequirementsBlocked(uuid string) {
	if consumer == nil || strings.TrimSpace(uuid) == "" {
		return
	}
	now := time.Now()
	consumer.rejectedMu.Lock()
	defer consumer.rejectedMu.Unlock()
	if consumer.requirementsBlocked == nil {
		consumer.requirementsBlocked = map[string]time.Time{}
	}
	if len(consumer.requirementsBlocked) >= 1024 {
		for key, expiry := range consumer.requirementsBlocked {
			if now.After(expiry) {
				delete(consumer.requirementsBlocked, key)
			}
		}
		if len(consumer.requirementsBlocked) >= 1024 {
			clear(consumer.requirementsBlocked)
		}
	}
	if consumer.rejected == nil {
		consumer.rejected = map[string]time.Time{}
	}
	consumer.requirementsBlocked[uuid] = now.Add(requirementsBlockTTL)
	consumer.rejected[uuid] = now.Add(requirementsBlockTTL)
}

func (consumer *hunterConsumer) offerRequirementsBlocked(uuid string, now time.Time) bool {
	if consumer == nil || strings.TrimSpace(uuid) == "" {
		return false
	}
	consumer.rejectedMu.Lock()
	defer consumer.rejectedMu.Unlock()
	expiry, ok := consumer.requirementsBlocked[uuid]
	if !ok {
		return false
	}
	if now.Before(expiry) {
		return true
	}
	delete(consumer.requirementsBlocked, uuid)
	return false
}

func (consumer *hunterConsumer) markOfferRejected(uuid string) {
	if consumer == nil || strings.TrimSpace(uuid) == "" {
		return
	}
	now := time.Now()
	consumer.rejectedMu.Lock()
	defer consumer.rejectedMu.Unlock()
	if consumer.rejected == nil {
		consumer.rejected = map[string]time.Time{}
	}
	if len(consumer.rejected) >= 1024 {
		for key, expiry := range consumer.rejected {
			if now.After(expiry) {
				delete(consumer.rejected, key)
			}
		}
		if len(consumer.rejected) >= 1024 {
			clear(consumer.rejected)
		}
	}
	consumer.rejected[uuid] = now.Add(rejectedOfferTTL)
}

func (consumer *hunterConsumer) offerRecentlyRejected(uuid string, now time.Time) bool {
	if consumer == nil || strings.TrimSpace(uuid) == "" {
		return false
	}
	consumer.rejectedMu.Lock()
	defer consumer.rejectedMu.Unlock()
	expiry, ok := consumer.rejected[uuid]
	if !ok {
		return false
	}
	if now.Before(expiry) {
		return true
	}
	delete(consumer.rejected, uuid)
	return false
}

func (consumer *hunterConsumer) canSkipRemoteRead(payload hunterPayload, now time.Time, window time.Duration) bool {
	if window <= 0 || payload.ObservedAt <= 0 {
		return false
	}
	if consumer.offerRecentlyRejected(payload.OfferUUID, now) ||
		consumer.offerRequirementsBlocked(payload.OfferUUID, now) {
		return false
	}
	age := now.Sub(time.UnixMilli(payload.ObservedAt))
	if age < 0 {
		age = 0
	}
	return age <= window
}

func (consumer *hunterConsumer) applyWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case task := <-consumer.applyQueue:
			started := time.Now()
			reason := ""
			if consumer.isOfferExcluded(ctx, task.payload.OfferUUID) {
				reason = "Oferta excluida por cancelación manual"
			}
			if reason == "" && consumer.applyCooldownActive(time.Now()) {
				reason = "Cortafuegos temporal: QvaPay limitó las aplicaciones activas"
			}
			if reason == "" && consumer.offerRequirementsBlocked(task.payload.OfferUUID, time.Now()) {
				reason = "Oferta bloqueada: requisitos de la contraparte no cumplidos"
			}
			if reason == "" && !consumer.canApplyNow(ctx, task.payload, controlWorkerMaxAge) {
				reason = "cacería pausada, control runtime no disponible o cotización vencida"
			}
			canMS := time.Since(started).Milliseconds()
			fastPath := consumer.canSkipRemoteRead(task.payload, time.Now(), fastApplyWindow())
			eligibleMS := int64(0)
			if reason == "" && !fastPath && consumer.trader != nil && !consumer.trader.dryRun {
				eligibleStarted := time.Now()
				var eligible bool
				eligible, reason = consumer.offerStillEligible(ctx, task)
				eligibleMS = time.Since(eligibleStarted).Milliseconds()
				if eligible {
					reason = ""
				} else if reason != "" {
					if definitiveEligibilityReason(reason) {
						consumer.markRequirementsBlocked(task.payload.OfferUUID)
					} else {
						consumer.markOfferRejected(task.payload.OfferUUID)
					}
				}
			}
			if reason == "" && consumer.isOfferExcluded(ctx, task.payload.OfferUUID) {
				reason = "Oferta traspasada a Magda o excluida"
			}
			if reason != "" {
				consumer.logger.Warn("apply omitido", "event_id", task.eventID,
					"offer_uuid", task.payload.OfferUUID, "reason", reason,
					"source", task.payload.Source, "fast_path", fastPath,
					"can_ms", canMS, "eligible_ms", eligibleMS,
					"total_ms", time.Since(started).Milliseconds())
				if _, err := consumer.operationRepo.Transition(ctx, task.eventID, core.StateRejected, postgres.NowMS()); err != nil {
					consumer.logger.Warn("no se pudo cerrar operación bloqueada por pausa", "event_id", task.eventID, "error", err)
				}
				consumer.invalidateUsage()
				continue
			}
			executeStarted := time.Now()
			trace := &applyTrace{}
			offerType := task.payload.OfferType
			if offerType == "" {
				switch task.payload.Side {
				case "buy":
					offerType = "sell"
				case "sell":
					offerType = "buy"
				}
			}
			state, err := consumer.trader.Execute(
				withApplyTrace(ctx, trace), consumer.operationRepo, task.eventID, task.payload.OfferUUID,
				task.amount, task.flexible, offerType)
			executeMS := time.Since(executeStarted).Milliseconds()
			timing := trace.snapshot(task.payload.ReceivedAt)
			if err != nil {
				var mutationError *qvapay.MutationError
				isMutation := errors.As(err, &mutationError)
				switch {
				case isMutation && mutationError.Status == 403:
					consumer.markRequirementsBlocked(task.payload.OfferUUID)
				case isMutation && isQvaPayApplicationLimit(mutationError):
					consumer.startApplyCooldown(time.Now(), applyLimitCooldown)
				case definitiveApplyRejection(err):
					consumer.markOfferRejected(task.payload.OfferUUID)
				}
				consumer.logger.Warn("autotrade falló", "event_id", task.eventID, "error", err,
					"fast_path", fastPath, "eligible_ms", eligibleMS, "execute_ms", executeMS,
					"receive_to_dispatch_ms", timing.receiveToDispatchMS, "conn_reused", timing.connReused)
			} else if state == core.StateConfirmed {
				consumer.applied.Add(1)
				consumer.logger.Info("apply confirmado",
					"event_id", task.eventID, "offer_uuid", task.payload.OfferUUID,
					"source", task.payload.Source, "fast_path", fastPath,
					"can_ms", canMS, "eligible_ms", eligibleMS, "execute_ms", executeMS,
					"receive_to_dispatch_ms", timing.receiveToDispatchMS,
					"conn_reused", timing.connReused, "conn_wait_ms", timing.connWaitMS,
					"first_byte_ms", timing.firstByteMS,
					"total_ms", time.Since(started).Milliseconds())
			}
			if err == nil && state == core.StateConfirmed && task.payload.Side == "sell" {
				consumer.debitBalance(task.amount)
			}
			consumer.recordLocalOperation(ctx, task.payload, task.eventID, task.amount, task.receive, time.Now().UnixMilli())
		}
	}
}

// offerStillEligible vuelve a leer la oferta remota para no aplicar una
// cotización que cambió o se cerró mientras el evento esperaba en la cola.
// Devuelve un motivo concreto para que los applies omitidos sean auditables.
func (consumer *hunterConsumer) offerStillEligible(ctx context.Context, task executionTask) (bool, string) {
	if consumer == nil || consumer.reconciler == nil || consumer.reconciler.reader == nil {
		return false, "conciliador QvaPay no configurado"
	}
	offer, err := consumer.reconciler.reader.Offer(ctx, task.payload.OfferUUID)
	if err != nil {
		return false, "lectura remota falló: " + err.Error()
	}
	if offer.Status != "open" {
		return false, "estado remoto " + offer.Status
	}
	if offer.OnlyVIP == nil {
		return false, "only_vip ausente en la lectura remota"
	}
	if *offer.OnlyVIP {
		return false, "la oferta remota es solo VIP"
	}
	if offer.Paused() {
		return false, "la oferta remota está pausada"
	}
	if offer.RequirementsMet != nil && !*offer.RequirementsMet {
		return false, "no cumple los requisitos del anunciante"
	}
	expectedType := "sell"
	if task.payload.Side == "sell" {
		expectedType = "buy"
	}
	if offer.Type != expectedType {
		return false, fmt.Sprintf("tipo remoto %q, esperado %q", offer.Type, expectedType)
	}
	ownerUUIDSelf := consumer.ownAccountUUID(ctx)
	if ownerUUIDSelf == "" {
		return false, "no se pudo leer el perfil propio"
	}
	ownerUUID := strings.TrimSpace(offer.OwnerUUID)
	for _, party := range []json.RawMessage{offer.User, offer.Peer} {
		var owner struct {
			UUID string `json:"uuid"`
		}
		if len(party) > 0 && json.Unmarshal(party, &owner) == nil {
			partyUUID := strings.TrimSpace(owner.UUID)
			if partyUUID == ownerUUIDSelf {
				return false, "la oferta remota es propia"
			}
			if ownerUUID == "" {
				ownerUUID = partyUUID
			}
		}
	}
	if ownerUUID == "" {
		return false, "la oferta remota no identifica contraparte"
	}
	expectedRate, err := decimal.Parse(task.payload.Rate)
	if err != nil {
		return false, "tasa del evento inválida"
	}
	// La tasa viaja serializada a 8 decimales; comparar el valor exacto de
	// QvaPay contra ese texto produce falsos cambios por el último dígito.
	if offer.Rate.Format(8) != expectedRate.Format(8) {
		return false, fmt.Sprintf("la tasa cambió (%s != %s)", offer.Rate.Format(8), expectedRate.Format(8))
	}
	available := offer.AvailableAmount
	if available.Sign() <= 0 {
		available = offer.Amount
	}
	if available.Cmp(task.amount) < 0 {
		return false, fmt.Sprintf("disponible remoto %s < %s", available.Format(8), task.amount.Format(8))
	}
	if offer.OfferKind == "flexible" {
		if offer.OrderMin.Sign() > 0 && task.amount.Cmp(offer.OrderMin) < 0 {
			return false, "importe por debajo del mínimo de la oferta flexible"
		}
		if offer.OrderMax.Sign() > 0 && task.amount.Cmp(offer.OrderMax) > 0 {
			return false, "importe por encima del máximo de la oferta flexible"
		}
	}
	return true, ""
}

func (consumer *hunterConsumer) ownAccountUUID(ctx context.Context) string {
	consumer.identityMu.Lock()
	defer consumer.identityMu.Unlock()
	if consumer.ownerUUID != "" {
		return consumer.ownerUUID
	}
	if consumer.reconciler == nil || consumer.reconciler.reader == nil {
		return ""
	}
	user, err := consumer.reconciler.reader.User(ctx)
	if err != nil {
		return ""
	}
	consumer.ownerUUID = strings.TrimSpace(user.UUID)
	return consumer.ownerUUID
}

func (consumer *hunterConsumer) applyCooldownActive(now time.Time) bool {
	if consumer == nil {
		return false
	}
	until := consumer.applyCooldownUntil.Load()
	return until > 0 && now.UnixMilli() < until
}

// startApplyCooldown activa un cortafuegos temporal cuando QvaPay rechaza una
// aplicación porque la cuenta ya tiene demasiadas ofertas activas. Evita
// seguir creando operaciones rechazadas hasta que la plataforma libere cupo.
func (consumer *hunterConsumer) startApplyCooldown(now time.Time, duration time.Duration) {
	if consumer == nil || duration <= 0 {
		return
	}
	until := now.Add(duration).UnixMilli()
	for {
		previous := consumer.applyCooldownUntil.Load()
		if until <= previous {
			return
		}
		if consumer.applyCooldownUntil.CompareAndSwap(previous, until) {
			consumer.applyCooldownCount.Add(1)
			return
		}
	}
}

// canApplyNow relee la pausa persistida y usa el snapshot de configuración
// ya cacheado. Evita una lectura de runtime_config en el camino crítico del
// apply; el snapshot se refresca cada 10 s y antes de cada evento.
//
// maxAge acota la antigüedad de la copia de pausa. La decisión usa
// controlCacheTTL; el worker 250 ms, justo antes de la mutación. Así la barrera
// de seguridad no depende de una copia de un segundo, pero el apply no paga una
// consulta en cada evento si acaba de leerla.
func (consumer *hunterConsumer) canApplyNow(ctx context.Context, payload hunterPayload, maxAge time.Duration) bool {
	if consumer == nil || consumer.runtime == nil {
		return false
	}
	paused, emergency, err := consumer.controlFlags(ctx, maxAge)
	if err != nil || paused || emergency {
		return false
	}
	config, configErr := consumer.configSnapshot()
	if configErr != nil {
		return false
	}
	market, ok := config.Markets[payload.Coin]
	if !ok || !market.Active {
		return false
	}
	switch payload.Side {
	case "buy":
		if !market.HuntBuy {
			return false
		}
	case "sell":
		if !market.HuntSell {
			return false
		}
	default:
		return false
	}
	maxQuoteAgeSeconds, _ := strconv.ParseFloat(config.Limits.MaxQuoteAgeSeconds.Format(4), 64)
	if payload.ObservedAt <= 0 || maxQuoteAgeSeconds <= 0 {
		return false
	}
	age := time.Since(time.UnixMilli(payload.ObservedAt))
	return age >= 0 && age <= time.Duration(maxQuoteAgeSeconds*float64(time.Second))
}

func (consumer *hunterConsumer) consume(
	ctx context.Context,
	repository *postgres.HunterEventRepository,
	event postgres.HunterEvent,
) {
	payload, err := parseHunterPayload(event.PayloadJSON)
	if err != nil {
		consumer.failed.Add(1)
		_ = repository.Fail(ctx, event.EventID, event.Attempts, postgres.NowMS(), err.Error())
		consumer.logger.Warn("evento hunter inválido", "event_id", event.EventID, "error", err)
		return
	}
	consumer.consumeParsed(ctx, repository, event, payload)
}

// consumeParsed recibe el payload ya validado. El carril directo parsea una
// sola vez en el handler y evita repetir JSON en la cola y en consume.
func (consumer *hunterConsumer) consumeParsed(
	ctx context.Context,
	repository *postgres.HunterEventRepository,
	event postgres.HunterEvent,
	payload hunterPayload,
) {
	// El carril directo y el bucle de la cola comparten esta sección crítica:
	// así la guarda de oferta activa y la creación de la operación no se
	// intercalan entre dos eventos de la misma oferta.
	consumer.ingestMu.Lock()
	defer consumer.ingestMu.Unlock()
	// La configuración del panel puede cambiar en cualquier momento; se
	// refresca (con throttle) antes de decidir con el snapshot vigente.
	consumer.reloadRuntime(ctx, time.Now())
	config, configErr := consumer.configSnapshot()
	if configErr != nil {
		consumer.failed.Add(1)
		_ = repository.Fail(ctx, event.EventID, event.Attempts, postgres.NowMS(), "configuración core no disponible")
		return
	}
	if consumer.isOfferExcluded(ctx, payload.OfferUUID) {
		consumer.persistBlockedEvent(ctx, repository, event, payload,
			"Oferta excluida por cancelación manual", postgres.NowMS())
		return
	}
	if consumer.offerRequirementsBlocked(payload.OfferUUID, time.Now()) {
		consumer.persistBlockedEvent(ctx, repository, event, payload,
			"Oferta bloqueada: requisitos de la contraparte no cumplidos", postgres.NowMS())
		return
	}
	if consumer.applyCooldownActive(time.Now()) {
		consumer.persistBlockedEvent(ctx, repository, event, payload,
			"Cortafuegos temporal: QvaPay limitó las aplicaciones activas", postgres.NowMS())
		return
	}
	if !consumer.canApplyNow(ctx, payload, controlCacheTTL) {
		consumer.persistBlockedEvent(ctx, repository, event, payload,
			"Cacería pausada, mercado desactivado o cotización vencida", postgres.NowMS())
		return
	}
	amount, _ := decimal.Parse(payload.Amount)
	receive, _ := decimal.Parse(payload.Receive)
	rate, _ := decimal.Parse(payload.Rate)
	nowMS := postgres.NowMS()
	dayStart := nowMS - nowMS%86_400_000
	guard, usage, guardErr := consumer.guardAndUsage(ctx, event.EventID, payload.OfferUUID, dayStart, nowMS-5000)
	if guardErr != nil {
		// Sin guarda ni uso no se puede decidir con seguridad: el evento se
		// reintenta en vez de aplicar con fiat/exposición desconocidos.
		consumer.failed.Add(1)
		_ = repository.Fail(ctx, event.EventID, event.Attempts, postgres.NowMS(), guardErr.Error())
		if consumer.logger != nil {
			consumer.logger.Warn("guarda de oferta no disponible; evento aplazado",
				"event_id", event.EventID, "error", guardErr)
		}
		return
	}
	riskBalance, executionBalance := consumer.executionBalances(payload.Side, usage)
	if guard.EventExists {
		// El evento ya tiene su operación: un procesamiento anterior la reservó y
		// no llegó a escribir la decisión. Se completa esa auditoría sin volver a
		// reservar ni a enviar a QvaPay.
		if written, err := consumer.operationRepo.DecisionExists(ctx, event.EventID); err == nil && written {
			_ = repository.MarkProcessed(ctx, event.EventID, postgres.NowMS())
			consumer.processed.Add(1)
			return
		}
		existing, err := consumer.operationRepo.Get(ctx, event.EventID)
		if err != nil {
			consumer.failed.Add(1)
			_ = repository.Fail(ctx, event.EventID, event.Attempts, postgres.NowMS(), err.Error())
			return
		}
		consumer.recoverDecision(ctx, repository, event, payload, existing)
		return
	}
	if guard.OfferActive {
		consumer.persistBlockedEvent(ctx, repository, event, payload,
			"Ya existe una operación activa para esta oferta", nowMS)
		return
	}
	config = consumer.withPartnerFiat(config, payload.Coin)
	sizedAmount, sizedReceive, sized, sizeReason := sizePayloadAmount(payload, config, usage, rate)
	if sized {
		if sizedAmount.Sign() <= 0 {
			consumer.persistBlockedEvent(ctx, repository, event, payload, sizeReason, nowMS)
			return
		}
		amount = sizedAmount
		receive = sizedReceive
		consumer.logger.Info("oferta dimensionada",
			"event_id", event.EventID, "offer_uuid", payload.OfferUUID,
			"qusd", amount.Format(2), "fiat", receive.Format(2), "reason", sizeReason)
	}
	result, err := core.Decide(core.Event{
		OfferUUID: payload.OfferUUID, Coin: payload.Coin, Side: payload.Side,
		Decision: payload.Decision, Amount: amount, Receive: receive, Rate: rate,
		Usage: usage, ObservedAt: payload.ObservedAt,
	}, config, riskBalance, nowMS)
	if err != nil {
		consumer.failed.Add(1)
		_ = repository.Fail(ctx, event.EventID, event.Attempts, postgres.NowMS(), err.Error())
		consumer.logger.Warn("decisión core falló", "event_id", event.EventID, "error", err)
		return
	}
	checksJSON, _ := json.Marshal(result.Checks)
	reason := strings.Join(result.Reasons, " · ")
	var execution *postgres.CoreExecution
	if result.Allowed {
		simulated, err := core.SimulateExecution(core.ExecutionInput{
			Event: core.Event{
				OfferUUID: payload.OfferUUID, Coin: payload.Coin, Side: payload.Side,
				Decision: payload.Decision, Amount: amount, Receive: receive, Rate: rate,
				ObservedAt: payload.ObservedAt,
			},
			Result: result, AvailableQusd: executionBalance,
			ReserveQusd: config.Limits.MinQusdReserve,
			OperationID: event.EventID,
		})
		if err != nil {
			consumer.failed.Add(1)
			_ = repository.Fail(ctx, event.EventID, event.Attempts, postgres.NowMS(), err.Error())
			consumer.logger.Warn("simulación ledger falló", "event_id", event.EventID, "error", err)
			return
		}
		ledgerJSON, _ := json.Marshal(simulated.LedgerEntries)
		execution = &postgres.CoreExecution{
			OperationID: simulated.OperationID,
			QusdAmount:  simulated.QusdAmount.Format(8), ReserveQusd: simulated.ReserveQusd.Format(8),
			RemainingQusd: simulated.RemainingQusd.Format(8), LedgerJSON: string(ledgerJSON),
			Reason: simulated.Reason, CreatedAt: postgres.NowMS(),
		}
	}
	decision := postgres.CoreDecision{
		EventID: event.EventID, OfferUUID: payload.OfferUUID, Coin: payload.Coin,
		Side: payload.Side, HunterDecision: payload.Decision, CoreKind: result.Kind,
		Allowed: result.Allowed, Amount: amount.Format(8), Receive: receive.Format(8),
		Rate: rate.Format(8), Reason: reason, ChecksJSON: string(checksJSON),
		CreatedAt: postgres.NowMS(), Execution: execution,
	}
	if !result.Allowed {
		consumer.blocked.Add(1)
		consumer.persistDecisionSync(ctx, repository, event, decision)
		if handoffReason, ok := handoffReasonForResult(result); ok {
			consumer.notifyBlockedHandoff(ctx, payload, amount, receive, rate, handoffReason, reason)
		}
		return
	}
	consumer.allowed.Add(1)
	if execution != nil {
		consumer.executions.Add(1)
	}
	now := postgres.NowMS()
	operation, operationErr := core.NewOperation(event.EventID, amount, receive, now)
	if operationErr != nil {
		consumer.logger.Warn("crear operación shadow falló", "event_id", event.EventID, "error", operationErr)
		consumer.persistDecisionSync(ctx, repository, event, decision)
		return
	}
	operation.State = core.StateReserved
	operation.UpdatedAt = now
	if err := consumer.operationRepo.CreateReserved(ctx, operation, payload.OfferUUID, payload.Side); err != nil {
		if errors.Is(err, postgres.ErrCoreOperationExists) {
			consumer.logger.Debug("operación shadow ya existía", "event_id", event.EventID)
		} else {
			consumer.failed.Add(1)
			consumer.logger.Warn("crear operación shadow falló", "event_id", event.EventID, "error", err)
		}
		consumer.persistDecisionSync(ctx, repository, event, decision)
		return
	}
	consumer.operations.Add(1)
	consumer.invalidateUsage()
	// La reserva ya es durable: el envío no espera a la auditoría de decisión.
	if consumer.trader != nil {
		task := executionTask{
			eventID: event.EventID, payload: payload,
			amount: amount, receive: receive,
			flexible: payload.OfferKind == "flexible",
		}
		select {
		case consumer.applyQueue <- task:
		case <-ctx.Done():
			consumer.persistDecisionSync(ctx, repository, event, decision)
			return
		}
	}
	if consumer.decisions.submit(ctx, decisionJob{
		repository: repository, decision: decision,
		eventID: event.EventID, attempts: event.Attempts,
	}) {
		consumer.processed.Add(1)
		return
	}
	consumer.persistDecisionSync(ctx, repository, event, decision)
}

// persistDecisionSync escribe la decisión y cierra el evento en el mismo
// paso. Se usa fuera del camino de envío: bloqueos, duplicados y respaldo.
func (consumer *hunterConsumer) persistDecisionSync(
	ctx context.Context,
	repository *postgres.HunterEventRepository,
	event postgres.HunterEvent,
	decision postgres.CoreDecision,
) {
	if err := repository.CompleteWithDecision(ctx, decision, postgres.NowMS()); err != nil {
		consumer.failed.Add(1)
		_ = repository.Fail(ctx, event.EventID, event.Attempts, postgres.NowMS(), err.Error())
		consumer.logger.Warn("persistir decisión core falló", "event_id", event.EventID, "error", err)
		return
	}
	consumer.processed.Add(1)
}

// recoverDecision completa la auditoría de un evento cuya operación ya existe.
// No reencola: si la operación seguía reservada, el arranque la recupera.
func (consumer *hunterConsumer) recoverDecision(
	ctx context.Context,
	repository *postgres.HunterEventRepository,
	event postgres.HunterEvent,
	payload hunterPayload,
	operation core.Operation,
) {
	rate, _ := decimal.Parse(strings.TrimSpace(payload.Rate))
	decision := postgres.CoreDecision{
		EventID: event.EventID, OfferUUID: payload.OfferUUID, Coin: payload.Coin,
		Side: payload.Side, HunterDecision: payload.Decision, CoreKind: "apply",
		Allowed: true, Amount: operation.QusdAmount.Format(8),
		Receive: operation.FiatAmount.Format(8), Rate: rate.Format(8),
		Reason:     "Decisión recuperada: la operación ya estaba reservada.",
		ChecksJSON: "[]", CreatedAt: postgres.NowMS(),
	}
	consumer.logger.Info("decisión recuperada de una operación existente",
		"event_id", event.EventID, "offer_uuid", payload.OfferUUID, "state", operation.State)
	consumer.allowed.Add(1)
	consumer.persistDecisionSync(ctx, repository, event, decision)
}

// recordLocalOperation publica la operación del motor Go en la tabla que lee
// el panel. Así las ofertas aplicadas por Go son visibles y accionables sin TS.
func (consumer *hunterConsumer) recordLocalOperation(
	ctx context.Context,
	payload hunterPayload,
	operationID string,
	amount, receive decimal.Value,
	now int64,
) {
	if consumer.localOps == nil {
		return
	}
	operation, err := consumer.operationRepo.Get(ctx, operationID)
	if err != nil {
		if consumer.logger != nil {
			consumer.logger.Warn("no se pudo leer la operación para el panel", "operation_id", operationID, "error", err)
		}
		return
	}
	state := localOperationState(operation.State)
	if state == "" {
		return
	}
	offerType := payload.OfferType
	if offerType == "" {
		switch payload.Side {
		case "buy":
			offerType = "sell"
		case "sell":
			offerType = "buy"
		}
	}
	rate := 0.0
	amountFloat := decimalFloat(amount)
	receiveFloat := decimalFloat(receive)
	if amountFloat > 0 {
		rate = receiveFloat / amountFloat
	}
	err = consumer.localOps.Upsert(ctx, postgres.LocalOperation{
		UUID: payload.OfferUUID, OfferType: offerType, Coin: payload.Coin,
		Amount: amountFloat, Receive: receiveFloat, Rate: rate,
		State: state, AutoApplied: true, OrderUUID: operation.OrderUUID,
		CounterpartyID: payload.CounterpartyID, CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		if consumer.logger != nil {
			consumer.logger.Warn("no se pudo publicar la operación en el panel", "operation_id", operationID, "error", err)
		}
	} else {
		// La operación ya cuenta como fiat comprometido; el siguiente evento
		// debe releerlo antes de dimensionar.
		consumer.invalidateUsage()
	}
	if state == "applied" {
		consumer.notifyApplied(ctx, payload, amount, receive, operation)
	}
}

func (consumer *hunterConsumer) notifyApplied(
	ctx context.Context,
	payload hunterPayload,
	amount, receive decimal.Value,
	operation core.Operation,
) {
	if consumer.notifier == nil {
		return
	}
	fee := decimal.Zero()
	if config, err := consumer.configSnapshot(); err == nil {
		fee = config.Markets[payload.Coin].OutgoingFee
	}
	total := receive.Add(fee)
	currency := marketCurrency(payload.Coin)
	linkUUID := payload.OfferUUID
	if operation.OrderUUID != "" {
		linkUUID = operation.OrderUUID
	}
	var builder strings.Builder
	if payload.Side == "sell" {
		builder.WriteString("🪙 Venta de QUSD aplicada\n\n")
		fmt.Fprintf(&builder, "🌐 Mercado: %s\n", payload.Coin)
		fmt.Fprintf(&builder, "💰 Importe: %s QUSD\n", amount.Format(2))
		fmt.Fprintf(&builder, "💵 Recibirás: %s %s\n", receive.Format(2), currency)
		fmt.Fprintf(&builder, "📈 Tasa: %s\n", payload.Rate)
		fmt.Fprintf(&builder, "🆔 ID: %s\n", payload.OfferUUID)
		fmt.Fprintf(&builder, "🔗 https://qvapay.com/p2p/%s\n\n", linkUUID)
		builder.WriteString("📌 Siguiente paso: confirma la recepción del fiat y pulsa «Confirmar recepción».")
	} else {
		builder.WriteString("🛒 Compra de QUSD aplicada\n\n")
		fmt.Fprintf(&builder, "🌐 Mercado: %s\n", payload.Coin)
		if payload.CounterpartyName != "" {
			fmt.Fprintf(&builder, "👤 Contraparte: @%s\n", payload.CounterpartyName)
		}
		fmt.Fprintf(&builder, "💰 Importe: %s QUSD\n", amount.Format(2))
		fmt.Fprintf(&builder, "💸 Debes enviar: %s %s\n", total.Format(2), currency)
		fmt.Fprintf(&builder, "📈 Tasa: %s\n", payload.Rate)
		if fee.Sign() > 0 {
			fmt.Fprintf(&builder, "🧾 Comisión: %s %s\n", fee.Format(2), currency)
		}
		fmt.Fprintf(&builder, "🆔 ID: %s\n", payload.OfferUUID)
		fmt.Fprintf(&builder, "🔗 https://qvapay.com/p2p/%s\n\n", linkUUID)
		builder.WriteString("📌 Siguiente paso: envía el pago fiat y pulsa «Registrar pago».")
	}
	key := "apply:" + payload.OfferUUID
	if consumer.notifications != nil {
		consumer.notifications.Enqueue(ctx, builder.String(), key)
		return
	}
	if err := consumer.notifier.Send(ctx, builder.String(), key); err != nil && consumer.logger != nil {
		consumer.logger.Warn("no se pudo notificar la aplicación", "offer_uuid", payload.OfferUUID, "error", err)
	}
}

func marketCurrency(coin string) string {
	switch strings.ToUpper(coin) {
	case "BANK_CUP", "ETECSA":
		return "CUP"
	default:
		return "USD"
	}
}

func localOperationState(state core.OperationState) string {
	switch state {
	case core.StateConfirmed:
		return "applied"
	case core.StateDryRun:
		return "dry_run"
	case core.StateRejected:
		return "rejected"
	case core.StateUncertain:
		return "uncertain"
	case core.StateReconciled:
		return "completed"
	default:
		return ""
	}
}

func decimalFloat(value decimal.Value) float64 {
	parsed, err := strconv.ParseFloat(value.Format(8), 64)
	if err != nil {
		return 0
	}
	return parsed
}

// sizePayloadAmount calcula el importe ejecutable de una oferta por rango.
// Devuelve sized=false para ofertas fijas o eventos sin metadatos de rango.
func sizePayloadAmount(
	payload hunterPayload,
	config core.Config,
	usage core.Usage,
	rate decimal.Value,
) (decimal.Value, decimal.Value, bool, string) {
	market := config.Markets[payload.Coin]
	if payload.Side != "buy" || payload.OfferKind != "flexible" {
		// Las ofertas fijas se aplican por su importe exacto y sin cuerpo; solo
		// las flexibles admiten dimensionado. El mínimo del mercado se valida
		// aquí, en memoria, antes de llegar al core.
		if payload.Side == "buy" && market.PurchaseMinQusd.Sign() > 0 {
			amount, _ := decimal.Parse(strings.TrimSpace(payload.Amount))
			if amount.Sign() > 0 && amount.Cmp(market.PurchaseMinQusd) < 0 {
				return decimal.Zero(), decimal.Zero(), true, fmt.Sprintf(
					"el importe (%s QUSD) queda por debajo del mínimo del mercado (%s QUSD)",
					amount.Compact(), market.PurchaseMinQusd.Compact(),
				)
			}
		}
		return decimal.Zero(), decimal.Zero(), false, ""
	}
	if rate.Sign() <= 0 {
		return decimal.Zero(), decimal.Zero(), true, "tasa inválida para dimensionar la oferta"
	}
	available, _ := decimal.Parse(strings.TrimSpace(payload.Available))
	if available.Sign() <= 0 {
		available, _ = decimal.Parse(strings.TrimSpace(payload.Amount))
	}
	orderMin, _ := decimal.Parse(strings.TrimSpace(payload.OrderMin))
	orderMax, _ := decimal.Parse(strings.TrimSpace(payload.OrderMax))
	offerAmount, _ := decimal.Parse(strings.TrimSpace(payload.Amount))
	offerReceive, _ := decimal.Parse(strings.TrimSpace(payload.Receive))
	// QvaPay serializa la tasa a 8 decimales; para dimensionar y calcular el
	// fiat usamos los importes originales de la oferta, que son exactos.
	sizeRate := rate
	if offerAmount.Sign() > 0 && offerReceive.Sign() > 0 {
		if exactRate, rateErr := offerReceive.Div(offerAmount); rateErr == nil {
			sizeRate = exactRate
		}
	}
	fiatAvailable := config.FiatAvailable(payload.Coin)
	fiatAvailable = fiatAvailable.Sub(usage.CommittedFiatCost(payload.Coin, market.OutgoingFee))
	if fiatAvailable.Sign() < 0 {
		fiatAvailable = decimal.Zero()
	}
	size, err := core.SizeTake(core.TakeInput{
		AvailableQusd:     available,
		OrderMin:          orderMin,
		OrderMax:          orderMax,
		FiatAvailable:     fiatAvailable,
		OutgoingFee:       market.OutgoingFee,
		Rate:              sizeRate,
		PerOperationMax:   config.Limits.MaxQusdPerOperation,
		MarketMaxQusd:     market.PurchaseMaxQusd,
		MarketMinQusd:     market.PurchaseMinQusd,
		ExposureRemaining: remaining(config.Limits.MaxConcurrentQusdExposure, usage.ConcurrentQusdExposure),
		DailyRemaining:    remaining(config.Limits.MaxDailyAppliedQusd, usage.DailyAppliedQusd),
	})
	if err != nil {
		return decimal.Zero(), decimal.Zero(), true, err.Error()
	}
	if size.Amount.Sign() <= 0 {
		return decimal.Zero(), decimal.Zero(), true, size.Reason
	}
	receive := size.Amount.Mul(sizeRate)
	if offerAmount.Sign() > 0 && size.Amount.Cmp(offerAmount) == 0 && offerReceive.Sign() > 0 {
		receive = offerReceive
	}
	return size.Amount, receive, true, size.Reason
}

// remaining devuelve cuánto margen queda de un límite. Cero significa sin
// tope configurado y no se recorta.
func remaining(limit, used decimal.Value) decimal.Value {
	if limit.Sign() <= 0 {
		return decimal.Zero()
	}
	left := limit.Sub(used)
	if left.Sign() < 0 {
		return decimal.Zero()
	}
	return left
}

const (
	controlCacheTTL       = time.Second
	applyLimitCooldown    = 5 * time.Minute
	controlWorkerMaxAge   = 250 * time.Millisecond
	usageCacheTTL         = time.Second
	exclusionCacheTTL     = 30 * time.Second
	balanceRefreshEvery   = 10 * time.Second
	balanceRefreshTimeout = 3 * time.Second
	fiatPublishEvery      = 5 * time.Second
)

// controlFlags devuelve la pausa y la parada de emergencia. Con fresh=false
// reutiliza la última lectura durante controlCacheTTL.
func (consumer *hunterConsumer) controlFlags(ctx context.Context, maxAge time.Duration) (bool, bool, error) {
	consumer.controlMu.Lock()
	if maxAge > 0 && !consumer.controlAt.IsZero() && time.Since(consumer.controlAt) < maxAge {
		paused, emergency := consumer.controlPaused, consumer.controlEmergency
		consumer.controlMu.Unlock()
		return paused, emergency, nil
	}
	consumer.controlMu.Unlock()
	var paused, emergency bool
	if err := consumer.pool.QueryRow(ctx, `
		SELECT
			COALESCE((SELECT value::text IN ('true', '"true"', '1', '"1"') FROM shadow.runtime_settings WHERE key = 'control.paused'), false),
			COALESCE((SELECT value::text IN ('true', '"true"', '1', '"1"') FROM shadow.runtime_settings WHERE key = 'control.emergency_stop'), false)
	`).Scan(&paused, &emergency); err != nil {
		return false, false, err
	}
	consumer.controlMu.Lock()
	consumer.controlPaused, consumer.controlEmergency = paused, emergency
	consumer.controlAt = time.Now()
	consumer.controlMu.Unlock()
	return paused, emergency, nil
}

// currentBalance devuelve el último saldo QUSD conocido sin bloquear. Un
// refrescador en segundo plano lo actualiza cada balanceRefreshEvery, así que
// una venta nunca espera a QvaPay para decidir su capital.
func (consumer *hunterConsumer) currentBalance(_ context.Context) decimal.Value {
	consumer.balanceMu.Lock()
	defer consumer.balanceMu.Unlock()
	return consumer.balanceValue
}

// executionBalances deriva del saldo vivo ya cacheado el saldo de riesgo y el
// disponible para el ledger. Antes, las compras leían el último snapshot shadow
// solo para la auditoría, añadiendo un viaje a la base antes de decidir. El
// capital QUSD solo limita las ventas; en compras el riesgo es cero.
func (consumer *hunterConsumer) executionBalances(
	side string,
	usage core.Usage,
) (riskBalance, executionBalance decimal.Value) {
	available := consumer.currentBalance(context.Background())
	if side != "sell" {
		return decimal.Zero(), available
	}
	free := available.Sub(usage.SellQusdExposure)
	if free.Sign() < 0 {
		free = decimal.Zero()
	}
	return available, free
}

// debitBalance descuenta localmente una venta confirmada hasta el próximo
// refresco, para no sobrevender el mismo QUSD mientras QvaPay actualiza su saldo.
func (consumer *hunterConsumer) debitBalance(amount decimal.Value) {
	consumer.balanceMu.Lock()
	defer consumer.balanceMu.Unlock()
	next := consumer.balanceValue.Sub(amount)
	if next.Sign() < 0 {
		next = decimal.Zero()
	}
	consumer.balanceValue = next
	consumer.balanceAt = time.Now()
}

// refreshBalance lee el saldo en vivo de QvaPay. Si la lectura falla conserva
// el último valor válido; solo cae al snapshot shadow si no existe ninguno.
func (consumer *hunterConsumer) refreshBalance(ctx context.Context) {
	if consumer == nil {
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, balanceRefreshTimeout)
	defer cancel()
	value, live := consumer.liveBalance(callCtx)
	consumer.balanceMu.Lock()
	defer consumer.balanceMu.Unlock()
	if live {
		consumer.balanceValue = value
		consumer.balanceAt = time.Now()
		return
	}
	if !consumer.balanceAt.IsZero() || consumer.shadowRepo == nil {
		return
	}
	if snapshot, err := consumer.shadowRepo.LatestQvapayBalance(callCtx); err == nil {
		consumer.balanceValue = snapshot
		consumer.balanceAt = time.Now()
	}
}

// SetMagdaBridge publica la caché del puente para el hot path y para los
// trabajadores de cobertura/publicación.
func (consumer *hunterConsumer) SetMagdaBridge(bridge *magda.Bridge) {
	consumer.magda = bridge
	if bridge != nil {
		consumer.partnerFiat = bridge
	}
}

// withPartnerFiat suma el fiat cacheado de Magda al fiat propio. Se ejecuta en
// memoria y clona el mapa para no contaminar el snapshot compartido: el
// partner solo se suma una vez y nunca se usa `combined`.
func (consumer *hunterConsumer) withPartnerFiat(config core.Config, coin string) core.Config {
	if consumer == nil || consumer.partnerFiat == nil {
		return config
	}
	partner := consumer.partnerFiat.PartnerFiat(coin)
	if partner.Sign() <= 0 {
		return config
	}
	fiat := make(map[string]decimal.Value, len(config.Fiat)+1)
	for key, value := range config.Fiat {
		fiat[key] = value
	}
	fiat[coin] = fiat[coin].Add(partner)
	config.Fiat = fiat
	return config
}

// runFiatPublisher publica la foto propia al arrancar y cuando cambia. No
// participa en la decisión ni bloquea el hot path.
func (consumer *hunterConsumer) runFiatPublisher(ctx context.Context) {
	if consumer == nil || consumer.magda == nil {
		return
	}
	lastError := ""
	publish := func() {
		config, version, err := consumer.runtime.Load(ctx)
		if err != nil {
			consumer.logMagdaPublishError("no se pudo leer el fiat propio para publicarlo en Magda", err, &lastError)
			return
		}
		balances := make(map[string]decimal.Value, len(config.Markets))
		for _, market := range config.Markets {
			balances[market.Code] = decimalValueFromFloat(market.FiatBalance)
		}
		snapshot := fiatPublishSnapshot(balances)
		if snapshot == consumer.lastPublishedFiat.Load() {
			return
		}
		if err := consumer.magda.PublishOwnFiat(ctx, balances, version, time.Now()); err != nil {
			consumer.logMagdaPublishError("no se pudo publicar el fiat propio en Magda", err, &lastError)
			return
		}
		if lastError != "" && consumer.logger != nil {
			consumer.logger.Info("publicación del fiat propio en Magda recuperada")
		}
		lastError = ""
		consumer.lastPublishedFiat.Store(snapshot)
	}
	publish()
	ticker := time.NewTicker(fiatPublishEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-consumer.fiatWake:
			publish()
		case <-ticker.C:
			publish()
		}
	}
}

func (consumer *hunterConsumer) logMagdaPublishError(message string, err error, last *string) {
	if consumer == nil || consumer.logger == nil || err == nil {
		return
	}
	text := err.Error()
	if text == *last {
		return
	}
	*last = text
	consumer.logger.Warn(message, "error", err)
}

func fiatPublishSnapshot(balances map[string]decimal.Value) string {
	keys := make([]string, 0, len(balances))
	for coin := range balances {
		keys = append(keys, coin)
	}
	sort.Strings(keys)
	var builder strings.Builder
	for _, coin := range keys {
		builder.WriteString(coin)
		builder.WriteByte('=')
		builder.WriteString(balances[coin].Format(8))
		builder.WriteByte(';')
	}
	return builder.String()
}

func (consumer *hunterConsumer) notifyMagda(ctx context.Context, text, key string) {
	if consumer == nil {
		return
	}
	if consumer.notifications != nil {
		consumer.notifications.Enqueue(ctx, text, key)
		return
	}
	if consumer.notifier != nil {
		if err := consumer.notifier.Send(ctx, text, key); err != nil && consumer.logger != nil {
			consumer.logger.Warn("no se pudo enviar la alerta de cobertura fiat", "error", err)
		}
	}
}

// runBalanceRefresher mantiene el saldo QUSD fresco fuera del camino de venta.
func (consumer *hunterConsumer) runBalanceRefresher(ctx context.Context) {
	ticker := time.NewTicker(balanceRefreshEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			consumer.refreshBalance(ctx)
		}
	}
}

func (consumer *hunterConsumer) liveBalance(ctx context.Context) (decimal.Value, bool) {
	if consumer == nil || consumer.reconciler == nil || consumer.reconciler.reader == nil {
		return decimal.Zero(), false
	}
	user, err := consumer.reconciler.reader.User(ctx)
	if err != nil {
		return decimal.Zero(), false
	}
	return user.Balance, true
}

// guardAndUsage combina la guarda de la oferta y el uso de riesgo. Si la copia
// de uso es reciente solo consulta la guarda; si expiró, una sola consulta
// devuelve ambas cosas.
func (consumer *hunterConsumer) guardAndUsage(
	ctx context.Context,
	eventID, offerUUID string,
	dailySinceMS, recentConfirmedSinceMS int64,
) (postgres.OfferGuard, core.Usage, error) {
	now := time.Now()
	consumer.usageMu.Lock()
	if !consumer.usageAt.IsZero() && now.Sub(consumer.usageAt) < usageCacheTTL {
		usage := consumer.usageValue
		consumer.usageMu.Unlock()
		guard, err := consumer.operationRepo.OfferGuard(ctx, eventID, offerUUID)
		return guard, usage, err
	}
	consumer.usageMu.Unlock()
	guard, usage, err := consumer.operationRepo.GuardAndUsage(
		ctx, eventID, offerUUID, dailySinceMS, recentConfirmedSinceMS,
	)
	if err == nil {
		consumer.usageMu.Lock()
		consumer.usageValue = usage
		consumer.usageAt = now
		consumer.usageMu.Unlock()
	}
	return guard, usage, err
}

// refreshExclusions relee la lista de ofertas excluidas; el bucle la mantiene
// al día y el camino caliente solo consulta el mapa.
func (consumer *hunterConsumer) refreshExclusions(ctx context.Context) {
	if consumer == nil || consumer.exclusions == nil {
		return
	}
	offers, err := consumer.exclusions.ExcludedOffers(ctx, postgres.NowMS())
	if err != nil {
		if consumer.logger != nil {
			consumer.logger.Warn("no se pudieron refrescar las ofertas excluidas", "error", err)
		}
		return
	}
	excluded := make(map[string]struct{}, len(offers))
	for _, uuid := range offers {
		excluded[uuid] = struct{}{}
	}
	consumer.excludedMu.Lock()
	consumer.excluded = excluded
	consumer.excludedAt = time.Now()
	consumer.excludedMu.Unlock()
}

func (consumer *hunterConsumer) runExclusionLoop(ctx context.Context) {
	ticker := time.NewTicker(exclusionCacheTTL)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			consumer.refreshExclusions(ctx)
		}
	}
}

// isOfferExcluded consulta la copia en memoria. Si está vencida la refresca
// fuera del lock; una cancelación manual tarda como máximo exclusionCacheTTL.
func (consumer *hunterConsumer) isOfferExcluded(ctx context.Context, uuid string) bool {
	if consumer == nil || strings.TrimSpace(uuid) == "" {
		return false
	}
	consumer.excludedMu.RLock()
	at := consumer.excludedAt
	_, found := consumer.excluded[uuid]
	consumer.excludedMu.RUnlock()
	if !at.IsZero() && time.Since(at) < exclusionCacheTTL {
		return found
	}
	consumer.refreshExclusions(ctx)
	consumer.excludedMu.RLock()
	_, found = consumer.excluded[uuid]
	consumer.excludedMu.RUnlock()
	return found
}

func (consumer *hunterConsumer) invalidateUsage() {
	consumer.usageMu.Lock()
	consumer.usageAt = time.Time{}
	consumer.usageMu.Unlock()
}

// persistBlockedEvent cierra el evento sin aplicar y sin reintentarlo.
func (consumer *hunterConsumer) persistBlockedEvent(
	ctx context.Context,
	repository *postgres.HunterEventRepository,
	event postgres.HunterEvent,
	payload hunterPayload,
	reason string,
	nowMS int64,
) {
	result := core.Result{Kind: "blocked", Allowed: false, Reasons: []string{reason}}
	checksJSON, _ := json.Marshal(result.Checks)
	amount, _ := decimal.Parse(payload.Amount)
	receive, _ := decimal.Parse(payload.Receive)
	rate, _ := decimal.Parse(payload.Rate)
	if err := repository.CompleteWithDecision(ctx, postgres.CoreDecision{
		EventID: event.EventID, OfferUUID: payload.OfferUUID, Coin: payload.Coin,
		Side: payload.Side, HunterDecision: payload.Decision, CoreKind: result.Kind,
		Allowed: false, Amount: amount.Format(8), Receive: receive.Format(8),
		Rate: rate.Format(8), Reason: reason, ChecksJSON: string(checksJSON),
		CreatedAt: nowMS,
	}, nowMS); err != nil {
		consumer.failed.Add(1)
		_ = repository.Fail(ctx, event.EventID, event.Attempts, nowMS, err.Error())
		consumer.logger.Warn("persistir bloqueo por dimensionado falló", "event_id", event.EventID, "error", err)
		return
	}
	consumer.processed.Add(1)
	consumer.blocked.Add(1)
	consumer.logger.Info("oferta no aplicable",
		"event_id", event.EventID, "offer_uuid", payload.OfferUUID, "reason", reason)
	if handoffReason, ok := handoff.ClassifyText(reason); ok && !consumer.isOfferExcluded(ctx, payload.OfferUUID) {
		consumer.notifyBlockedHandoff(ctx, payload, amount, receive, rate, handoffReason, reason)
	}
}

func handoffReasonForResult(result core.Result) (handoff.Reason, bool) {
	codes := make([]string, 0, len(result.Checks))
	for _, check := range result.Checks {
		if check.Status == "fail" {
			codes = append(codes, check.Code)
		}
	}
	if reason, ok := handoff.ClassifyChecks(codes); ok {
		return reason, true
	}
	return handoff.ClassifyText(strings.Join(result.Reasons, " · "))
}

const handoffNotificationTTL = 12 * time.Hour

// notifyBlockedHandoff envía al operador un aviso con botón inline para
// traspasar la oferta bloqueada a Magda. Se deduplica en memoria por oferta y
// motivo para no convertir el camino de decisión en una fuente de ráfagas.
func (consumer *hunterConsumer) notifyBlockedHandoff(
	ctx context.Context,
	payload hunterPayload,
	amount, receive, rate decimal.Value,
	reason handoff.Reason,
	reasonText string,
) {
	if consumer == nil || consumer.handoff == nil || payload.OfferUUID == "" {
		return
	}
	if !handoff.NotifyEligible(payload.Coin, reason) {
		return
	}
	if consumer.notifications == nil && consumer.notifier == nil {
		return
	}
	now := time.Now()
	key := "handoff-candidate:" + payload.OfferUUID + ":" + string(reason)
	consumer.blockedNotifyMu.Lock()
	if expiry, ok := consumer.blockedNotified[key]; ok && now.Before(expiry) {
		consumer.blockedNotifyMu.Unlock()
		return
	}
	if len(consumer.blockedNotified) >= 1024 {
		for existing, expiry := range consumer.blockedNotified {
			if now.After(expiry) {
				delete(consumer.blockedNotified, existing)
			}
		}
		if len(consumer.blockedNotified) >= 1024 {
			clear(consumer.blockedNotified)
		}
	}
	consumer.blockedNotified[key] = now.Add(handoffNotificationTTL)
	consumer.blockedNotifyMu.Unlock()

	callback := "handoff:" + payload.OfferUUID + ":" + string(reason)
	if len(callback) > 64 {
		if consumer.logger != nil {
			consumer.logger.Warn("no se pudo añadir botón de traspaso: callback demasiado largo",
				"offer_uuid", payload.OfferUUID)
		}
		return
	}
	sideLabel := "Compra de QUSD"
	if payload.Side == "sell" {
		sideLabel = "Venta de QUSD"
	}
	currency := marketCurrency(payload.Coin)
	var builder strings.Builder
	builder.WriteString("🟡 Oferta bloqueada en QvaApply\n\n")
	fmt.Fprintf(&builder, "🌐 Mercado: %s\n", payload.Coin)
	fmt.Fprintf(&builder, "🧭 Lado: %s\n", sideLabel)
	fmt.Fprintf(&builder, "💰 Importe: %s QUSD\n", amount.Format(2))
	if receive.Sign() > 0 {
		fmt.Fprintf(&builder, "💵 Recibirás: %s %s\n", receive.Format(2), currency)
	}
	if rate.Sign() > 0 {
		fmt.Fprintf(&builder, "📈 Tasa: %s\n", rate.Compact())
	}
	fmt.Fprintf(&builder, "📌 Motivo: %s\n", strings.TrimSpace(reasonText))
	fmt.Fprintf(&builder, "🆔 Oferta: %s\n", payload.OfferUUID)
	builder.WriteString("\nPuedes pasarla a Magda para que intente tomarla con su cuenta.")
	keyboard := NotificationKeyboard{{
		{Text: "Pasar a Magda", CallbackData: callback},
	}}
	if consumer.notifications != nil {
		consumer.notifications.EnqueueMenu(ctx, builder.String(), key, keyboard)
		return
	}
	if err := consumer.notifier.SendMenu(ctx, builder.String(), key, keyboard); err != nil && consumer.logger != nil {
		consumer.logger.Warn("no se pudo notificar oferta bloqueada para Magda",
			"offer_uuid", payload.OfferUUID, "error", err)
	}
}

func validateHunterPayload(payload string) error {
	_, err := parseHunterPayload(payload)
	return err
}

func parseHunterPayload(payload string) (hunterPayload, error) {
	var event hunterPayload
	if err := json.Unmarshal([]byte(payload), &event); err != nil {
		return hunterPayload{}, fmt.Errorf("payload inválido: %w", err)
	}
	if strings.TrimSpace(event.OfferUUID) == "" || strings.TrimSpace(event.Coin) == "" {
		return hunterPayload{}, fmt.Errorf("payload sin oferta o mercado")
	}
	if event.Side != "buy" && event.Side != "sell" {
		return hunterPayload{}, fmt.Errorf("side inválido: %q", event.Side)
	}
	if event.Decision != "auto_buy" && event.Decision != "manual_sell" {
		return hunterPayload{}, fmt.Errorf("decision inválida: %q", event.Decision)
	}
	amount, err := decimal.Parse(strings.TrimSpace(event.Amount))
	if err != nil || amount.Sign() <= 0 {
		return hunterPayload{}, fmt.Errorf("amount inválido: %q", event.Amount)
	}
	receive, err := decimal.Parse(strings.TrimSpace(event.Receive))
	if err != nil || receive.Sign() < 0 {
		return hunterPayload{}, fmt.Errorf("receive inválido: %q", event.Receive)
	}
	rate, err := decimal.Parse(strings.TrimSpace(event.Rate))
	if err != nil || rate.Sign() <= 0 {
		return hunterPayload{}, fmt.Errorf("rate inválida: %q", event.Rate)
	}
	return event, nil
}
