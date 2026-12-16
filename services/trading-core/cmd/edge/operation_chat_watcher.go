package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/AGR55/QvaApp/services/trading-core/internal/edge"
	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/postgres"
	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/qvapay"
)

const (
	defaultOperationChatInterval  = 15 * time.Second
	operationChatBatch            = 20
	operationChatCompletedWindow  = 15 * time.Minute
	operationChatStartGrace       = 30 * time.Second
	operationChatStartWindow      = time.Hour
	operationChatPaymentWindow    = 2 * time.Hour
	operationChatMessageMaxAge    = 24 * time.Hour
	operationChatRequestTimeout   = 20 * time.Second
	operationChatCancelGrace      = 15 * time.Minute
	operationChatForbiddenBackoff = 10 * time.Minute
	operationChatLogInterval      = 5 * time.Minute
)

const (
	chatStartBuyNotice    = "Operación iniciada. Si deseas cancelar, escribe «cancelar» en este chat; la cancelación requiere confirmación. Realizaré el pago y lo marcaré en QvaPay. Al finalizar, recuerda valorar."
	chatStartSellNotice   = "Operación iniciada. Cuando realices el pago, márcalo en QvaPay. Al finalizar, recuerda valorar."
	chatPaymentSellerText = "Confirmación recibida. El pago será revisado y, tras verificarlo, se liberará el saldo."
	chatPaymentBuyerText  = "Pago marcado. Revisa la recepción y, tras confirmarla, libera el saldo."
	chatRatingText        = "Operación completada. Recuerde valorar el servicio. ¡Gracias!"
	chatCancelConfirmed   = "Entendido. La operación fue cancelada."
	chatRemoteCancelled   = "La operación ya no está activa; quedó cancelada. Gracias por avisar."
	chatCancelRefused     = "No puedo cancelar automáticamente esta operación porque el pago ya fue marcado o el estado no lo permite. Revisa la operación en QvaPay."
	chatCancelCleared     = "Pago marcado. La solicitud de cancelación queda sin efecto; la operación continúa."
	chatCancelRequested   = "Solicitud de cancelación recibida. La cancelación no es automática: requiere confirmación. Si ya pagaste, marca el pago en QvaPay. El operador fue avisado."
)

type chatWatchOfferReader interface {
	Offer(ctx context.Context, uuid string) (qvapay.Offer, error)
	User(ctx context.Context) (qvapay.User, error)
}

type chatWatchChat interface {
	Chat(ctx context.Context, offerUUID, order string) ([]qvapay.ChatMessage, error)
	SendChat(ctx context.Context, offerUUID, order, message string) (qvapay.ChatMessage, error)
}

type chatWatchMutator interface {
	Cancel(ctx context.Context, offerUUID, order string) (qvapay.MutationResult, error)
}

type chatWatchLocalOps interface {
	SetState(ctx context.Context, uuid, state string, now int64) error
}

type chatWatchExclusions interface {
	ExcludeOffer(ctx context.Context, uuid, source string, now int64) error
}

type chatWatchRecorder interface {
	Record(ctx context.Context, action, target string, payload []byte, actor string, now int64) error
}

type chatWatchMessageStore interface {
	SaveMessage(ctx context.Context, message edge.ChatMessage) error
}

type chatWatchNotifier interface {
	Send(ctx context.Context, text, key string) error
}

type chatNotifierClient struct {
	url   string
	token string
	http  *http.Client
}

func newChatNotifierClient() chatWatchNotifier {
	url := strings.TrimSpace(os.Getenv("NOTIFIER_URL"))
	if url == "" {
		return nil
	}
	return &chatNotifierClient{
		url: strings.TrimRight(url, "/"), token: strings.TrimSpace(os.Getenv("NOTIFIER_INTERNAL_TOKEN")),
		http: &http.Client{Timeout: 5 * time.Second},
	}
}

