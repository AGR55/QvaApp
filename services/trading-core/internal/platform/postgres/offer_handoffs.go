package postgres

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AGR55/QvaApp/services/shared/decimal"
	"github.com/AGR55/QvaApp/services/trading-core/internal/handoff"
	"github.com/AGR55/QvaApp/services/trading-core/internal/magda"
)

const OfferHandoffExclusionSource = "magda_handoff"

var (
	ErrOfferHandoffNotFound          = errors.New("postgres: traspaso de oferta no encontrado")
	ErrOfferHandoffCandidateNotFound = errors.New("postgres: candidata bloqueada no encontrada")
)

// OfferHandoff es la fila persistida de un traspaso a Magda.
type OfferHandoff struct {
	OfferUUID       string
	EventID         string
	Coin            string
	Side            string
	Amount          string
	Receive         string
	Rate            string
	Reason          string
	RequestedAmount string
	Status          string
	OrderUUID       string
	Error           string
	CreatedAt       int64
	UpdatedAt       int64
}

// OfferHandoffCandidate es la última decisión bloqueada de una oferta junto a
// su estado de traspaso, si existe.
type OfferHandoffCandidate struct {
	EventID          string
	OfferUUID        string
	Coin             string
	Side             string
	Amount           string
	Receive          string
	Rate             string
	Reason           string
	CreatedAt        int64
	HandoffStatus    string
	HandoffReason    string
	HandoffError     string
	HandoffUpdatedAt int64
}

// OfferHandoffRepository persiste traspasos y consulta candidatas bloqueadas.
type OfferHandoffRepository struct {
	pool *pgxpool.Pool
}

func NewOfferHandoffRepository(pool *pgxpool.Pool) *OfferHandoffRepository {
	return &OfferHandoffRepository{pool: pool}
}

func (repository *OfferHandoffRepository) Get(ctx context.Context, offerUUID string) (OfferHandoff, error) {
	if repository == nil || repository.pool == nil {
		return OfferHandoff{}, errors.New("postgres: repositorio de traspasos sin pool")
	}
	offerUUID = strings.TrimSpace(offerUUID)
	var item OfferHandoff
	err := repository.pool.QueryRow(ctx, `
		SELECT offer_uuid, event_id, coin, side, amount, receive, rate, reason,
		       requested_amount, status, order_uuid, error, created_at, updated_at
		FROM shadow.offer_handoffs
		WHERE offer_uuid = $1`, offerUUID).Scan(
		&item.OfferUUID, &item.EventID, &item.Coin, &item.Side,
		&item.Amount, &item.Receive, &item.Rate, &item.Reason,
		&item.RequestedAmount, &item.Status, &item.OrderUUID, &item.Error,
		&item.CreatedAt, &item.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return OfferHandoff{}, ErrOfferHandoffNotFound
	}
	if err != nil {
		return OfferHandoff{}, err
	}
	return item, nil
}

func (repository *OfferHandoffRepository) Save(ctx context.Context, item OfferHandoff) error {
	if repository == nil || repository.pool == nil {
		return errors.New("postgres: repositorio de traspasos sin pool")
	}
	_, err := repository.pool.Exec(ctx, `
		INSERT INTO shadow.offer_handoffs
			(offer_uuid, event_id, coin, side, amount, receive, rate, reason,
			 requested_amount, status, order_uuid, error, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		ON CONFLICT (offer_uuid) DO UPDATE SET
			event_id = EXCLUDED.event_id,
			coin = EXCLUDED.coin,
			side = EXCLUDED.side,
			amount = EXCLUDED.amount,
			receive = EXCLUDED.receive,
			rate = EXCLUDED.rate,
			reason = EXCLUDED.reason,
			requested_amount = EXCLUDED.requested_amount,
			status = EXCLUDED.status,
			order_uuid = EXCLUDED.order_uuid,
			error = EXCLUDED.error,
			updated_at = EXCLUDED.updated_at`,
		item.OfferUUID, item.EventID, item.Coin, item.Side, item.Amount,
		item.Receive, item.Rate, item.Reason, item.RequestedAmount,
		item.Status, item.OrderUUID, item.Error, item.CreatedAt, item.UpdatedAt,
	)
	return err
}

