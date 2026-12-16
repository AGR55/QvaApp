package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AGR55/QvaApp/services/shared/decimal"
	"github.com/AGR55/QvaApp/services/trading-core/internal/core"
)

// ErrCoreOperationConflict indica que la operación cambió entre la lectura y
// la escritura: otra transición ganó la carrera por la misma versión.
var ErrCoreOperationConflict = errors.New("conflicto concurrente: la operación core cambió de versión")

// ErrCoreOperationExists indica que el INSERT no insertó porque la operación
// ya estaba persistida. Es distinto de un fallo de base de datos.
var ErrCoreOperationExists = errors.New("la operación core ya existe")

// CoreOperationRepository persiste operaciones shadow con transiciones
// optimistas. No mueve dinero: solo guarda el estado y los importes exactos.
type CoreOperationRepository struct {
	pool *pgxpool.Pool
}

// NewCoreOperationRepository crea el repositorio.
func NewCoreOperationRepository(pool *pgxpool.Pool) *CoreOperationRepository {
	return &CoreOperationRepository{pool: pool}
}

// Create inserta una operación nueva en created o reserved. El consumidor
// crea directamente en reserved para ahorrar una transición y reducir latencia.
func (repository *CoreOperationRepository) Create(ctx context.Context, operation core.Operation) error {
	if operation.State != core.StateCreated && operation.State != core.StateReserved {
		return fmt.Errorf(
			"operación core %q: solo se puede crear en %q o %q, recibido %q",
			operation.ID, core.StateCreated, core.StateReserved, operation.State,
		)
	}
	tag, err := repository.pool.Exec(ctx, `
		INSERT INTO shadow.core_operations
			(operation_id, state, qusd_amount, fiat_amount, order_uuid, updated_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $6)
		ON CONFLICT (operation_id) DO NOTHING`,
		operation.ID, string(operation.State),
		operation.QusdAmount.Format(8), operation.FiatAmount.Format(8),
		operation.OrderUUID, operation.UpdatedAt,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: %q", ErrCoreOperationExists, operation.ID)
	}
	return nil
}

// CreateReserved inserta una operación reservada junto con su oferta y su lado.
// La guarda de doble aplicación y el cálculo de exposición leen estos campos
// directamente, así que no dependen de que la decisión ya esté escrita.
func (repository *CoreOperationRepository) CreateReserved(
	ctx context.Context,
	operation core.Operation,
	offerUUID, side string,
) error {
	if operation.State != core.StateReserved {
		return fmt.Errorf("operación core %q: CreateReserved requiere estado reserved, recibido %q", operation.ID, operation.State)
	}
	if offerUUID == "" || (side != "buy" && side != "sell") {
		return fmt.Errorf("operación core %q: oferta o lado inválidos", operation.ID)
	}
	tag, err := repository.pool.Exec(ctx, `
		INSERT INTO shadow.core_operations
			(operation_id, state, qusd_amount, fiat_amount, order_uuid, updated_at, created_at, offer_uuid, side)
		VALUES ($1, $2, $3, $4, $5, $6, $6, $7, $8)
		ON CONFLICT (operation_id) DO NOTHING`,
		operation.ID, string(operation.State),
		operation.QusdAmount.Format(8), operation.FiatAmount.Format(8),
		operation.OrderUUID, operation.UpdatedAt, offerUUID, side,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: %q", ErrCoreOperationExists, operation.ID)
	}
	return nil
}

// Get devuelve la operación persistida. Falla si no existe.
func (repository *CoreOperationRepository) Get(ctx context.Context, id string) (core.Operation, error) {
	operation, _, err := repository.load(ctx, id)
	if err != nil {
		return core.Operation{}, err
	}
	return operation, nil
}

