package magda

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AGR55/QvaApp/services/shared/decimal"
)

// CachedBalance es la última foto de una moneda recibida de Magda.
type CachedBalance struct {
	Partner   decimal.Value
	UpdatedAt time.Time
}

// PartnerStat es la vista que usa el camino de decisión.
type PartnerStat struct {
	Value     decimal.Value
	UpdatedAt time.Time
}

// Stats resume el estado del poller para métricas y diagnóstico.
type Stats struct {
	Up              bool
	HasData         bool
	LastSuccess     time.Time
	CacheAge        time.Duration
	LastError       string
	PollFailures    uint64
	PublishFailures uint64
	Balances        map[string]PartnerStat
}

// Bridge mantiene la caché de fiat de la pareja. El hot path llama solo a
// PartnerFiat, que no hace I/O.
type Bridge struct {
	client       *Client
	staleAfter   time.Duration
	pollInterval time.Duration
	logger       *slog.Logger
	now          func() time.Time

	mu              sync.RWMutex
	balances        map[string]CachedBalance
	lastSuccess     time.Time
	lastAttempt     time.Time
	lastError       string
	failing         bool
	staleLogged     bool
	pollFailures    atomic.Uint64
	publishFailures atomic.Uint64
}

// NewBridge devuelve nil cuando no hay token; trading-core sigue funcionando
// sin puente.
func NewBridge(config Config, logger *slog.Logger) *Bridge {
	if !config.Enabled() {
		return nil
	}
	if config.PollInterval <= 0 {
		config.PollInterval = DefaultPollMS * time.Millisecond
	}
	if config.StaleAfter <= 0 {
		config.StaleAfter = DefaultStaleMS * time.Millisecond
	}
	return &Bridge{
		client:       NewClient(config),
		staleAfter:   config.StaleAfter,
		pollInterval: config.PollInterval,
		logger:       logger,
		now:          time.Now,
		balances:     map[string]CachedBalance{},
	}
}

// Run consulta a Magda cada pollInterval. Es la única ruta que hace I/O de
// lectura del puente.
func (bridge *Bridge) Run(ctx context.Context) {
	if bridge == nil || bridge.client == nil {
		return
	}
	bridge.poll(ctx)
	ticker := time.NewTicker(bridge.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			bridge.poll(ctx)
		}
	}
}

func (bridge *Bridge) poll(ctx context.Context) {
	if bridge == nil || bridge.client == nil {
		return
	}
	now := bridge.now()
	snapshot, err := bridge.client.Fiat(ctx)
	if err != nil {
		bridge.pollFailures.Add(1)
		bridge.mu.Lock()
		bridge.lastAttempt = now
		bridge.lastError = err.Error()
		firstFailure := !bridge.failing
		bridge.failing = true
		stale := bridge.lastSuccess.IsZero() || now.Sub(bridge.lastSuccess) > bridge.staleAfter
		logStale := stale && !bridge.staleLogged
		if logStale {
			bridge.staleLogged = true
		}
		bridge.mu.Unlock()
		if bridge.logger != nil {
			if firstFailure {
				bridge.logger.Warn("lectura del puente fiat Magda falló; se conserva la última caché",
					"error", err)
			}
			if logStale {
				bridge.logger.Warn("caché del puente fiat Magda vencida; se usará solo el fiat propio",
					"stale_ms", bridge.staleAfter.Milliseconds())
			}
		}
		return
	}
	balances := make(map[string]CachedBalance, len(snapshot.Balances))
	for coin, item := range snapshot.Balances {
		partner := item.Partner
		if partner.Sign() < 0 {
			partner = decimal.Zero()
		}
		balances[coin] = CachedBalance{Partner: partner, UpdatedAt: item.PartnerUpdatedAt}
	}
	bridge.mu.Lock()
	wasFailing := bridge.failing || bridge.staleLogged
	bridge.balances = balances
	bridge.lastSuccess = now
	bridge.lastAttempt = now
	bridge.lastError = ""
	bridge.failing = false
	bridge.staleLogged = false
	bridge.mu.Unlock()
	if wasFailing && bridge.logger != nil {
		bridge.logger.Info("puente fiat Magda recuperado",
			"markets", len(balances))
	}
}

