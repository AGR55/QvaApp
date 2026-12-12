package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5/pgxpool"
)

// RetentionRepository borra histórico por lotes. Todas las funciones respetan
// el contexto y el tamaño de lote para no generar transacciones gigantes ni
// bloquear el camino caliente del hunter.
type RetentionRepository struct {
	pool *pgxpool.Pool
}

func NewRetentionRepository(pool *pgxpool.Pool) *RetentionRepository {
	return &RetentionRepository{pool: pool}
}

func (repository *RetentionRepository) ready() error {
	if repository == nil || repository.pool == nil {
		return errors.New("retention: repositorio sin pool")
	}
	return nil
}

// DeleteProcessedHunterEvents elimina eventos procesados anteriores a cutoffMS
// (epoch en milisegundos). core_decisions se borra por la FK ON DELETE CASCADE.
func (repository *RetentionRepository) DeleteProcessedHunterEvents(
	ctx context.Context,
	cutoffMS int64,
	batchSize int,
) (int64, error) {
	if err := repository.ready(); err != nil {
		return 0, err
	}
	if batchSize <= 0 {
		batchSize = 1000
	}
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		tag, err := repository.pool.Exec(ctx, `
			WITH old AS (
				SELECT event_id
				FROM shadow.hunter_events
				WHERE state = 'processed'
				  AND processed_at IS NOT NULL
				  AND processed_at < $1
				ORDER BY processed_at
				LIMIT $2
			)
			DELETE FROM shadow.hunter_events AS events
			USING old
			WHERE events.event_id = old.event_id`,
			cutoffMS, batchSize)
		if err != nil {
			return total, err
		}
		deleted := tag.RowsAffected()
		total += deleted
		if deleted < int64(batchSize) {
			return total, nil
		}
	}
}

const secondsEpochCeiling = 100_000_000_000

// NormalizeHunterEventCreatedAt convierte a milisegundos las filas históricas
// que se insertaron en segundos. Procesa como máximo maxBatches lotes de
// batchSize filas para repartir la carga; maxBatches <= 0 significa todos.
func (repository *RetentionRepository) NormalizeHunterEventCreatedAt(
	ctx context.Context,
	batchSize, maxBatches int,
) (int64, error) {
	if err := repository.ready(); err != nil {
		return 0, err
	}
	if batchSize <= 0 {
		batchSize = 1000
	}
	var total int64
	for batch := 0; maxBatches <= 0 || batch < maxBatches; batch++ {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		tag, err := repository.pool.Exec(ctx, `
			WITH old AS (
				SELECT event_id
				FROM shadow.hunter_events
				WHERE created_at > 0 AND created_at < $2
				ORDER BY created_at
				LIMIT $1
				FOR UPDATE SKIP LOCKED
			)
			UPDATE shadow.hunter_events AS events
			SET created_at = events.created_at * 1000
			FROM old
			WHERE events.event_id = old.event_id`,
			batchSize, secondsEpochCeiling)
		if err != nil {
			return total, err
		}
		updated := tag.RowsAffected()
		total += updated
		if updated < int64(batchSize) {
			break
		}
	}
	return total, nil
}

// DeleteHunterCandidatesBefore elimina candidatos anteriores a cutoffSeconds.
func (repository *RetentionRepository) DeleteHunterCandidatesBefore(
	ctx context.Context,
	cutoffSeconds int64,
	batchSize int,
) (int64, error) {
	if err := repository.ready(); err != nil {
		return 0, err
	}
	if batchSize <= 0 {
		batchSize = 1000
	}
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		tag, err := repository.pool.Exec(ctx, `
			WITH old AS (
				SELECT poll_id, offer_uuid
				FROM shadow.hunter_candidates
				WHERE observed_at < $1
				LIMIT $2
			)
			DELETE FROM shadow.hunter_candidates AS candidates
			USING old
			WHERE candidates.poll_id = old.poll_id
			  AND candidates.offer_uuid = old.offer_uuid`,
			cutoffSeconds, batchSize)
		if err != nil {
			return total, err
		}
		deleted := tag.RowsAffected()
		total += deleted
		if deleted < int64(batchSize) {
			return total, nil
		}
	}
}

// DeleteHunterPollsBefore elimina polls anteriores a cutoffSeconds. Sus
// candidatos se borran por la FK ON DELETE CASCADE.
func (repository *RetentionRepository) DeleteHunterPollsBefore(
	ctx context.Context,
	cutoffSeconds int64,
	batchSize int,
) (int64, error) {
	if err := repository.ready(); err != nil {
		return 0, err
	}
	if batchSize <= 0 {
		batchSize = 1000
	}
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		tag, err := repository.pool.Exec(ctx, `
			WITH old AS (
				SELECT poll_id
				FROM shadow.hunter_polls
				WHERE polled_at < $1
				LIMIT $2
			)
			DELETE FROM shadow.hunter_polls AS polls
			USING old
			WHERE polls.poll_id = old.poll_id`,
			cutoffSeconds, batchSize)
		if err != nil {
			return total, err
		}
		deleted := tag.RowsAffected()
		total += deleted
		if deleted < int64(batchSize) {
			return total, nil
		}
	}
}

// DeleteFeedEvents elimina eventos de feed anteriores a cutoffMS que ya no
// tengan un reenvío pendiente. El outbox entregado cae por ON DELETE CASCADE.
func (repository *RetentionRepository) DeleteFeedEvents(
	ctx context.Context,
	cutoffMS int64,
	batchSize int,
) (int64, error) {
	if err := repository.ready(); err != nil {
		return 0, err
	}
	if batchSize <= 0 {
		batchSize = 1000
	}
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		tag, err := repository.pool.Exec(ctx, `
			WITH old AS (
				SELECT events.event_key
				FROM shadow.qvapay_feed_events AS events
				WHERE events.received_at < $1
				  AND NOT EXISTS (
					SELECT 1
					FROM shadow.qvapay_feed_forward_outbox AS outbox
					WHERE outbox.event_key = events.event_key
					  AND outbox.delivered_at IS NULL
				  )
				ORDER BY events.received_at
				LIMIT $2
			)
			DELETE FROM shadow.qvapay_feed_events AS events
			USING old
			WHERE events.event_key = old.event_key`,
			cutoffMS, batchSize)
		if err != nil {
			return total, err
		}
		deleted := tag.RowsAffected()
		total += deleted
		if deleted < int64(batchSize) {
			return total, nil
		}
	}
}