// Transition valida next con la máquina de estados del core y persiste el
// cambio con compare-and-swap sobre version. Si la fila cambió desde la
// lectura, devuelve ErrCoreOperationConflict y no aplica nada.
func (repository *CoreOperationRepository) Transition(
	ctx context.Context,
	id string,
	next core.OperationState,
	now int64,
) (core.Operation, error) {
	current, version, err := repository.load(ctx, id)
	if err != nil {
		return core.Operation{}, err
	}
	updated, err := current.Transition(next, now)
	if err != nil {
		return core.Operation{}, err
	}
	tag, err := repository.pool.Exec(ctx, `
		UPDATE shadow.core_operations
		SET state = $3, updated_at = $4, version = version + 1
		WHERE operation_id = $1 AND version = $2`,
		id, version, string(updated.State), updated.UpdatedAt,
	)
	if err != nil {
		return core.Operation{}, err
	}
	if tag.RowsAffected() == 0 {
		return core.Operation{}, fmt.Errorf("operación core %q: %w", id, ErrCoreOperationConflict)
	}
	return updated, nil
}

// ActiveForOffer indica si ya existe una operación en curso para la oferta.
// Evita aplicar dos veces la misma oferta si el hunter la vuelve a publicar.
func (repository *CoreOperationRepository) ActiveForOffer(
	ctx context.Context,
	offerUUID string,
) (bool, error) {
	var active bool
	err := repository.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM shadow.core_operations o
			LEFT JOIN shadow.local_operations l ON l.uuid = o.offer_uuid
			WHERE o.offer_uuid = $1
			  AND (
			    o.state IN ('reserved', 'submitted', 'uncertain')
			    OR (
			      o.state = 'confirmed'
			      AND l.state IN ('applied', 'acknowledged', 'paid', 'uncertain')
			    )
			  )
		)`, offerUUID,
	).Scan(&active)
	return active, err
}

// OfferGuard resuelve en una sola consulta si el evento ya tiene operación y
// si la oferta tiene otra operación activa. Evita dos viajes a la base en el
// camino caliente del apply.
type OfferGuard struct {
	EventExists bool
	OfferActive bool
}

func (repository *CoreOperationRepository) OfferGuard(
	ctx context.Context,
	eventID, offerUUID string,
) (OfferGuard, error) {
	var guard OfferGuard
	err := repository.pool.QueryRow(ctx, `
		SELECT
			EXISTS (SELECT 1 FROM shadow.core_operations WHERE operation_id = $1),
			EXISTS (
				SELECT 1
				FROM shadow.core_operations o
				LEFT JOIN shadow.local_operations l ON l.uuid = o.offer_uuid
				WHERE o.offer_uuid = $2
				  AND (
				    o.state IN ('reserved', 'submitted', 'uncertain')
				    OR (o.state = 'confirmed' AND l.state IN ('applied', 'acknowledged', 'paid', 'uncertain'))
				  )
			)`, eventID, offerUUID).Scan(&guard.EventExists, &guard.OfferActive)
	return guard, err
}

// GuardAndUsage resuelve en una sola consulta la guarda de la oferta y el uso
// de riesgo. Evita dos viajes a la base cuando la caché de uso expira.
func (repository *CoreOperationRepository) GuardAndUsage(
	ctx context.Context,
	eventID, offerUUID string,
	dailySinceMS, recentConfirmedSinceMS int64,
) (OfferGuard, core.Usage, error) {
	var guard OfferGuard
	var exposureText, dailyText, sellText string
	var committedFiatJSON, committedOpsJSON []byte
	var active int64
	// El uso solo lee estados activos (pequeño). La guarda de la oferta usa el
	// índice (offer_uuid, state), así no recorre el histórico de confirmadas. El
	// volumen diario va en la misma consulta: separarlo añadía un viaje en cada
	// oferta, porque suelen llegar con más de un segundo de diferencia.
	err := repository.pool.QueryRow(ctx, `
		WITH active AS (
			SELECT qusd_amount, side
			FROM shadow.core_operations
			WHERE state IN ('reserved', 'submitted', 'uncertain')
		),
		daily AS (
			SELECT COALESCE(SUM(qusd_amount::numeric), 0) AS total
			FROM shadow.core_operations
			WHERE state IN ('confirmed', 'reconciled') AND updated_at >= $3
		),
		committed AS (
			SELECT coin, SUM(fiat) AS fiat, COUNT(*) AS operations
			FROM (
				-- Reservas todavía no aplicadas.
				SELECT COALESCE(e.coin, '') AS coin,
				       o.fiat_amount::numeric AS fiat
				FROM shadow.core_operations o
				LEFT JOIN shadow.hunter_events e ON e.event_id = o.operation_id
				WHERE o.side = 'buy'
				  AND (
				    o.state IN ('reserved', 'submitted', 'uncertain')
				    OR (o.state = 'confirmed' AND o.updated_at >= $4 AND NOT EXISTS (
				      SELECT 1 FROM shadow.local_operations l WHERE l.uuid = o.offer_uuid
				    ))
				  )
				  AND NOT EXISTS (
				    SELECT 1 FROM shadow.fiat_ledger f
				    WHERE f.operation_uuid = COALESCE(NULLIF(o.order_uuid, ''), o.offer_uuid)
				       OR f.operation_uuid = o.offer_uuid
				  )
				UNION ALL
				-- Confirmadas aplicadas cuyo débito aún no llegó al libro.
				SELECT COALESCE(e.coin, l.coin, '') AS coin,
				       o.fiat_amount::numeric AS fiat
				FROM shadow.local_operations l
				JOIN shadow.core_operations o ON o.offer_uuid = l.uuid
				LEFT JOIN shadow.hunter_events e ON e.event_id = o.operation_id
				WHERE o.side = 'buy'
				  AND o.state = 'confirmed'
				  AND l.state IN ('applied', 'acknowledged', 'paid', 'uncertain')
				  AND NOT EXISTS (
				    SELECT 1 FROM shadow.fiat_ledger f
				    WHERE f.operation_uuid = COALESCE(NULLIF(o.order_uuid, ''), o.offer_uuid)
				       OR f.operation_uuid = o.offer_uuid
				  )
				UNION ALL
				-- Operaciones locales heredadas sin core_operation.
				SELECT l.coin, l.receive::numeric
				FROM shadow.local_operations l
				LEFT JOIN shadow.core_operations o ON o.offer_uuid = l.uuid
				WHERE o.operation_id IS NULL
				  AND l.offer_type = 'sell'
				  AND l.state IN ('applied', 'acknowledged', 'paid')
				  AND NOT EXISTS (
				    SELECT 1 FROM shadow.fiat_ledger f
				    WHERE f.operation_uuid = COALESCE(NULLIF(l.order_uuid, ''), l.uuid)
				       OR f.operation_uuid = l.uuid
				  )
			) rows
			WHERE coin <> ''
			GROUP BY coin
		)
		SELECT
			EXISTS (SELECT 1 FROM shadow.core_operations WHERE operation_id = $1),
			EXISTS (
				SELECT 1
				FROM shadow.core_operations o
				LEFT JOIN shadow.local_operations l ON l.uuid = o.offer_uuid
				WHERE o.offer_uuid = $2
				  AND (
				    o.state IN ('reserved', 'submitted', 'uncertain')
				    OR (o.state = 'confirmed' AND l.state IN ('applied', 'acknowledged', 'paid', 'uncertain'))
				  )
			),
			(SELECT COALESCE(SUM(qusd_amount::numeric), 0)::text FROM active),
			(SELECT total FROM daily)::text,
			(SELECT COUNT(*) FROM active),
			(SELECT COALESCE(SUM(qusd_amount::numeric) FILTER (WHERE side = 'sell'), 0)::text FROM active),
			(SELECT COALESCE(jsonb_object_agg(coin, fiat::text), '{}'::jsonb) FROM committed),
			(SELECT COALESCE(jsonb_object_agg(coin, operations), '{}'::jsonb) FROM committed)`,
		eventID, offerUUID, dailySinceMS, recentConfirmedSinceMS,
	).Scan(&guard.EventExists, &guard.OfferActive, &exposureText, &dailyText, &active, &sellText,
		&committedFiatJSON, &committedOpsJSON)
	if err != nil {
		return OfferGuard{}, core.Usage{}, err
	}
	exposure, err := decimal.Parse(exposureText)
	if err != nil {
		return OfferGuard{}, core.Usage{}, fmt.Errorf("exposición core inválida: %w", err)
	}
	daily, err := decimal.Parse(dailyText)
	if err != nil {
		return OfferGuard{}, core.Usage{}, fmt.Errorf("volumen diario core inválido: %w", err)
	}
	sell, err := decimal.Parse(sellText)
	if err != nil {
		return OfferGuard{}, core.Usage{}, fmt.Errorf("exposición de venta inválida: %w", err)
	}
	committedFiat, err := parseCommittedFiat(committedFiatJSON)
	if err != nil {
		return OfferGuard{}, core.Usage{}, err
	}
	committedOps := map[string]int{}
	if err := json.Unmarshal(committedOpsJSON, &committedOps); err != nil {
		return OfferGuard{}, core.Usage{}, fmt.Errorf("operaciones fiat comprometidas inválidas: %w", err)
	}
	return guard, core.Usage{
		ConcurrentQusdExposure: exposure,
		DailyAppliedQusd:       daily,
		ActiveOperations:       decimal.FromInt(active),
		SellQusdExposure:       sell,
		CommittedFiat:          committedFiat,
		CommittedOperations:    committedOps,
	}, nil
}

func parseCommittedFiat(raw []byte) (map[string]decimal.Value, error) {
	values := map[string]string{}
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, fmt.Errorf("fiat comprometido inválido: %w", err)
	}
	result := make(map[string]decimal.Value, len(values))
	for coin, text := range values {
		value, err := decimal.Parse(text)
		if err != nil {
			return nil, fmt.Errorf("fiat comprometido inválido para %s: %w", coin, err)
		}
		result[coin] = value
	}
	return result, nil
}

// DecisionExists indica si la auditoría de decisión ya está escrita.
func (repository *CoreOperationRepository) DecisionExists(ctx context.Context, eventID string) (bool, error) {
	var exists bool
	err := repository.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM shadow.core_decisions WHERE event_id = $1)`, eventID).Scan(&exists)
	return exists, err
}