func (client *chatNotifierClient) Send(ctx context.Context, text, key string) error {
	if client == nil || strings.TrimSpace(text) == "" {
		return nil
	}
	payload, err := json.Marshal(map[string]string{"text": text, "dedupeKey": key})
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		client.url+"/notify", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	if client.token != "" {
		request.Header.Set("X-Notifier-Token", client.token)
	}
	response, err := client.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(response.Body, 512))
		return fmt.Errorf("notifier respondió %d: %s", response.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

type chatWatchStateStore interface {
	ListWatchOperations(ctx context.Context, completedSinceMS int64, limit int) ([]postgres.ChatWatchOperation, error)
	EnsureChatState(ctx context.Context, operationUUID string, baselineMS, nowMS int64) error
	ChatState(ctx context.Context, operationUUID string) (postgres.OperationChatState, error)
	MarkStartNotice(ctx context.Context, operationUUID string, nowMS int64) error
	MarkPaymentNotice(ctx context.Context, operationUUID string, nowMS int64) error
	MarkRatingNotice(ctx context.Context, operationUUID string, nowMS int64) error
	MarkCancelReply(ctx context.Context, operationUUID string, nowMS int64) error
	AdvanceChatMessages(ctx context.Context, operationUUID string, atMS int64, messageID string, nowMS int64) error
	ClaimChatCancel(ctx context.Context, operationUUID string, nowMS int64, cooldown time.Duration) (bool, error)
	ConfirmChatCancel(ctx context.Context, operationUUID string, nowMS int64) error
	ClearChatCancel(ctx context.Context, operationUUID string, nowMS int64) error
}

// operationChatWatcher vigila los chats de operaciones activas. Corre en el
// edge, separado del hunter: ninguna de sus consultas ni esperas toca el
// camino caliente de evaluación.
type operationChatWatcher struct {
	reader     chatWatchOfferReader
	chat       chatWatchChat
	mutations  chatWatchMutator
	states     chatWatchStateStore
	localOps   chatWatchLocalOps
	exclusions chatWatchExclusions
	recorder   chatWatchRecorder
	messages   chatWatchMessageStore
	notifier   chatWatchNotifier
	logger     *slog.Logger
	now        func() time.Time
	interval   time.Duration
	grace      time.Duration
	autoCancel bool

	ownMu   sync.Mutex
	ownUUID string

	logMu   sync.Mutex
	lastLog map[string]time.Time

	backoffMu sync.Mutex
	backoff   map[string]time.Time
}

func newOperationChatWatcher(
	reader chatWatchOfferReader,
	chat chatWatchChat,
	mutations chatWatchMutator,
	states chatWatchStateStore,
	localOps chatWatchLocalOps,
	exclusions chatWatchExclusions,
	recorder chatWatchRecorder,
	messages chatWatchMessageStore,
	logger *slog.Logger,
) *operationChatWatcher {
	if logger == nil {
		logger = slog.Default()
	}
	return &operationChatWatcher{
		reader: reader, chat: chat, mutations: mutations, states: states,
		localOps: localOps, exclusions: exclusions, recorder: recorder,
		messages: messages, logger: logger, now: time.Now,
		interval: defaultOperationChatInterval, grace: operationChatCancelGrace,
		autoCancel: true, lastLog: make(map[string]time.Time),
		backoff: make(map[string]time.Time),
	}
}

// Run ejecuta un tick inmediato y luego uno por intervalo hasta que el
// contexto termine.
func (watcher *operationChatWatcher) Run(ctx context.Context) {
	interval := watcher.interval
	if interval <= 0 {
		interval = defaultOperationChatInterval
	}
	watcher.logger.Info("vigilancia del chat de operaciones iniciada",
		"interval", interval.String(), "auto_cancel", watcher.autoCancel)
	watcher.tick(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			watcher.tick(ctx)
		}
	}
}

