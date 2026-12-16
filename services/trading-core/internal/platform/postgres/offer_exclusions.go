package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const offerExclusionPrefix = "excluded_offer:"

// remoteCancelExclusionTTL evita bloquear para siempre una oferta fija que
// QvaPay canceló y volvió a abrir. Las cancelaciones manuales del propietario
// y las del propio bot se conservan sin caducidad.
const remoteCancelExclusionTTL = 6 * time.Hour

// backfillCancelExclusionTTL evita que una exclusión histórica creada al
// migrar la lista oculte para siempre una oferta fija que volvió a abrirse.
// Las cancelaciones manuales nuevas siguen siendo permanentes.
const backfillCancelExclusionTTL = 14 * 24 * time.Hour

// OfferExclusionRepository conserva las ofertas que el propietario canceló
// manualmente. Se guardan en runtime_settings para que hunter, core y edge
// compartan la misma decisión sin una migración adicional.
type OfferExclusionRepository struct {
	pool *pgxpool.Pool
}

func NewOfferExclusionRepository(pool *pgxpool.Pool) *OfferExclusionRepository {
	return &OfferExclusionRepository{pool: pool}
}

func (repository *OfferExclusionRepository) ExcludeOffer(
	ctx context.Context,
	offerUUID, source string,
	now int64,
) error {
	if repository == nil || repository.pool == nil {
		return errors.New("offer exclusions: repositorio sin pool")
	}
	offerUUID = strings.TrimSpace(offerUUID)
	if offerUUID == "" {
		return errors.New("offer exclusions: UUID vacío")
	}
	payload, err := json.Marshal(map[string]any{
		"source": source, "created_at": now,
	})
	if err != nil {
		return err
	}
	_, err = repository.pool.Exec(ctx, `
		INSERT INTO shadow.runtime_settings (key, value, updated_at)
		VALUES ($1, $2::jsonb, $3)
		ON CONFLICT (key) DO UPDATE
		SET value = EXCLUDED.value, updated_at = EXCLUDED.updated_at`,
		offerExclusionPrefix+offerUUID, string(payload), now)
	return err
}

// BackfillCancelled excluye las operaciones que ya terminaron canceladas
// antes de que existiera la lista. No toca completadas ni rechazadas.
func (repository *OfferExclusionRepository) BackfillCancelled(
	ctx context.Context,
	now int64,
) (int64, error) {
	if repository == nil || repository.pool == nil {
		return 0, errors.New("offer exclusions: repositorio sin pool")
	}
	tag, err := repository.pool.Exec(ctx, `
		INSERT INTO shadow.runtime_settings (key, value, updated_at)
		SELECT 'excluded_offer:' || uuid,
		       jsonb_build_object('source', 'backfill_cancel', 'created_at', $1::bigint),
		       $1::bigint
		FROM shadow.local_operations
		WHERE state = 'cancelled'
		ON CONFLICT (key) DO NOTHING`, now)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func (repository *OfferExclusionRepository) IsOfferExcluded(
	ctx context.Context,
	offerUUID string,
) (bool, error) {
	if repository == nil || repository.pool == nil {
		return false, errors.New("offer exclusions: repositorio sin pool")
	}
	var exists bool
	err := repository.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM shadow.runtime_settings WHERE key = $1
		)`, offerExclusionPrefix+strings.TrimSpace(offerUUID)).Scan(&exists)
	return exists, err
}

func (repository *OfferExclusionRepository) ExcludedOffers(
	ctx context.Context,
	nowMS int64,
) ([]string, error) {
	if repository == nil || repository.pool == nil {
		return nil, errors.New("offer exclusions: repositorio sin pool")
	}
	// Una oferta fija puede reabrir tras una cancelación remota o tras una
	// exclusión histórica del backfill. Pasado el TTL se ignora la exclusión,
	// pero la fila se conserva para que el backfill no la vuelva a convertir en
	// permanente. Una nueva cancelación la refresca.
	rows, err := repository.pool.Query(ctx, `
		SELECT key FROM shadow.runtime_settings
		WHERE key LIKE $1
		  AND NOT (
		    (value->>'source' = 'remote_cancel'
		     AND COALESCE((value->>'created_at')::bigint, 0) < $2)
		    OR
		    (value->>'source' = 'backfill_cancel'
		     AND COALESCE((value->>'created_at')::bigint, 0) < $3)
		  )`,
		offerExclusionPrefix+"%",
		nowMS-remoteCancelExclusionTTL.Milliseconds(),
		nowMS-backfillCancelExclusionTTL.Milliseconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]string, 0)
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		result = append(result, strings.TrimPrefix(key, offerExclusionPrefix))
	}
	return result, rows.Err()
}

// AllowOffer elimina la exclusión para que el propietario pueda revertirla.
func (repository *OfferExclusionRepository) AllowOffer(
	ctx context.Context,
	offerUUID string,
) error {
	if repository == nil || repository.pool == nil {
		return errors.New("offer exclusions: repositorio sin pool")
	}
	_, err := repository.pool.Exec(ctx, `
		DELETE FROM shadow.runtime_settings WHERE key = $1`,
		offerExclusionPrefix+strings.TrimSpace(offerUUID))
	return err
}

// AllowOfferBySource elimina la exclusión solo si pertenece a la fuente
// indicada. Un traspaso fallido no debe borrar una cancelación manual previa.
func (repository *OfferExclusionRepository) AllowOfferBySource(
	ctx context.Context,
	offerUUID, source string,
) error {
	if repository == nil || repository.pool == nil {
		return errors.New("offer exclusions: repositorio sin pool")
	}
	_, err := repository.pool.Exec(ctx, `
		DELETE FROM shadow.runtime_settings
		WHERE key = $1 AND value->>'source' = $2`,
		offerExclusionPrefix+strings.TrimSpace(offerUUID), strings.TrimSpace(source))
	return err
}
