package magda

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AGR55/QvaApp/services/shared/decimal"
	"github.com/AGR55/QvaApp/services/trading-core/internal/runtimeconfig"
)

// LocalFiatMover aplica el crédito local de cobertura al runtime config.
type LocalFiatMover interface {
	ApplyFiatMovementResult(context.Context, runtimeconfig.FiatMovement) (runtimeconfig.FiatMovementResult, error)
}

type localFiatLoader interface {
	Load(context.Context) (runtimeconfig.Config, int64, error)
}

// CoverStore persiste las coberturas pendientes para sobrevivir reinicios.
type CoverStore interface {
	Save(context.Context, CoverTask) error
	Delete(context.Context, string) error
	Load(context.Context) ([]CoverTask, error)
}

// CoverTask es una cobertura pendiente. OperationID es también la clave
// idempotente frente a Magda.
type CoverTask struct {
	OperationID   string `json:"operationId"`
	Coin          string `json:"coin"`
	Amount        string `json:"amount"`
	Reason        string `json:"reason"`
	Attempts      int    `json:"attempts"`
	NextAtMS      int64  `json:"nextAt"`
	Alerted       bool   `json:"alerted"`
	LastAlertAtMS int64  `json:"lastAlertAt,omitempty"`
}

type debitClient interface {
	Debit(context.Context, string, decimal.Value, string, string) (DebitResult, error)
}

type coverState struct {
	CoverTask
}

// Coverer cobra a Magda el fiat que QvaApply no tenía y lo acredita en local.
// Los reintentos son con backoff; la clave de Magda evita repetir el débito.
type Coverer struct {
	client   debitClient
	local    LocalFiatMover
	loader   localFiatLoader
	store    CoverStore
	logger   *slog.Logger
	notify   func(context.Context, string, string)
	onCredit func()
	now      func() time.Time

	mu    sync.Mutex
	tasks map[string]*coverState
	wake  chan struct{}

	applied  atomic.Uint64
	rejected atomic.Uint64
}

// NewCoverer construye el trabajador. notify puede ser nil; en ese caso las
// alertas quedan en el log.
func NewCoverer(
	client debitClient,
	local LocalFiatMover,
	store CoverStore,
	logger *slog.Logger,
	notify func(context.Context, string, string),
) *Coverer {
	return &Coverer{
		client: client,
		local:  local,
		store:  store,
		logger: logger,
		notify: notify,
		now:    time.Now,
		tasks:  map[string]*coverState{},
		wake:   make(chan struct{}, 1),
	}
}

// SetOnCredit invalida la caché de configuración tras acreditar localmente.
func (coverer *Coverer) SetOnCredit(callback func()) {
	if coverer != nil {
		coverer.onCredit = callback
	}
}

// SetLocalReader permite leer el saldo propio antes de cobrar y recuperar
// saldos negativos huérfanos.
func (coverer *Coverer) SetLocalReader(loader localFiatLoader) {
	if coverer != nil {
		coverer.loader = loader
	}
}

// Load recupera las coberturas pendientes de una ejecución anterior.
func (coverer *Coverer) Load(ctx context.Context) error {
	if coverer == nil || coverer.store == nil {
		return nil
	}
	tasks, err := coverer.store.Load(ctx)
	if err != nil {
		return err
	}
	coverer.mu.Lock()
	defer coverer.mu.Unlock()
	for _, task := range tasks {
		if task.OperationID == "" || task.Coin == "" || task.Amount == "" {
			continue
		}
		copied := task
		coverer.tasks[task.OperationID] = &coverState{CoverTask: copied}
	}
	if len(tasks) > 0 {
		coverer.signal()
	}
	return nil
}

// Cover encola una cobertura si hay un faltante positivo. Es idempotente por
// OperationID mientras la tarea siga pendiente.
func (coverer *Coverer) Cover(
	ctx context.Context,
	operationID, coin string,
	missing decimal.Value,
	reason string,
) {
	if coverer == nil || coverer.client == nil || coverer.local == nil {
		return
	}
	operationID = strings.TrimSpace(operationID)
	coin = strings.ToUpper(strings.TrimSpace(coin))
	if operationID == "" || coin == "" || missing.Sign() <= 0 {
		return
	}
	coverer.mu.Lock()
	if _, exists := coverer.tasks[operationID]; exists {
		coverer.mu.Unlock()
		return
	}
	// Una sola cobertura por moneda evita que dos operaciones concilien el
	// mismo saldo negativo y cobren dos veces a Magda.
	for _, pending := range coverer.tasks {
		if pending.Coin == coin {
			coverer.mu.Unlock()
			return
		}
	}
	task := &coverState{CoverTask: CoverTask{
		OperationID: operationID,
		Coin:        coin,
		Amount:      missing.Format(8),
		Reason:      strings.TrimSpace(reason),
		NextAtMS:    coverer.now().UnixMilli(),
	}}
	coverer.tasks[operationID] = task
	coverer.mu.Unlock()
	coverer.persist(ctx, task.CoverTask)
	coverer.signal()
	if coverer.logger != nil {
		coverer.logger.Info("cobertura fiat de Magda en cola",
			"operation_id", operationID, "coin", coin, "amount", missing.Format(8))
	}
}