func (watcher *operationChatWatcher) tick(ctx context.Context) {
	if watcher == nil || watcher.states == nil || watcher.reader == nil || watcher.chat == nil {
		return
	}
	now := watcher.now()
	operations, err := watcher.states.ListWatchOperations(
		ctx, now.Add(-operationChatCompletedWindow).UnixMilli(), operationChatBatch)
	if err != nil {
		if ctx.Err() == nil {
			watcher.warn("chat_watch_list", "no se pudieron listar operaciones para el chat", "error", err)
		}
		return
	}
	for _, operation := range operations {
		if ctx.Err() != nil {
			return
		}
		operationCtx, cancel := context.WithTimeout(ctx, operationChatRequestTimeout)
		err := watcher.watchOperation(operationCtx, operation)
		cancel()
		if err != nil && ctx.Err() == nil {
			watcher.warn("chat_watch_"+operation.UUID,
				"vigilancia de chat falló", "operation_uuid", operation.UUID, "error", err)
		}
	}
}

func (watcher *operationChatWatcher) watchOperation(
	ctx context.Context,
	operation postgres.ChatWatchOperation,
) error {
	now := watcher.now()
	nowMS := now.UnixMilli()
	if until, ok := watcher.chatBackoffUntil(operation.UUID); ok && now.Before(until) {
		return nil
	}
	if err := watcher.states.EnsureChatState(ctx, operation.UUID, operation.CreatedAt, nowMS); err != nil {
		return err
	}
	state, err := watcher.states.ChatState(ctx, operation.UUID)
	if err != nil {
		return err
	}
	own, err := watcher.ownIdentity(ctx)
	if err != nil || own == "" {
		if err == nil {
			err = errors.New("no se pudo resolver la identidad propia")
		}
		return err
	}

	offer, offerErr := watcher.reader.Offer(ctx, operation.UUID)
	order := strings.TrimSpace(operation.OrderUUID)
	if order == "" && offerErr == nil {
		order = resolveChatOrder(offer, own)
	}
	counterparty := strings.TrimSpace(operation.CounterpartyID)
	if counterparty == "" || counterparty == own {
		counterparty = resolveChatCounterparty(offer, order, own)
	}
	if counterparty == own {
		counterparty = ""
	}
	status := ""
	if offerErr == nil {
		status = remoteOfferStatus(offer, order)
	}

	remoteClosed := false
	if offerErr != nil {
		var apiErr *qvapay.APIError
		remoteClosed = errors.As(offerErr, &apiErr) && apiErr.Status == http.StatusNotFound
	} else if status == "cancelled" || status == "canceled" || status == "open" {
		remoteClosed = true
	}
	if remoteClosed && operation.OfferType == "sell" &&
		(operation.State == "applied" || operation.State == "acknowledged") {
		if watcher.localOps != nil {
			_ = watcher.localOps.SetState(ctx, operation.UUID, "cancelled", nowMS)
		}
		if watcher.exclusions != nil {
			_ = watcher.exclusions.ExcludeOffer(ctx, operation.UUID, "chat_remote_cancelled", nowMS)
		}
		_ = watcher.states.ConfirmChatCancel(ctx, operation.UUID, nowMS)
		if state.CancelReplyAt == 0 {
			if _, err := watcher.chat.Chat(ctx, operation.UUID, order); err == nil {
				if err := watcher.send(ctx, operation, order, chatRemoteCancelled); err == nil {
					_ = watcher.states.MarkCancelReply(ctx, operation.UUID, nowMS)
				}
			}
		}
		watcher.record(ctx, "chat_remote_cancelled", operation.UUID, status, "QvaPay ya no mantiene la operación activa")
		return nil
	}

	if offerErr == nil && len(offer.Orders) > 0 && order == "" {
		// Oferta flexible sin orden resuelta: el chat y la cancelación deben
		// apuntar a la orden hija, nunca al padre completo.
		watcher.warn("chat_watch_order_"+operation.UUID,
			"operación flexible sin orden resuelta; no se toca el chat", "operation_uuid", operation.UUID)
		return nil
	}

	messages, err := watcher.chat.Chat(ctx, operation.UUID, order)
	if err != nil {
		var apiErr *qvapay.APIError
		if errors.As(err, &apiErr) &&
			(apiErr.Status == http.StatusForbidden || apiErr.Status == http.StatusNotFound) {
			watcher.setChatBackoff(operation.UUID, now.Add(operationChatForbiddenBackoff))
		}
		return err
	}
	watcher.clearChatBackoff(operation.UUID)

	completed := operation.State == "completed" || status == "completed"
	paid := operation.State == "paid" || status == "paid" || completed

	if state.StartNoticeAt == 0 &&
		(operation.State == "applied" || operation.State == "acknowledged") {
		needle := "valorar"
		text := chatStartSellNotice
		if operation.OfferType == "sell" {
			needle = "cancelar"
			text = chatStartBuyNotice
		}
		if nowMS-operation.CreatedAt < operationChatStartGrace.Milliseconds() {
			// Deja margen a que el aplicador envíe su bienvenida y el aviso no
			// se duplique. El siguiente tick lo revisará.
			return nil
		}
		if nowMS-operation.CreatedAt > operationChatStartWindow.Milliseconds() {
			// Operación antigua: no se envía una bienvenida tardía. Se marca
			// para no reevaluarla en cada tick.
			_ = watcher.states.MarkStartNotice(ctx, operation.UUID, nowMS)
			state.StartNoticeAt = nowMS
		} else if hasOwnMention(messages, own, needle) {
			_ = watcher.states.MarkStartNotice(ctx, operation.UUID, nowMS)
			state.StartNoticeAt = nowMS
		} else if err := watcher.send(ctx, operation, order, text); err == nil {
			_ = watcher.states.MarkStartNotice(ctx, operation.UUID, nowMS)
			state.StartNoticeAt = nowMS
			watcher.record(ctx, "chat_start_notice", operation.UUID, text, "")
		}
	}

	if paid && !completed && state.PaymentNoticeAt == 0 &&
		nowMS-operation.UpdatedAt <= operationChatPaymentWindow.Milliseconds() {
		text := paymentNoticeFor(operation.OfferType)
		if err := watcher.send(ctx, operation, order, text); err == nil {
			_ = watcher.states.MarkPaymentNotice(ctx, operation.UUID, nowMS)
			state.PaymentNoticeAt = nowMS
			watcher.record(ctx, "chat_payment_notice", operation.UUID, text, "")
		}
	}

	if completed && state.RatingNoticeAt == 0 {
		if err := watcher.send(ctx, operation, order, chatRatingText); err == nil {
			_ = watcher.states.MarkRatingNotice(ctx, operation.UUID, nowMS)
			state.RatingNoticeAt = nowMS
			watcher.record(ctx, "chat_rating_notice", operation.UUID, chatRatingText, "")
		}
	}

	skipCancelScan := false
	if watcher.autoCancel && operation.OfferType == "sell" && offerErr == nil {
		if state.CancelRequestedAt != 0 && state.CancelConfirmedAt == 0 {
			if paid {
				if err := watcher.clearPendingCancel(ctx, operation, order, &state, nowMS); err != nil {
					return nil
				}
				skipCancelScan = true
			} else if nowMS-state.CancelRequestedAt >= watcher.grace.Milliseconds() {
				if err := watcher.cancelAfterGrace(ctx, operation, order, &state, messages, status, nowMS); err != nil {
					return nil
				}
				return nil
			} else {
				if state.CancelReplyAt == 0 {
					if err := watcher.sendCancelPending(ctx, operation, order, &state, nowMS); err != nil {
						return nil
					}
				}
				return nil
			}
		}
		if !skipCancelScan {
			pending := newChatMessages(messages, state.LastMessageAt)
			if state.CancelReplyAt != 0 && state.CancelConfirmedAt == 0 && state.CancelRequestedAt == 0 {
				// Un rechazo anterior no debe ocultar la solicitud para siempre:
				// si QvaPay pasa a processing, se reintenta aunque el cursor ya
				// hubiera avanzado en un despliegue previo.
				pending = messages
			}
			for _, message := range pending {
				if message.IsModerator || counterparty == "" || message.PeerID != counterparty {
					continue
				}
				if message.CreatedAt < operation.CreatedAt ||
					message.CreatedAt < now.Add(-operationChatMessageMaxAge).UnixMilli() {
					continue
				}
				if !cancelIntent(message.Message) {
					continue
				}
				if paid || status != "processing" {
					if state.CancelReplyAt == 0 {
						if err := watcher.send(ctx, operation, order, chatCancelRefused); err != nil {
							return nil
						}
						_ = watcher.states.MarkCancelReply(ctx, operation.UUID, nowMS)
						watcher.record(ctx, "chat_cancel_refused", operation.UUID, message.Message, "paid_or_not_processing")
						watcher.notify(ctx, fmt.Sprintf(
							"⚠️ La contraparte de %s pidió cancelar, pero el pago ya está marcado o QvaPay no está en processing. No se canceló.",
							operation.UUID), "chat-cancel-refused:"+operation.UUID)
					}
					// No se avanza el cursor: si QvaPay pasa a processing, se
					// reintenta la cancelación sin volver a avisar.
					return nil
				}
				if operation.State != "applied" && operation.State != "acknowledged" {
					return nil
				}
				if state.CancelRequestedAt != 0 {
					return nil
				}
				claimed, claimErr := watcher.states.ClaimChatCancel(ctx, operation.UUID, nowMS, 0)
				if claimErr != nil {
					return claimErr
				}
				if !claimed {
					return nil
				}
				state.CancelRequestedAt = nowMS
				if err := watcher.sendCancelPending(ctx, operation, order, &state, nowMS); err != nil {
					return nil
				}
				return nil
			}
		}
	}

	if !watcher.autoCancel && operation.OfferType == "sell" && offerErr == nil {
		for _, message := range newChatMessages(messages, state.LastMessageAt) {
			if message.IsModerator || counterparty == "" || message.PeerID != counterparty {
				continue
			}
			if message.CreatedAt < operation.CreatedAt ||
				message.CreatedAt < now.Add(-operationChatMessageMaxAge).UnixMilli() {
				continue
			}
			if !cancelIntent(message.Message) || state.CancelReplyAt != 0 {
				continue
			}
			text := chatCancelRequested
			reason := "solicitud registrada; sin autocancelación"
			if paid {
				text = chatCancelRefused
				reason = "pago ya marcado"
			}
			if err := watcher.send(ctx, operation, order, text); err != nil {
				return nil
			}
			_ = watcher.states.MarkCancelReply(ctx, operation.UUID, nowMS)
			state.CancelReplyAt = nowMS
			watcher.record(ctx, "chat_cancel_requested", operation.UUID, message.Message, reason)
			watcher.notify(ctx, fmt.Sprintf(
				"⚠️ La contraparte de %s pidió cancelar. No se canceló automáticamente; revisa la operación y confirma si procede.",
				operation.UUID), "chat-cancel-requested:"+operation.UUID+":"+message.ID)
			break
		}
	}

	watcher.advance(ctx, operation.UUID, messages, nowMS)
	return nil
}

