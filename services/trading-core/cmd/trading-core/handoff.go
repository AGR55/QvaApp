package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AGR55/QvaApp/services/trading-core/internal/handoff"
	"github.com/AGR55/QvaApp/services/trading-core/internal/magda"
	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/postgres"
)

const (
	handoffPollInterval = 5 * time.Second
	handoffPollLimit    = 50
	handoffCallTimeout  = 5 * time.Second
)

type handoffMagdaClient interface {
	CreateHandoff(ctx context.Context, item magda.Handoff) (magda.Handoff, error)
	GetHandoff(ctx context.Context, offerUUID string) (magda.Handoff, error)
}

type handoffRepository interface {
	Get(ctx context.Context, offerUUID string) (postgres.OfferHandoff, error)
	Save(ctx context.Context, item postgres.OfferHandoff) error
	UpdateStatus(ctx context.Context, offerUUID, status, orderUUID, message string, now int64) (bool, error)
	Pending(ctx context.Context, limit int) ([]postgres.OfferHandoff, error)
	LatestCandidate(ctx context.Context, offerUUID string) (postgres.OfferHandoffCandidate, error)
}

type handoffExclusionRepository interface {
	ExcludeOffer(ctx context.Context, offerUUID, source string, now int64) error
	AllowOfferBySource(ctx context.Context, offerUUID, source string) error
}

// handoffService traspasa ofertas bloqueadas a Magda y sincroniza su estado.
// Vive en trading-core para usar el socket Unix y los tokens del puente sin
// exponerlos al edge ni al notifier.
type handoffService struct {
	magda      handoffMagdaClient
	store      handoffRepository
	exclusions handoffExclusionRepository
	refresh    func(context.Context)
	notify     func(context.Context, string, string)
	logger     *slog.Logger
	now        func() time.Time
	pollEvery  time.Duration

	mu         sync.Mutex
	created    atomic.Uint64
	applied    atomic.Uint64
	failed     atomic.Uint64
	pollErrors atomic.Uint64
}

func newHandoffService(
	client handoffMagdaClient,
	store handoffRepository,
	exclusions handoffExclusionRepository,
	refresh func(context.Context),
	notify func(context.Context, string, string),
	logger *slog.Logger,
) *handoffService {
	return &handoffService{
		magda: client, store: store, exclusions: exclusions,
		refresh: refresh, notify: notify, logger: logger,
		now: time.Now, pollEvery: handoffPollInterval,
	}
}

type handoffStats struct {
	Created    uint64
	Applied    uint64
	Failed     uint64
	PollErrors uint64
}

func (service *handoffService) Stats() handoffStats {
	if service == nil {
		return handoffStats{}
	}
	return handoffStats{
		Created: service.created.Load(), Applied: service.applied.Load(),
		Failed: service.failed.Load(), PollErrors: service.pollErrors.Load(),
	}
}

// Create solicita el traspaso una sola vez por oferta. Si ya existe un
// traspaso pending/applied devuelve la fila local sin volver a llamar a Magda;
// si Magda responde failed lo registra sin excluir la oferta para que el
// operador pueda reconsiderarla.
func (service *handoffService) Create(
	ctx context.Context,
	offerUUID, rawReason string,
) (postgres.OfferHandoff, error) {
	if service == nil || service.magda == nil || service.store == nil {
		return postgres.OfferHandoff{}, errors.New("traspaso a Magda no configurado")
	}
	offerUUID = strings.TrimSpace(offerUUID)
	if offerUUID == "" {
		return postgres.OfferHandoff{}, errors.New("falta offerUuid")
	}
	reason, ok := handoff.ParseReason(rawReason)
	if rawReason == "" {
		reason, ok = handoff.ReasonManual, true
	}
	if !ok {
		return postgres.OfferHandoff{}, errors.New("motivo de traspaso inválido")
	}

	service.mu.Lock()
	defer service.mu.Unlock()

	existing, err := service.store.Get(ctx, offerUUID)
	switch {
	case err == nil:
		if existing.Status == "pending" || existing.Status == "applied" {
			if err := service.ensureExclusion(ctx, offerUUID); err != nil {
				return postgres.OfferHandoff{}, err
			}
			return existing, nil
		}
		if existing.Status == "failed" {
			// Un traspaso fallido no bloquea la oferta. Se mantiene el
			// registro para no reenviarla idempotentemente a Magda.
			service.removeExclusion(ctx, offerUUID)
			return existing, nil
		}
	case !errors.Is(err, postgres.ErrOfferHandoffNotFound):
		return postgres.OfferHandoff{}, err
	}

	candidate, err := service.store.LatestCandidate(ctx, offerUUID)
	if err != nil {
		return postgres.OfferHandoff{}, err
	}
	request := candidate.ToMagda(reason)
	callCtx, cancel := context.WithTimeout(ctx, handoffCallTimeout)
	remote, err := service.magda.CreateHandoff(callCtx, request)
	cancel()
	if err != nil {
		service.failed.Add(1)
		return postgres.OfferHandoff{}, fmt.Errorf("magda no aceptó el traspaso: %w", err)
	}
	status := strings.ToLower(strings.TrimSpace(remote.Status))
	if status == "" {
		status = "pending"
	}
	switch status {
	case "pending", "applied", "failed":
	default:
		return postgres.OfferHandoff{}, fmt.Errorf("magda devolvió un estado de traspaso inválido")
	}
	now := service.now().UnixMilli()
	row := postgres.OfferHandoff{
		OfferUUID: offerUUID, EventID: candidate.EventID,
		Coin: strings.ToUpper(strings.TrimSpace(candidate.Coin)), Side: candidate.Side,
		Amount: candidate.Amount, Receive: candidate.Receive, Rate: candidate.Rate,
		Reason: string(reason), RequestedAmount: candidate.Amount,
		Status: status, OrderUUID: strings.TrimSpace(remote.OrderUUID),
		Error: strings.TrimSpace(remote.Error), CreatedAt: now, UpdatedAt: now,
	}
	if err := service.store.Save(ctx, row); err != nil {
		// Aunque falle la persistencia local, QvaApply no debe aplicar una
		// oferta que Magda ya aceptó como traspaso.
		if status != "failed" {
			_ = service.ensureExclusion(ctx, offerUUID)
		}
		return postgres.OfferHandoff{}, err
	}
	if status == "failed" {
		service.failed.Add(1)
		service.removeExclusion(ctx, offerUUID)
		return row, nil
	}
	if err := service.ensureExclusion(ctx, offerUUID); err != nil {
		return postgres.OfferHandoff{}, err
	}
	service.created.Add(1)
	if service.logger != nil {
		service.logger.Info("oferta traspasada a Magda",
			"offer_uuid", offerUUID, "coin", row.Coin, "amount", row.Amount,
			"reason", row.Reason, "status", row.Status)
	}
	return row, nil
}

