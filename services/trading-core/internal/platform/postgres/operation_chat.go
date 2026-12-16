package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ChatWatchOperation es una operación que el vigilante del chat puede atender.
type ChatWatchOperation struct {
	UUID           string
	OfferType      string
	Coin           string
	State          string
	OrderUUID      string
	CounterpartyID string
	CreatedAt      int64
	UpdatedAt      int64
}

// OperationChatState guarda los avisos ya enviados y el cursor de mensajes.
// Los ceros significan "sin enviar" o "sin mensaje".
type OperationChatState struct {
	OperationUUID     string
	StartNoticeAt     int64
	PaymentNoticeAt   int64
	RatingNoticeAt    int64
	CancelRequestedAt int64
	CancelConfirmedAt int64
	CancelReplyAt     int64
	LastMessageAt     int64
	LastMessageID     string
}

// OperationChatRepository mantiene shadow.operation_chat_state. No mueve
// dinero: sólo registra la idempotencia del vigilante.
type OperationChatRepository struct {
	pool *pgxpool.Pool
}

// NewOperationChatRepository crea el repositorio.
func NewOperationChatRepository(pool *pgxpool.Pool) *OperationChatRepository {
	return &OperationChatRepository{pool: pool}
}

// ListWatchOperations devuelve operaciones activas y completadas recientes sin
// aviso de valoración. El límite acota el trabajo de cada tick.
func (repository *OperationChatRepository) ListWatchOperations(
	ctx context.Context,
	completedSinceMS int64,
	limit int,
) ([]ChatWatchOperation, error) {
	if repository == nil || repository.pool == nil {
		return nil, errors.New("operation chat: repositorio sin pool")
	}
	if limit <= 0 {
		return nil, nil
	}
	rows, err := repository.pool.Query(ctx, `
		SELECT l.uuid, l.offer_type, l.coin, l.state,
		       COALESCE(l.order_uuid, ''), COALESCE(l.counterparty_id, ''),
		       l.created_at, l.updated_at
		FROM shadow.local_operations l
		LEFT JOIN shadow.operation_chat_state s ON s.operation_uuid = l.uuid
		WHERE l.state IN ('applied', 'acknowledged', 'paid', 'revision')
		   OR (l.state = 'completed' AND l.updated_at >= $1 AND s.rating_notice_at IS NULL)
		ORDER BY l.updated_at DESC, l.uuid
		LIMIT $2`, completedSinceMS, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	operations := make([]ChatWatchOperation, 0, limit)
	for rows.Next() {
		var operation ChatWatchOperation
		if err := rows.Scan(
			&operation.UUID, &operation.OfferType, &operation.Coin, &operation.State,
			&operation.OrderUUID, &operation.CounterpartyID,
			&operation.CreatedAt, &operation.UpdatedAt,
		); err != nil {
			return nil, err
		}
		operations = append(operations, operation)
	}
	return operations, rows.Err()
}

// EnsureChatState crea la fila con un cursor inicial. No retrocede un cursor
// existente y no reabre avisos ya enviados.
func (repository *OperationChatRepository) EnsureChatState(
	ctx context.Context,
	operationUUID string,
	baselineMS, nowMS int64,
) error {
	if repository == nil || repository.pool == nil {
		return errors.New("operation chat: repositorio sin pool")
	}
	_, err := repository.pool.Exec(ctx, `
		INSERT INTO shadow.operation_chat_state
			(operation_uuid, last_message_at, updated_at)
		VALUES ($1, $2, $3)
		ON CONFLICT (operation_uuid) DO NOTHING`,
		operationUUID, baselineMS, nowMS)
	return err
}

// ChatState lee el estado de una operación. Si no existe devuelve ceros.
func (repository *OperationChatRepository) ChatState(
	ctx context.Context,
	operationUUID string,
) (OperationChatState, error) {
	var state OperationChatState
	if repository == nil || repository.pool == nil {
		return state, errors.New("operation chat: repositorio sin pool")
	}
	err := repository.pool.QueryRow(ctx, `
		SELECT operation_uuid,
		       COALESCE(start_notice_at, 0), COALESCE(payment_notice_at, 0),
		       COALESCE(rating_notice_at, 0), COALESCE(cancel_requested_at, 0),
		       COALESCE(cancel_confirmed_at, 0), COALESCE(cancel_reply_at, 0),
		       last_message_at, last_message_id
		FROM shadow.operation_chat_state
		WHERE operation_uuid = $1`, operationUUID,
	).Scan(
		&state.OperationUUID, &state.StartNoticeAt, &state.PaymentNoticeAt,
		&state.RatingNoticeAt, &state.CancelRequestedAt, &state.CancelConfirmedAt,
		&state.CancelReplyAt, &state.LastMessageAt, &state.LastMessageID,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return OperationChatState{OperationUUID: operationUUID}, nil
	}
	return state, err
}

// MarkStartNotice registra el aviso inicial. COALESCE evita pisar un valor
// anterior si dos ticks se solapan.
func (repository *OperationChatRepository) MarkStartNotice(
	ctx context.Context,
	operationUUID string,
	nowMS int64,
) error {
	return repository.mark(ctx, "start_notice_at", operationUUID, nowMS)
}

// MarkPaymentNotice registra el aviso de pago marcado.
func (repository *OperationChatRepository) MarkPaymentNotice(
	ctx context.Context,
	operationUUID string,
	nowMS int64,
) error {
	return repository.mark(ctx, "payment_notice_at", operationUUID, nowMS)
}

// MarkRatingNotice registra la petición de valoración.
func (repository *OperationChatRepository) MarkRatingNotice(
	ctx context.Context,
	operationUUID string,
	nowMS int64,
) error {
	return repository.mark(ctx, "rating_notice_at", operationUUID, nowMS)
}

// MarkCancelReply registra que ya se respondió a una solicitud de cancelación
// que no se pudo ejecutar.
func (repository *OperationChatRepository) MarkCancelReply(
	ctx context.Context,
	operationUUID string,
	nowMS int64,
) error {
	return repository.mark(ctx, "cancel_reply_at", operationUUID, nowMS)
}

func (repository *OperationChatRepository) mark(
	ctx context.Context,
	column, operationUUID string,
	nowMS int64,
) error {
	if repository == nil || repository.pool == nil {
		return errors.New("operation chat: repositorio sin pool")
	}
	// La columna nunca viene del usuario: sólo de los métodos de este archivo.
	query := `UPDATE shadow.operation_chat_state
		SET ` + column + ` = COALESCE(` + column + `, $2), updated_at = $2
		WHERE operation_uuid = $1`
	_, err := repository.pool.Exec(ctx, query, operationUUID, nowMS)
	return err
}

// AdvanceChatMessages mueve el cursor sin retroceder.
func (repository *OperationChatRepository) AdvanceChatMessages(
	ctx context.Context,
	operationUUID string,
	atMS int64,
	messageID string,
	nowMS int64,
) error {
	if repository == nil || repository.pool == nil {
		return errors.New("operation chat: repositorio sin pool")
	}
	_, err := repository.pool.Exec(ctx, `
		UPDATE shadow.operation_chat_state
		SET last_message_at = GREATEST(last_message_at, $2),
		    last_message_id = CASE WHEN $2 >= last_message_at THEN $3 ELSE last_message_id END,
		    updated_at = $4
		WHERE operation_uuid = $1`,
		operationUUID, atMS, messageID, nowMS)
	return err
}

// ClaimChatCancel reserva un intento de cancelación. El cooldown evita repetir
// una mutación incierta en cada tick; una cancelación confirmada no se repite.
func (repository *OperationChatRepository) ClaimChatCancel(
	ctx context.Context,
	operationUUID string,
	nowMS int64,
	cooldown time.Duration,
) (bool, error) {
	if repository == nil || repository.pool == nil {
		return false, errors.New("operation chat: repositorio sin pool")
	}
	cutoff := nowMS - cooldown.Milliseconds()
	tag, err := repository.pool.Exec(ctx, `
		UPDATE shadow.operation_chat_state
		SET cancel_requested_at = $2, updated_at = $2
		WHERE operation_uuid = $1
		  AND cancel_confirmed_at IS NULL
		  AND (cancel_requested_at IS NULL OR cancel_requested_at <= $3)`,
		operationUUID, nowMS, cutoff)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// ClearChatCancel anula una solicitud pendiente cuando el pago ya se marcó.
func (repository *OperationChatRepository) ClearChatCancel(
	ctx context.Context,
	operationUUID string,
	nowMS int64,
) error {
	if repository == nil || repository.pool == nil {
		return errors.New("operation chat: repositorio sin pool")
	}
	_, err := repository.pool.Exec(ctx, `
		UPDATE shadow.operation_chat_state
		SET cancel_requested_at = NULL, cancel_reply_at = NULL, updated_at = $2
		WHERE operation_uuid = $1 AND cancel_confirmed_at IS NULL`,
		operationUUID, nowMS)
	return err
}

// ConfirmChatCancel marca la cancelación como aplicada.
func (repository *OperationChatRepository) ConfirmChatCancel(
	ctx context.Context,
	operationUUID string,
	nowMS int64,
) error {
	if repository == nil || repository.pool == nil {
		return errors.New("operation chat: repositorio sin pool")
	}
	_, err := repository.pool.Exec(ctx, `
		UPDATE shadow.operation_chat_state
		SET cancel_confirmed_at = COALESCE(cancel_confirmed_at, $2),
		    cancel_requested_at = COALESCE(cancel_requested_at, $2),
		    updated_at = $2
		WHERE operation_uuid = $1`, operationUUID, nowMS)
	return err
}