func (watcher *operationChatWatcher) sendCancelPending(
	ctx context.Context,
	operation postgres.ChatWatchOperation,
	order string,
	state *postgres.OperationChatState,
	nowMS int64,
) error {
	minutes := int(watcher.grace.Minutes())
	if minutes < 1 {
		minutes = 1
	}
	text := fmt.Sprintf(
		"Solicitud de cancelación recibida. Si no se marca el pago en %d minutos, la operación se cancelará. Si ya pagaste, marca el pago en QvaPay.",
		minutes)
	if err := watcher.send(ctx, operation, order, text); err != nil {
		return err
	}
	_ = watcher.states.MarkCancelReply(ctx, operation.UUID, nowMS)
	state.CancelReplyAt = nowMS
	watcher.record(ctx, "chat_cancel_pending", operation.UUID, text, "")
	watcher.notify(ctx, fmt.Sprintf(
		"⚠️ La contraparte de %s pidió cancelar. Si ya pagaste, marca el pago antes de %d minutos; si no, la operación se cancelará.",
		operation.UUID, minutes), fmt.Sprintf("chat-cancel-pending:%s:%d", operation.UUID, state.CancelRequestedAt))
	return nil
}

func (watcher *operationChatWatcher) clearPendingCancel(
	ctx context.Context,
	operation postgres.ChatWatchOperation,
	order string,
	state *postgres.OperationChatState,
	nowMS int64,
) error {
	if err := watcher.send(ctx, operation, order, chatCancelCleared); err != nil {
		return err
	}
	_ = watcher.states.ClearChatCancel(ctx, operation.UUID, nowMS)
	state.CancelRequestedAt = 0
	state.CancelReplyAt = 0
	watcher.record(ctx, "chat_cancel_cleared", operation.UUID, chatCancelCleared, "pago marcado")
	watcher.notify(ctx, fmt.Sprintf(
		"✅ Pago marcado en %s; la solicitud de cancelación quedó sin efecto.", operation.UUID),
		fmt.Sprintf("chat-cancel-cleared:%s:%d", operation.UUID, nowMS))
	return nil
}