// Run procesa la cola cada segundo y también al recibir una cobertura nueva.
func (coverer *Coverer) Run(ctx context.Context) {
	if coverer == nil {
		return
	}
	ticker := time.NewTicker(time.Second)
	recoveryTicker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	defer recoveryTicker.Stop()
	for {
		coverer.runDue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-coverer.wake:
		case <-ticker.C:
		case <-recoveryTicker.C:
			coverer.recoverNegatives(ctx)
		}
	}
}

func (coverer *Coverer) runDue(ctx context.Context) {
	now := coverer.now()
	coverer.mu.Lock()
	due := make([]*coverState, 0)
	for _, task := range coverer.tasks {
		if task.NextAtMS <= now.UnixMilli() {
			due = append(due, task)
		}
	}
	coverer.mu.Unlock()
	for _, task := range due {
		coverer.attempt(ctx, task)
	}
}

func (coverer *Coverer) attempt(ctx context.Context, task *coverState) {
	amount, err := decimal.Parse(task.Amount)
	if err != nil || amount.Sign() <= 0 {
		coverer.drop(context.Background(), task.OperationID)
		return
	}
	if coverer.loader != nil {
		config, _, loadErr := coverer.loader.Load(ctx)
		if loadErr == nil {
			own, found := marketFiat(config, task.Coin)
			if !found || own >= -1e-8 {
				// Otra cobertura ya dejó el saldo en cero.
				coverer.drop(ctx, task.OperationID)
				return
			}
			currentMissing, parseErr := decimal.Parse(strconv.FormatFloat(-own, 'f', -1, 64))
			if parseErr == nil && currentMissing.Sign() > 0 && currentMissing.Cmp(amount) < 0 {
				amount = currentMissing
				task.Amount = amount.Format(8)
				coverer.persist(ctx, task.CoverTask)
			}
		}
	}
	callCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	result, debitErr := coverer.client.Debit(
		callCtx, task.Coin, amount,
		"cover:"+task.OperationID,
		task.Reason,
	)
	cancel()
	if debitErr != nil {
		if errors.Is(debitErr, ErrInsufficientFiat) {
			coverer.rejected.Add(1)
		}
		coverer.retry(ctx, task, debitErr, errors.Is(debitErr, ErrInsufficientFiat))
		return
	}
	if result.Insufficient {
		coverer.rejected.Add(1)
		coverer.retry(ctx, task, ErrInsufficientFiat, true)
		return
	}
	// Si Magda responde applied=false por la misma clave, el débito ya se
	// había cobrado; el crédito local sigue siendo necesario e idempotente.
	amountFloat, err := strconv.ParseFloat(task.Amount, 64)
	if err != nil {
		coverer.drop(context.Background(), task.OperationID)
		return
	}
	credit, err := coverer.local.ApplyFiatMovementResult(ctx, runtimeconfig.FiatMovement{
		Key:       "partner-cover:" + task.OperationID,
		Coin:      task.Coin,
		Direction: "credit",
		Amount:    amountFloat,
		Source:    "Cobertura fiat de Magda: " + task.Reason,
		At:        coverer.now().UnixMilli(),
	})
	if err != nil {
		coverer.retry(ctx, task, fmt.Errorf("crédito local: %w", err), false)
		return
	}
	coverer.applied.Add(1)
	if coverer.onCredit != nil {
		coverer.onCredit()
	}
	coverer.drop(ctx, task.OperationID)
	if coverer.logger != nil {
		coverer.logger.Info("cobertura fiat de Magda aplicada",
			"operation_id", task.OperationID, "coin", task.Coin,
			"amount", task.Amount, "local_applied", credit.Applied)
	}
}

const (
	coverRetryMax             = 5 * time.Minute
	coverInsufficientRetryMax = 30 * time.Minute
	coverRealertAfter         = 6 * time.Hour
)