func (service *handoffService) ensureExclusion(ctx context.Context, offerUUID string) error {
	if service.exclusions == nil {
		return errors.New("exclusiones de ofertas no configuradas")
	}
	if err := service.exclusions.ExcludeOffer(
		ctx, offerUUID, postgres.OfferHandoffExclusionSource, service.now().UnixMilli(),
	); err != nil {
		if service.logger != nil {
			service.logger.Warn("no se pudo excluir la oferta traspasada",
				"offer_uuid", offerUUID, "error", err)
		}
		return err
	}
	if service.refresh != nil {
		service.refresh(ctx)
	}
	return nil
}

func (service *handoffService) removeExclusion(ctx context.Context, offerUUID string) {
	if service.exclusions == nil {
		return
	}
	if err := service.exclusions.AllowOfferBySource(
		ctx, offerUUID, postgres.OfferHandoffExclusionSource,
	); err != nil {
		if service.logger != nil {
			service.logger.Warn("no se pudo liberar la exclusión de un traspaso fallido",
				"offer_uuid", offerUUID, "error", err)
		}
		return
	}
	if service.refresh != nil {
		service.refresh(ctx)
	}
}

// Run consulta el estado de los traspasos pendientes para detectar applied o
// failed sin intervención del operador.
func (service *handoffService) Run(ctx context.Context) {
	if service == nil {
		return
	}
	interval := service.pollEvery
	if interval <= 0 {
		interval = handoffPollInterval
	}
	_ = service.PollOnce(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = service.PollOnce(ctx)
		}
	}
}

func (service *handoffService) PollOnce(ctx context.Context) error {
	if service == nil || service.magda == nil || service.store == nil {
		return nil
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	rows, err := service.store.Pending(ctx, handoffPollLimit)
	if err != nil {
		service.pollErrors.Add(1)
		return err
	}
	for _, row := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		service.pollOne(ctx, row)
	}
	return nil
}

func (service *handoffService) pollOne(ctx context.Context, row postgres.OfferHandoff) {
	callCtx, cancel := context.WithTimeout(ctx, handoffCallTimeout)
	remote, err := service.magda.GetHandoff(callCtx, row.OfferUUID)
	cancel()
	if err != nil {
		service.pollErrors.Add(1)
		if service.logger != nil && !errors.Is(err, magda.ErrHandoffNotFound) {
			service.logger.Warn("no se pudo consultar el traspaso en Magda",
				"offer_uuid", row.OfferUUID, "error", err)
		}
		return
	}
	status := strings.ToLower(strings.TrimSpace(remote.Status))
	if status == "" || status == "pending" || status == row.Status {
		return
	}
	now := service.now().UnixMilli()
	switch status {
	case "applied":
		updated, err := service.store.UpdateStatus(
			ctx, row.OfferUUID, "applied", remote.OrderUUID, "", now,
		)
		if err != nil {
			service.pollErrors.Add(1)
			return
		}
		if updated {
			service.applied.Add(1)
			if service.notify != nil {
				service.notify(ctx, fmt.Sprintf(
					"✅ Magda aplicó la oferta traspasada %s de %s (%s QUSD).",
					row.OfferUUID, row.Coin, row.Amount),
					"handoff-applied:"+row.OfferUUID)
			}
		}
	case "failed":
		message := strings.TrimSpace(remote.Error)
		if message == "" {
			message = "Magda no pudo aplicar la oferta"
		}
		updated, err := service.store.UpdateStatus(
			ctx, row.OfferUUID, "failed", remote.OrderUUID, message, now,
		)
		if err != nil {
			service.pollErrors.Add(1)
			return
		}
		if updated {
			service.failed.Add(1)
			service.removeExclusion(ctx, row.OfferUUID)
			if service.notify != nil {
				service.notify(ctx, fmt.Sprintf(
					"⚠️ Magda no pudo aplicar la oferta traspasada %s de %s (%s QUSD): %s. La oferta queda disponible para reconsiderarla.",
					row.OfferUUID, row.Coin, row.Amount, truncateHandoffError(message)),
					"handoff-failed:"+row.OfferUUID)
			}
		}
	}
}

func truncateHandoffError(message string) string {
	message = strings.TrimSpace(message)
	runes := []rune(message)
	if len(runes) > 160 {
		return string(runes[:160]) + "…"
	}
	return message
}