func (watcher *operationChatWatcher) cancelAfterGrace(
	ctx context.Context,
	operation postgres.ChatWatchOperation,
	order string,
	state *postgres.OperationChatState,
	messages []qvapay.ChatMessage,
	status string,
	nowMS int64,
) error {
	if status != "processing" {
		watcher.record(ctx, "chat_cancel_wait_status", operation.UUID, status, "QvaPay no está en processing")
		return nil
	}
	if _, err := watcher.mutations.Cancel(ctx, operation.UUID, order); err != nil {
		watcher.record(ctx, "chat_cancel_failed", operation.UUID, status, "QvaPay rechazó la cancelación")
		watcher.notify(ctx, fmt.Sprintf(
			"⚠️ No se pudo cancelar %s tras la solicitud de la contraparte; QvaPay rechazó la cancelación.",
			operation.UUID), fmt.Sprintf("chat-cancel-failed:%s:%d", operation.UUID, nowMS/60000))
		return nil
	}
	if watcher.exclusions != nil {
		_ = watcher.exclusions.ExcludeOffer(ctx, operation.UUID, "chat_cancel", nowMS)
	}
	if watcher.localOps != nil {
		_ = watcher.localOps.SetState(ctx, operation.UUID, "cancelled", nowMS)
	}
	_ = watcher.states.ConfirmChatCancel(ctx, operation.UUID, nowMS)
	_ = watcher.send(ctx, operation, order, chatCancelConfirmed)
	watcher.record(ctx, "chat_cancel_confirmed", operation.UUID, status, "solicitud de la contraparte")
	watcher.notify(ctx, fmt.Sprintf(
		"❌ Operación %s cancelada tras la solicitud de la contraparte y %d minutos sin pago.",
		operation.UUID, int(watcher.grace.Minutes())), fmt.Sprintf("chat-cancel-confirmed:%s", operation.UUID))
	watcher.advance(ctx, operation.UUID, messages, nowMS)
	return nil
}

