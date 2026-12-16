package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AGR55/QvaApp/services/trading-core/internal/magda"
)

const magdaCoverPrefix = "magda_cover:"

// postgresCoverStore persiste las coberturas pendientes en runtime_settings.
// Así un reinicio no pierde el débito que Magda ya aceptó ni repite el crédito.
type postgresCoverStore struct {
	pool *pgxpool.Pool
}

func newPostgresCoverStore(pool *pgxpool.Pool) *postgresCoverStore {
	if pool == nil {
		return nil
	}
	return &postgresCoverStore{pool: pool}
}

func (store *postgresCoverStore) Save(ctx context.Context, task magda.CoverTask) error {
	if store == nil || store.pool == nil {
		return nil
	}
	if strings.TrimSpace(task.OperationID) == "" {
		return errors.New("cobertura fiat sin operación")
	}
	payload, err := json.Marshal(task)
	if err != nil {
		return err
	}
	_, err = store.pool.Exec(ctx, `
		INSERT INTO shadow.runtime_settings (key, value, updated_at)
		VALUES ($1, $2::jsonb, $3)
		ON CONFLICT (key) DO UPDATE
		SET value = EXCLUDED.value, updated_at = EXCLUDED.updated_at`,
		magdaCoverPrefix+task.OperationID, string(payload), time.Now().UnixMilli())
	return err
}

func (store *postgresCoverStore) Delete(ctx context.Context, operationID string) error {
	if store == nil || store.pool == nil {
		return nil
	}
	_, err := store.pool.Exec(ctx,
		`DELETE FROM shadow.runtime_settings WHERE key = $1`,
		magdaCoverPrefix+strings.TrimSpace(operationID))
	return err
}

func (store *postgresCoverStore) Load(ctx context.Context) ([]magda.CoverTask, error) {
	if store == nil || store.pool == nil {
		return nil, nil
	}
	rows, err := store.pool.Query(ctx, `
		SELECT value FROM shadow.runtime_settings
		WHERE key LIKE $1
		ORDER BY key`, magdaCoverPrefix+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tasks := make([]magda.CoverTask, 0)
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var task magda.CoverTask
		if err := json.Unmarshal(raw, &task); err != nil {
			continue
		}
		if strings.TrimSpace(task.OperationID) == "" {
			continue
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}