// PartnerFiat devuelve el fiat de Magda que el hot path puede sumar. Si la
// caché nunca se llenó o superó staleAfter, devuelve cero.
func (bridge *Bridge) PartnerFiat(coin string) decimal.Value {
	if bridge == nil {
		return decimal.Zero()
	}
	bridge.mu.RLock()
	defer bridge.mu.RUnlock()
	if bridge.lastSuccess.IsZero() {
		return decimal.Zero()
	}
	age := bridge.now().Sub(bridge.lastSuccess)
	if age < 0 {
		age = 0
	}
	if age > bridge.staleAfter {
		return decimal.Zero()
	}
	item, ok := bridge.balances[coin]
	if !ok || item.Partner.Sign() <= 0 {
		return decimal.Zero()
	}
	return item.Partner
}

// CachedBalance devuelve la entrada cruda; se usa para diagnóstico.
func (bridge *Bridge) CachedBalance(coin string) (CachedBalance, bool) {
	if bridge == nil {
		return CachedBalance{}, false
	}
	bridge.mu.RLock()
	defer bridge.mu.RUnlock()
	item, ok := bridge.balances[coin]
	return item, ok
}

// Stats devuelve una foto consistente para /metrics.
func (bridge *Bridge) Stats(now time.Time) Stats {
	if bridge == nil {
		return Stats{}
	}
	bridge.mu.RLock()
	defer bridge.mu.RUnlock()
	stats := Stats{
		HasData:         !bridge.lastSuccess.IsZero(),
		LastSuccess:     bridge.lastSuccess,
		LastError:       bridge.lastError,
		PollFailures:    bridge.pollFailures.Load(),
		PublishFailures: bridge.publishFailures.Load(),
		Balances:        make(map[string]PartnerStat, len(bridge.balances)),
	}
	if !bridge.lastSuccess.IsZero() {
		age := now.Sub(bridge.lastSuccess)
		if age < 0 {
			age = 0
		}
		stats.CacheAge = age
		stats.Up = age <= bridge.staleAfter
	}
	for coin, item := range bridge.balances {
		value := item.Partner
		if !stats.Up {
			value = decimal.Zero()
		}
		stats.Balances[coin] = PartnerStat{Value: value, UpdatedAt: item.UpdatedAt}
	}
	return stats
}

// PublishOwnFiat publica la foto propia sin afectar al camino de decisión.
func (bridge *Bridge) PublishOwnFiat(
	ctx context.Context,
	balances map[string]decimal.Value,
	sequence int64,
	observedAt time.Time,
) error {
	if bridge == nil || bridge.client == nil {
		return nil
	}
	if err := bridge.client.PublishOwnFiat(ctx, balances, sequence, observedAt); err != nil {
		bridge.publishFailures.Add(1)
		return err
	}
	return nil
}

// CreateHandoff delega en el cliente HTTP del puente.
func (bridge *Bridge) CreateHandoff(ctx context.Context, handoff Handoff) (Handoff, error) {
	if bridge == nil || bridge.client == nil {
		return Handoff{}, ErrBridgeDisabled
	}
	return bridge.client.CreateHandoff(ctx, handoff)
}

// GetHandoff consulta el estado de un traspaso en Magda.
func (bridge *Bridge) GetHandoff(ctx context.Context, offerUUID string) (Handoff, error) {
	if bridge == nil || bridge.client == nil {
		return Handoff{}, ErrBridgeDisabled
	}
	return bridge.client.GetHandoff(ctx, offerUUID)
}

// Debit delega en el cliente. La cobertura lo usa con su propia clave
// idempotente y su propio backoff.
func (bridge *Bridge) Debit(
	ctx context.Context,
	coin string,
	amount decimal.Value,
	idempotencyKey, reason string,
) (DebitResult, error) {
	if bridge == nil || bridge.client == nil {
		return DebitResult{}, ErrBridgeDisabled
	}
	return bridge.client.Debit(ctx, coin, amount, idempotencyKey, reason)
}