func (watcher *operationChatWatcher) chatBackoffUntil(operationUUID string) (time.Time, bool) {
	watcher.backoffMu.Lock()
	defer watcher.backoffMu.Unlock()
	until, ok := watcher.backoff[operationUUID]
	return until, ok
}

func (watcher *operationChatWatcher) setChatBackoff(operationUUID string, until time.Time) {
	watcher.backoffMu.Lock()
	watcher.backoff[operationUUID] = until
	watcher.backoffMu.Unlock()
}

func (watcher *operationChatWatcher) clearChatBackoff(operationUUID string) {
	watcher.backoffMu.Lock()
	delete(watcher.backoff, operationUUID)
	watcher.backoffMu.Unlock()
}

func (watcher *operationChatWatcher) notify(ctx context.Context, text, key string) {
	if watcher.notifier == nil {
		return
	}
	notifyCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := watcher.notifier.Send(notifyCtx, text, key); err != nil {
		watcher.warn("chat_notify", "no se pudo avisar al operador por Telegram", "error", err)
	}
}

func (watcher *operationChatWatcher) advance(
	ctx context.Context,
	operationUUID string,
	messages []qvapay.ChatMessage,
	nowMS int64,
) {
	latest, id := latestChatMessage(messages)
	if latest <= 0 {
		return
	}
	_ = watcher.states.AdvanceChatMessages(ctx, operationUUID, latest, id, nowMS)
}

