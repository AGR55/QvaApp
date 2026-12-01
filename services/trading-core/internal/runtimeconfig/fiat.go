package runtimeconfig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

var (
	// ErrFiatInsufficient impide que un ajuste manual deje el saldo negativo.
	ErrFiatInsufficient = errors.New("runtimeconfig: saldo fiat insuficiente")
	// ErrFiatMarketNotFound identifica un mercado inexistente en el runtime.
	ErrFiatMarketNotFound = errors.New("runtimeconfig: mercado fiat no configurado")
)

// FiatMovement es un débito o crédito fiat idempotente. Key suele ser el UUID
// de la orden (o de la oferta si no hay orden) y evita duplicar el movimiento
// en reintentos y conciliaciones.
type FiatMovement struct {
	Key       string
	Coin      string
	Direction string
	Amount    float64
	Source    string
	At        int64
}

// FiatMovementResult describe el efecto de un movimiento manual. Applied es
// false si la clave idempotente ya estaba registrada.
type FiatMovementResult struct {
	Applied  bool
	Before   float64
	After    float64
	Currency string
}

// ApplyFiatMovement registra el movimiento y ajusta fiatBalance del mercado en
// una sola transacción. Devuelve false si la clave ya estaba registrada.
func (repository *Repository) ApplyFiatMovement(
	ctx context.Context,
	movement FiatMovement,
) (bool, error) {
	result, err := repository.applyFiatMovement(ctx, movement, false)
	return result.Applied, err
}

// ApplyFiatMovementResult es como ApplyFiatMovement pero devuelve el saldo
// resultante, necesario para detectar y cubrir un faltante de la pareja.
func (repository *Repository) ApplyFiatMovementResult(
	ctx context.Context,
	movement FiatMovement,
) (FiatMovementResult, error) {
	return repository.applyFiatMovement(ctx, movement, false)
}

// ApplyManualFiatMovement aplica un ajuste de operador. A diferencia de los
// movimientos de una orden, rechaza el débito si dejaría el saldo negativo.
func (repository *Repository) ApplyManualFiatMovement(
	ctx context.Context,
	movement FiatMovement,
) (FiatMovementResult, error) {
	return repository.applyFiatMovement(ctx, movement, true)
}