func (coverer *Coverer) retry(ctx context.Context, task *coverState, cause error, insufficient bool) {
	now := coverer.now()
	task.Attempts++
	maxDelay := coverRetryMax
	if insufficient {
		maxDelay = coverInsufficientRetryMax
	}
	delay := time.Second * 2 * time.Duration(1<<min(task.Attempts-1, 10))
	if delay > maxDelay {
		delay = maxDelay
	}
	task.NextAtMS = now.Add(delay).UnixMilli()
	shouldAlert := !task.Alerted || task.LastAlertAtMS == 0 ||
		now.Sub(time.UnixMilli(task.LastAlertAtMS)) >= coverRealertAfter
	reminder := task.Alerted
	task.Alerted = true
	if shouldAlert {
		task.LastAlertAtMS = now.UnixMilli()
	}
	coverer.persist(ctx, task.CoverTask)
	if shouldAlert {
		kind := "falló"
		if insufficient {
			kind = "rechazó por saldo insuficiente"
		}
		prefix := "⚠️"
		if reminder {
			prefix = "⚠️ Sigue pendiente:"
		}
		text := fmt.Sprintf("%s Magda %s la cobertura de %s %s para la operación %s. Se reintentará automáticamente.",
			prefix, kind, task.Amount, task.Coin, task.OperationID)
		key := "magda-cover:" + task.OperationID
		if reminder {
			key = fmt.Sprintf("magda-cover:%s:%d", task.OperationID, now.UnixMilli())
		}
		if coverer.notify != nil {
			coverer.notify(ctx, text, key)
		}
	}
	if coverer.logger != nil {
		coverer.logger.Warn("cobertura fiat de Magda pendiente",
			"operation_id", task.OperationID, "coin", task.Coin,
			"amount", task.Amount, "attempt", task.Attempts,
			"retry_in_ms", delay.Milliseconds(), "error", cause)
	}
}

func (coverer *Coverer) drop(ctx context.Context, operationID string) {
	coverer.mu.Lock()
	delete(coverer.tasks, operationID)
	coverer.mu.Unlock()
	if coverer.store != nil {
		if err := coverer.store.Delete(ctx, operationID); err != nil && coverer.logger != nil {
			coverer.logger.Warn("no se pudo borrar la cobertura fiat pendiente",
				"operation_id", operationID, "error", err)
		}
	}
}

func (coverer *Coverer) persist(ctx context.Context, task CoverTask) {
	if coverer.store == nil {
		return
	}
	if err := coverer.store.Save(ctx, task); err != nil && coverer.logger != nil {
		coverer.logger.Warn("no se pudo persistir la cobertura fiat pendiente",
			"operation_id", task.OperationID, "error", err)
	}
}

func (coverer *Coverer) signal() {
	select {
	case coverer.wake <- struct{}{}:
	default:
	}
}

// recoverNegatives cubre saldos negativos heredados o que quedaron sin tarea
// por un reinicio. Se ejecuta fuera del camino de decisión.
func (coverer *Coverer) recoverNegatives(ctx context.Context) {
	if coverer == nil || coverer.loader == nil || coverer.client == nil {
		return
	}
	config, _, err := coverer.loader.Load(ctx)
	if err != nil {
		if coverer.logger != nil {
			coverer.logger.Warn("no se pudo leer el fiat para recuperar negativos", "error", err)
		}
		return
	}
	for _, market := range config.Markets {
		if market.FiatBalance >= -1e-8 {
			continue
		}
		missing, err := decimal.Parse(strconv.FormatFloat(-market.FiatBalance, 'f', -1, 64))
		if err != nil || missing.Sign() <= 0 {
			continue
		}
		operationID := "recovery:" + market.Code + ":" + missing.Format(8)
		coverer.Cover(ctx, operationID, market.Code, missing,
			"Cobertura de saldo fiat negativo heredado")
	}
}

func marketFiat(config runtimeconfig.Config, coin string) (float64, bool) {
	for _, market := range config.Markets {
		if market.Code == coin {
			return market.FiatBalance, true
		}
	}
	return 0, false
}

// CoverStats es la foto para /metrics.
type CoverStats struct {
	Applied  uint64
	Rejected uint64
	Pending  int
}

// Stats devuelve los contadores de cobertura.
func (coverer *Coverer) Stats() CoverStats {
	if coverer == nil {
		return CoverStats{}
	}
	coverer.mu.Lock()
	pending := len(coverer.tasks)
	coverer.mu.Unlock()
	return CoverStats{
		Applied: coverer.applied.Load(), Rejected: coverer.rejected.Load(),
		Pending: pending,
	}
}