func (watcher *operationChatWatcher) send(
	ctx context.Context,
	operation postgres.ChatWatchOperation,
	order, text string,
) error {
	sent, err := watcher.chat.SendChat(ctx, operation.UUID, order, text)
	if err != nil {
		return err
	}
	if watcher.messages != nil {
		id := sent.ID
		if id == "" {
			id = chatWatcherMessageID()
		}
		createdAt := sent.CreatedAt
		if createdAt == 0 {
			createdAt = watcher.now().UnixMilli()
		}
		_ = watcher.messages.SaveMessage(ctx, edge.ChatMessage{
			ID: id, OperationUUID: operation.UUID, OrderUUID: order,
			Message: text, Direction: "out", CreatedAt: createdAt,
		})
	}
	return nil
}

func (watcher *operationChatWatcher) record(
	ctx context.Context,
	action, operationUUID, detail, reason string,
) {
	if watcher.recorder == nil {
		return
	}
	payload, _ := json.Marshal(map[string]string{"detail": detail, "reason": reason})
	_ = watcher.recorder.Record(ctx, action, operationUUID, payload, "chat-watcher", watcher.now().UnixMilli())
}

func (watcher *operationChatWatcher) ownIdentity(ctx context.Context) (string, error) {
	watcher.ownMu.Lock()
	defer watcher.ownMu.Unlock()
	if watcher.ownUUID != "" {
		return watcher.ownUUID, nil
	}
	user, err := watcher.reader.User(ctx)
	if err != nil {
		return "", err
	}
	watcher.ownUUID = strings.TrimSpace(user.UUID)
	return watcher.ownUUID, nil
}

func (watcher *operationChatWatcher) warn(key, message string, args ...any) {
	watcher.logMu.Lock()
	last := watcher.lastLog[key]
	if !last.IsZero() && watcher.now().Sub(last) < operationChatLogInterval {
		watcher.logMu.Unlock()
		return
	}
	watcher.lastLog[key] = watcher.now()
	watcher.logMu.Unlock()
	watcher.logger.Warn(message, args...)
}

func paymentNoticeFor(offerType string) string {
	if offerType == "buy" {
		// Mi venta: la contraparte compra QUSD y marca el pago. El bot
		// confirma que lo revisará antes de liberar el saldo.
		return chatPaymentSellerText
	}
	// Mi compra: yo marco el pago; la contraparte revisa y libera.
	return chatPaymentBuyerText
}

func resolveChatOrder(offer qvapay.Offer, own string) string {
	if own == "" || len(offer.Orders) == 0 {
		return ""
	}
	for _, order := range offer.Orders {
		if partyUUID(order.Taker) == own {
			return strings.TrimSpace(order.UUID)
		}
	}
	if partyUUID(offer.User) == own {
		// Soy el creador de la oferta flexible: la orden activa es la que
		// tomó la contraparte.
		for _, order := range offer.Orders {
			if taker := partyUUID(order.Taker); taker != "" && taker != own {
				return strings.TrimSpace(order.UUID)
			}
		}
	}
	if len(offer.Orders) == 1 {
		return strings.TrimSpace(offer.Orders[0].UUID)
	}
	return ""
}