func (repository *OfferHandoffRepository) UpdateStatus(
	ctx context.Context,
	offerUUID, status, orderUUID, message string,
	now int64,
) (bool, error) {
	if repository == nil || repository.pool == nil {
		return false, errors.New("postgres: repositorio de traspasos sin pool")
	}
	tag, err := repository.pool.Exec(ctx, `
		UPDATE shadow.offer_handoffs
		SET status = $2, order_uuid = CASE WHEN $3 <> '' THEN $3 ELSE order_uuid END,
		    error = $4, updated_at = $5
		WHERE offer_uuid = $1 AND status <> $2`,
		strings.TrimSpace(offerUUID), strings.TrimSpace(status),
		strings.TrimSpace(orderUUID), strings.TrimSpace(message), now,
	)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func (repository *OfferHandoffRepository) Pending(ctx context.Context, limit int) ([]OfferHandoff, error) {
	if repository == nil || repository.pool == nil {
		return nil, errors.New("postgres: repositorio de traspasos sin pool")
	}
	if limit <= 0 {
		return []OfferHandoff{}, nil
	}
	rows, err := repository.pool.Query(ctx, `
		SELECT offer_uuid, event_id, coin, side, amount, receive, rate, reason,
		       requested_amount, status, order_uuid, error, created_at, updated_at
		FROM shadow.offer_handoffs
		WHERE status = 'pending'
		ORDER BY updated_at, offer_uuid
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]OfferHandoff, 0, limit)
	for rows.Next() {
		var item OfferHandoff
		if err := rows.Scan(
			&item.OfferUUID, &item.EventID, &item.Coin, &item.Side,
			&item.Amount, &item.Receive, &item.Rate, &item.Reason,
			&item.RequestedAmount, &item.Status, &item.OrderUUID, &item.Error,
			&item.CreatedAt, &item.UpdatedAt,
		); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (repository *OfferHandoffRepository) LatestCandidate(
	ctx context.Context,
	offerUUID string,
) (OfferHandoffCandidate, error) {
	if repository == nil || repository.pool == nil {
		return OfferHandoffCandidate{}, errors.New("postgres: repositorio de traspasos sin pool")
	}
	var item OfferHandoffCandidate
	err := repository.pool.QueryRow(ctx, `
		SELECT event_id, offer_uuid, coin, side, amount, receive, rate, reason, created_at
		FROM shadow.core_decisions d
		WHERE d.offer_uuid = $1 AND NOT d.allowed
		  AND NOT EXISTS (
		    SELECT 1 FROM shadow.core_operations o
		    WHERE o.offer_uuid = d.offer_uuid
		      AND o.state IN ('reserved', 'submitted', 'confirmed', 'uncertain')
		  )
		ORDER BY d.created_at DESC, d.event_id DESC
		LIMIT 1`, strings.TrimSpace(offerUUID)).Scan(
		&item.EventID, &item.OfferUUID, &item.Coin, &item.Side,
		&item.Amount, &item.Receive, &item.Rate, &item.Reason, &item.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return OfferHandoffCandidate{}, ErrOfferHandoffCandidateNotFound
	}
	if err != nil {
		return OfferHandoffCandidate{}, err
	}
	return item, nil
}

// ListCandidates devuelve las ofertas bloqueadas recientes, una por UUID, con
// su último estado de traspaso. Primero lee un lote reciente por el índice de
// core_decisions para no recorrer toda la tabla en cada refresco del panel.
func (repository *OfferHandoffRepository) ListCandidates(
	ctx context.Context,
	limit int,
) ([]OfferHandoffCandidate, error) {
	if repository == nil || repository.pool == nil {
		return nil, errors.New("postgres: repositorio de traspasos sin pool")
	}
	if limit <= 0 {
		return []OfferHandoffCandidate{}, nil
	}
	if limit > 100 {
		limit = 100
	}
	rows, err := repository.pool.Query(ctx, `
		WITH recent AS (
			SELECT event_id, offer_uuid, coin, side, amount, receive, rate, reason, created_at
			FROM shadow.core_decisions d
			WHERE NOT d.allowed AND d.core_kind IN ('blocked', 'manual_review')
			  AND NOT EXISTS (
			    SELECT 1 FROM shadow.core_operations o
			    WHERE o.offer_uuid = d.offer_uuid
			      AND o.state IN ('reserved', 'submitted', 'confirmed', 'uncertain')
			  )
			ORDER BY d.created_at DESC, d.event_id DESC
			LIMIT 500
		), latest AS (
			SELECT DISTINCT ON (offer_uuid)
			       event_id, offer_uuid, coin, side, amount, receive, rate, reason, created_at
			FROM recent
			ORDER BY offer_uuid, created_at DESC, event_id DESC
		)
		SELECT latest.event_id, latest.offer_uuid, latest.coin, latest.side,
		       latest.amount, latest.receive, latest.rate, latest.reason,
		       latest.created_at,
		       COALESCE(h.status, ''), COALESCE(h.reason, ''), COALESCE(h.error, ''),
		       COALESCE(h.updated_at, 0)
		FROM latest
		LEFT JOIN shadow.offer_handoffs h ON h.offer_uuid = latest.offer_uuid
		ORDER BY latest.created_at DESC, latest.event_id DESC
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]OfferHandoffCandidate, 0, limit)
	for rows.Next() {
		var item OfferHandoffCandidate
		if err := rows.Scan(
			&item.EventID, &item.OfferUUID, &item.Coin, &item.Side,
			&item.Amount, &item.Receive, &item.Rate, &item.Reason,
			&item.CreatedAt, &item.HandoffStatus, &item.HandoffReason,
			&item.HandoffError, &item.HandoffUpdatedAt,
		); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// ToMagda convierte una candidata y un motivo validado en el traspaso que se
// envía al puente. El importe dimensionado es también el monto exacto de la
// orden flexible, por eso requestedAmount se conserva separado.
func (item OfferHandoffCandidate) ToMagda(reason handoff.Reason) magda.Handoff {
	return magda.Handoff{
		OfferUUID:       item.OfferUUID,
		Coin:            strings.ToUpper(strings.TrimSpace(item.Coin)),
		Amount:          mustDecimal(item.Amount),
		Receive:         mustDecimal(item.Receive),
		Rate:            mustDecimal(item.Rate),
		Reason:          string(reason),
		RequestedAmount: mustDecimal(item.Amount),
	}
}

func mustDecimal(value string) decimal.Value {
	parsed, err := decimal.Parse(strings.TrimSpace(value))
	if err != nil {
		return decimal.Zero()
	}
	return parsed
}