// SubmitReserved pasa una operación reservada a submitted en una sola
// sentencia condicional. Evita el Get + Transition (tres viajes) en el camino
// previo al envío. Devuelve false si ya no estaba reservada.
func (repository *CoreOperationRepository) SubmitReserved(
	ctx context.Context,
	id string,
	now int64,
) (bool, error) {
	tag, err := repository.pool.Exec(ctx, `
		UPDATE shadow.core_operations
		SET state = 'submitted', updated_at = $2, version = version + 1
		WHERE operation_id = $1 AND state = 'reserved'`,
		id, now)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// SetOrder persiste la orden flexible que devolvió QvaPay. Se escribe antes de
// confirmar la operación para no perder la referencia de cancelación.
func (repository *CoreOperationRepository) SetOrder(
	ctx context.Context,
	id, orderUUID string,
) error {
	tag, err := repository.pool.Exec(ctx, `
		UPDATE shadow.core_operations SET order_uuid = $2 WHERE operation_id = $1`,
		id, orderUUID,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("operación core %q no existe", id)
	}
	return nil
}

// CountByState cuenta las operaciones agrupadas por estado.
func (repository *CoreOperationRepository) CountByState(
	ctx context.Context,
) (map[core.OperationState]int64, error) {
	rows, err := repository.pool.Query(ctx, `
		SELECT state, count(*)
		FROM shadow.core_operations
		GROUP BY state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := make(map[core.OperationState]int64)
	for rows.Next() {
		var state string
		var count int64
		if err := rows.Scan(&state, &count); err != nil {
			return nil, err
		}
		counts[core.OperationState(state)] = count
	}
	return counts, rows.Err()
}

// Usage devuelve la exposición y el volumen ya usados, calculados desde las
// operaciones persistentes. dailySinceMS marca el inicio del día en UTC.
func (repository *CoreOperationRepository) Usage(
	ctx context.Context,
	dailySinceMS int64,
) (core.Usage, error) {
	// Solo se leen operaciones activas y las confirmadas del día: ambas usan el
	// índice (state, updated_at). Antes el agregado recorría todo el histórico
	// y cada invalidación de caché pagaba ese coste en el camino caliente.
	var exposureText, dailyText, sellExposureText string
	var active int64
	err := repository.pool.QueryRow(ctx, `
		WITH active AS (
			SELECT o.qusd_amount, o.side
			FROM shadow.core_operations o
			WHERE o.state IN ('reserved', 'submitted', 'uncertain')
		),
		daily AS (
			SELECT COALESCE(SUM(qusd_amount::numeric), 0) AS total
			FROM shadow.core_operations
			WHERE state IN ('confirmed', 'reconciled') AND updated_at >= $1
		)
		SELECT
			COALESCE((SELECT SUM(qusd_amount::numeric) FROM active), 0)::text,
			(SELECT total FROM daily)::text,
			(SELECT COUNT(*) FROM active),
			COALESCE((SELECT SUM(qusd_amount::numeric) FROM active WHERE side = 'sell'), 0)::text`,
		dailySinceMS,
	).Scan(&exposureText, &dailyText, &active, &sellExposureText)
	if err != nil {
		return core.Usage{}, err
	}
	exposure, err := decimal.Parse(exposureText)
	if err != nil {
		return core.Usage{}, fmt.Errorf("exposición core inválida: %w", err)
	}
	daily, err := decimal.Parse(dailyText)
	if err != nil {
		return core.Usage{}, fmt.Errorf("volumen diario core inválido: %w", err)
	}
	sellExposure, err := decimal.Parse(sellExposureText)
	if err != nil {
		return core.Usage{}, fmt.Errorf("exposición de venta invalidada: %w", err)
	}
	return core.Usage{
		ConcurrentQusdExposure: exposure,
		DailyAppliedQusd:       daily,
		ActiveOperations:       decimal.FromInt(active),
		SellQusdExposure:       sellExposure,
	}, nil
}

// load lee una operación y su versión actual. Los importes se persisten como
// texto y se reconstruyen con decimal.Parse, sin pasar por float64.
func (repository *CoreOperationRepository) load(
	ctx context.Context,
	id string,
) (core.Operation, int, error) {
	var state, qusdText, fiatText, orderUUID string
	var updatedAt int64
	var version int
	err := repository.pool.QueryRow(ctx, `
		SELECT state, qusd_amount, fiat_amount, COALESCE(order_uuid, ''), updated_at, version
		FROM shadow.core_operations
		WHERE operation_id = $1`,
		id,
	).Scan(&state, &qusdText, &fiatText, &orderUUID, &updatedAt, &version)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return core.Operation{}, 0, fmt.Errorf("operación core %q no existe: %w", id, err)
		}
		return core.Operation{}, 0, err
	}
	qusd, err := decimal.Parse(qusdText)
	if err != nil {
		return core.Operation{}, 0, fmt.Errorf("operación core %q: importe QUSD inválido: %w", id, err)
	}
	fiat, err := decimal.Parse(fiatText)
	if err != nil {
		return core.Operation{}, 0, fmt.Errorf("operación core %q: importe fiat inválido: %w", id, err)
	}
	return core.Operation{
		ID:         id,
		State:      core.OperationState(state),
		OrderUUID:  orderUUID,
		QusdAmount: qusd,
		FiatAmount: fiat,
		UpdatedAt:  updatedAt,
	}, version, nil
}