func resolveChatCounterparty(offer qvapay.Offer, order, own string) string {
	if own == "" {
		return ""
	}
	creator := partyUUID(offer.User)
	if creator == "" {
		creator = strings.TrimSpace(offer.OwnerUUID)
	}
	peer := partyUUID(offer.Peer)
	if order != "" {
		for _, item := range offer.Orders {
			if strings.TrimSpace(item.UUID) != order {
				continue
			}
			taker := partyUUID(item.Taker)
			if creator != "" && creator != own {
				return creator
			}
			if taker != "" && taker != own {
				return taker
			}
		}
	}
	if creator != "" && creator != own {
		return creator
	}
	if peer != "" && peer != own {
		return peer
	}
	return ""
}

func remoteOfferStatus(offer qvapay.Offer, order string) string {
	if order != "" {
		for _, item := range offer.Orders {
			if strings.TrimSpace(item.UUID) == order {
				return strings.ToLower(strings.TrimSpace(item.Status))
			}
		}
	}
	return strings.ToLower(strings.TrimSpace(offer.Status))
}

func partyUUID(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var party struct {
		UUID string `json:"uuid"`
	}
	if err := json.Unmarshal(raw, &party); err != nil {
		return ""
	}
	return strings.TrimSpace(party.UUID)
}

func newChatMessages(messages []qvapay.ChatMessage, afterMS int64) []qvapay.ChatMessage {
	result := make([]qvapay.ChatMessage, 0, len(messages))
	for _, message := range messages {
		if message.CreatedAt <= afterMS {
			continue
		}
		result = append(result, message)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].CreatedAt == result[j].CreatedAt {
			return result[i].ID < result[j].ID
		}
		return result[i].CreatedAt < result[j].CreatedAt
	})
	return result
}

func latestChatMessage(messages []qvapay.ChatMessage) (int64, string) {
	var at int64
	var id string
	for _, message := range messages {
		if message.CreatedAt > at || (message.CreatedAt == at && message.ID > id) {
			at, id = message.CreatedAt, message.ID
		}
	}
	return at, id
}

func hasOwnMention(messages []qvapay.ChatMessage, own, needle string) bool {
	for _, message := range messages {
		if message.IsModerator || own == "" || message.PeerID != own {
			continue
		}
		if strings.Contains(normalizeChatText(message.Message), needle) {
			return true
		}
	}
	return false
}

// cancelIntent detecta una petición de cancelación sin dispararse con
// negaciones del tipo "no canceles" ni con el aviso que envía el propio bot.
func cancelIntent(text string) bool {
	normalized := normalizeChatText(text)
	if normalized == "" {
		return false
	}
	for _, negation := range []string{
		"no cancel", "no anul", "no desist", "sin cancel", "sin anul",
		"no quiero cancelar", "no quiero anular", "no canceles", "no anules",
	} {
		if strings.Contains(normalized, negation) {
			return false
		}
	}
	for _, phrase := range []string{
		"cancelar", "cancela", "cancelen", "cancele", "anular", "anula", "anulen",
		"desistir", "desisto", "no quiero continuar", "no voy a pagar",
		"no puedo pagar", "no pagare", "me arrepiento", "cancel",
	} {
		if strings.Contains(normalized, phrase) {
			return true
		}
	}
	return false
}

func normalizeChatText(text string) string {
	var builder strings.Builder
	for _, r := range strings.ToLower(text) {
		switch r {
		case 'á', 'à', 'ä', 'â':
			r = 'a'
		case 'é', 'è', 'ë', 'ê':
			r = 'e'
		case 'í', 'ì', 'ï', 'î':
			r = 'i'
		case 'ó', 'ò', 'ö', 'ô':
			r = 'o'
		case 'ú', 'ù', 'ü', 'û':
			r = 'u'
		case 'ñ':
			r = 'n'
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsSpace(r) {
			builder.WriteRune(r)
		} else {
			builder.WriteByte(' ')
		}
	}
	return strings.Join(strings.Fields(builder.String()), " ")
}

func chatWatcherMessageID() string {
	var buffer [16]byte
	if _, err := rand.Read(buffer[:]); err != nil {
		return fmt.Sprintf("chat-watcher-%d", time.Now().UnixNano())
	}
	return fmt.Sprintf("chat-watcher-%x", buffer)
}