func (repository *Repository) applyFiatMovement(
	ctx context.Context,
	movement FiatMovement,
	rejectNegative bool,
) (FiatMovementResult, error) {
	if repository == nil || repository.Pool == nil {
		return FiatMovementResult{}, errors.New("runtimeconfig: repositorio sin pool")
	}
	if err := validateFiatMovement(movement); err != nil {
		return FiatMovementResult{}, err
	}

	tx, err := repository.Pool.Begin(ctx)
	if err != nil {
		return FiatMovementResult{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // el rollback tras commit es inocuo

	tag, err := tx.Exec(ctx, `
		INSERT INTO shadow.fiat_ledger
			(operation_uuid, coin, direction, amount, source, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (operation_uuid) DO NOTHING`,
		movement.Key, movement.Coin, movement.Direction, movement.Amount,
		truncate(movement.Source, MaxReasonLength), movement.At,
	)
	if err != nil {
		return FiatMovementResult{}, err
	}
	if tag.RowsAffected() == 0 {
		return FiatMovementResult{}, nil
	}

	var (
		payload []byte
		version int64
	)
	err = tx.QueryRow(ctx, `
		SELECT config_json, version FROM shadow.runtime_config WHERE id = 1 FOR UPDATE`,
	).Scan(&payload, &version)
	if err != nil {
		return FiatMovementResult{}, err
	}
	var config Config
	if err := json.Unmarshal(payload, &config); err != nil {
		return FiatMovementResult{}, fmt.Errorf("runtimeconfig: configuración ilegible: %w", err)
	}
	before, after, currency, err := adjustFiatBalance(
		&config, movement.Coin, movement.Direction, movement.Amount,
	)
	result := FiatMovementResult{Before: before, After: after, Currency: currency}
	if err != nil {
		return FiatMovementResult{}, err
	}
	if rejectNegative && after < 0 {
		if after > -1e-9 {
			// El redondeo de coma flotante puede dejar un residuo negativo al
			// vaciar exactamente el saldo. Se normaliza a cero.
			after = 0
			result.After = 0
			for index := range config.Markets {
				if config.Markets[index].Code == movement.Coin {
					config.Markets[index].FiatBalance = 0
				}
			}
		} else {
			return result, ErrFiatInsufficient
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE shadow.fiat_ledger
		SET balance_before = $2, balance_after = $3
		WHERE operation_uuid = $1`,
		movement.Key,
		strconv.FormatFloat(before, 'f', 8, 64),
		strconv.FormatFloat(after, 'f', 8, 64),
	); err != nil {
		return FiatMovementResult{}, err
	}
	encoded, err := json.Marshal(config)
	if err != nil {
		return FiatMovementResult{}, err
	}
	version++
	if _, err := tx.Exec(ctx, `
		UPDATE shadow.runtime_config
		SET config_json = $1::jsonb, version = $2, reason = $3,
		    updated_by = 'fiat-ledger', updated_at = $4
		WHERE id = 1`,
		string(encoded), version, movement.Source, movement.At,
	); err != nil {
		return FiatMovementResult{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO shadow.runtime_config_revisions
			(version, config_json, reason, updated_by, created_at)
		VALUES ($1, $2::jsonb, $3, 'fiat-ledger', $4)`,
		version, string(encoded), movement.Source, movement.At,
	); err != nil {
		return FiatMovementResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return FiatMovementResult{}, err
	}
	result.Applied = true
	return result, nil
}

// AdjustFiatBalance aplica el movimiento al mercado correspondiente.
func AdjustFiatBalance(config *Config, coin, direction string, amount float64) error {
	_, _, _, err := adjustFiatBalance(config, coin, direction, amount)
	return err
}

func adjustFiatBalance(
	config *Config,
	coin, direction string,
	amount float64,
) (before, after float64, currency string, err error) {
	if config == nil {
		return 0, 0, "", errors.New("configuración vacía")
	}
	if math.IsNaN(amount) || math.IsInf(amount, 0) || amount <= 0 {
		return 0, 0, "", fmt.Errorf("importe fiat inválido: %v", amount)
	}
	for index := range config.Markets {
		market := &config.Markets[index]
		if market.Code != coin {
			continue
		}
		before = roundFiat(market.FiatBalance)
		switch direction {
		case "debit":
			after = roundFiat(before - amount)
		case "credit":
			after = roundFiat(before + amount)
		default:
			return 0, 0, "", fmt.Errorf("dirección fiat inválida: %q", direction)
		}
		market.FiatBalance = after
		return before, after, market.Currency, nil
	}
	return 0, 0, "", fmt.Errorf("%w: %s", ErrFiatMarketNotFound, coin)
}

// RecordOperationFiat registra el movimiento que corresponde al estado remoto
// de una operación. Es idempotente por clave (orden u oferta).
func (repository *Repository) RecordOperationFiat(
	ctx context.Context,
	coin, key, offerType string,
	receive float64,
	status, source string,
	now int64,
) (bool, error) {
	result, err := repository.RecordOperationFiatResult(
		ctx, coin, key, offerType, receive, status, source, now,
	)
	return result.Applied, err
}

// RecordOperationFiatResult es la variante que necesita la cobertura: además
// de si aplicó el movimiento, devuelve el saldo resultante del mercado.
func (repository *Repository) RecordOperationFiatResult(
	ctx context.Context,
	coin, key, offerType string,
	receive float64,
	status, source string,
	now int64,
) (FiatMovementResult, error) {
	fee, err := repository.marketFee(ctx, coin)
	if err != nil {
		return FiatMovementResult{}, err
	}
	direction, amount, ok := operationFiatMovement(offerType, status, receive, fee)
	if !ok {
		return FiatMovementResult{}, nil
	}
	return repository.applyFiatMovement(ctx, FiatMovement{
		Key: key, Coin: coin, Direction: direction, Amount: amount,
		Source: source, At: now,
	}, false)
}

// ReverseOperationFiat revierte un débito previo (cancelación tras pago).
func (repository *Repository) ReverseOperationFiat(
	ctx context.Context,
	coin, key, offerType string,
	receive float64,
	source string,
	now int64,
) (bool, error) {
	fee, err := repository.marketFee(ctx, coin)
	if err != nil {
		return false, err
	}
	amount := receive
	if offerType == "sell" {
		amount += fee
	}
	if amount <= 0 {
		return false, nil
	}
	return repository.ApplyFiatMovement(ctx, FiatMovement{
		Key: "reversal:" + key, Coin: coin, Direction: "credit", Amount: amount,
		Source: source, At: now,
	})
}

// operationFiatMovement traduce el estado remoto a un movimiento fiat.
func operationFiatMovement(offerType, status string, receive, fee float64) (string, float64, bool) {
	if receive <= 0 {
		return "", 0, false
	}
	switch {
	case offerType == "sell" && (status == "paid" || status == "completed"):
		return "debit", receive + fee, true
	case offerType == "buy" && status == "completed":
		return "credit", receive, true
	default:
		return "", 0, false
	}
}

func (repository *Repository) marketFee(ctx context.Context, coin string) (float64, error) {
	config, _, err := repository.Load(ctx)
	if err != nil {
		return 0, err
	}
	for _, market := range config.Markets {
		if market.Code == coin {
			return market.OutgoingTransferFee, nil
		}
	}
	return 0, fmt.Errorf("mercado %q no configurado para movimiento fiat", coin)
}

func validateFiatMovement(movement FiatMovement) error {
	if strings.TrimSpace(movement.Key) == "" {
		return errors.New("movimiento fiat sin clave idempotente")
	}
	if strings.TrimSpace(movement.Coin) == "" {
		return errors.New("movimiento fiat sin mercado")
	}
	if movement.Direction != "debit" && movement.Direction != "credit" {
		return fmt.Errorf("dirección fiat inválida: %q", movement.Direction)
	}
	if movement.Amount <= 0 || math.IsNaN(movement.Amount) || math.IsInf(movement.Amount, 0) {
		return fmt.Errorf("importe fiat inválido: %v", movement.Amount)
	}
	if movement.At <= 0 {
		return errors.New("movimiento fiat sin fecha")
	}
	return nil
}
