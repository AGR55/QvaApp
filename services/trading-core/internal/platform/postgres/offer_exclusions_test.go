package postgres_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/postgres"
)

// shadowOnlySetup abre la base de pruebas sin tocar tablas del esquema core,
// que no existen en el despliegue shadow.
func shadowOnlySetup(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_URL no configurado")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestExcludedOffersExpiraSoloRemoteCancel(t *testing.T) {
	pool := shadowOnlySetup(t)
	ctx := context.Background()
	repository := postgres.NewOfferExclusionRepository(pool)
	now := time.Now().UnixMilli()
	fresh := fmt.Sprintf("remote-fresh-%d", now)
	stale := fmt.Sprintf("remote-stale-%d", now)
	manual := fmt.Sprintf("manual-stale-%d", now)
	backfillFresh := fmt.Sprintf("backfill-fresh-%d", now)
	backfillStale := fmt.Sprintf("backfill-stale-%d", now)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM shadow.runtime_settings WHERE key LIKE 'excluded_offer:%' AND key = ANY($1)`,
			[]string{"excluded_offer:" + fresh, "excluded_offer:" + stale,
				"excluded_offer:" + manual, "excluded_offer:" + backfillFresh,
				"excluded_offer:" + backfillStale})
	})
	insert := func(uuid, source string, createdAt int64) {
		if _, err := pool.Exec(ctx, `
			INSERT INTO shadow.runtime_settings (key, value, updated_at)
			VALUES ($1, jsonb_build_object('source', $2::text, 'created_at', $3::bigint), $4)
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = EXCLUDED.updated_at`,
			"excluded_offer:"+uuid, source, createdAt, now); err != nil {
			t.Fatal(err)
		}
	}
	insert(fresh, "remote_cancel", now)
	insert(stale, "remote_cancel", now-(7*time.Hour).Milliseconds())
	insert(manual, "manual_cancel", now-(7*time.Hour).Milliseconds())
	insert(backfillFresh, "backfill_cancel", now-(13*24*time.Hour).Milliseconds())
	insert(backfillStale, "backfill_cancel", now-(15*24*time.Hour).Milliseconds())

	excluded, err := repository.ExcludedOffers(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	present := map[string]bool{}
	for _, uuid := range excluded {
		present[uuid] = true
	}
	if !present[fresh] {
		t.Fatal("una cancelación remota reciente debe seguir excluida")
	}
	if present[stale] {
		t.Fatal("una cancelación remota vieja no debe bloquear la oferta")
	}
	if !present[manual] {
		t.Fatal("una cancelación manual no debe caducar")
	}
	if !present[backfillFresh] {
		t.Fatal("un backfill reciente debe seguir excluido")
	}
	if present[backfillStale] {
		t.Fatal("un backfill histórico no debe bloquear la oferta para siempre")
	}
	var staleExists bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM shadow.runtime_settings WHERE key = $1)`,
		"excluded_offer:"+stale).Scan(&staleExists); err != nil {
		t.Fatal(err)
	}
	if !staleExists {
		t.Fatal("la exclusión remota vieja debe conservarse como marcador")
	}
	if err := repository.ExcludeOffer(ctx, stale, "remote_cancel", now); err != nil {
		t.Fatal(err)
	}
	excluded, err = repository.ExcludedOffers(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	present = map[string]bool{}
	for _, uuid := range excluded {
		present[uuid] = true
	}
	if !present[stale] {
		t.Fatal("una nueva cancelación remota debe refrescar la exclusión")
	}
}

func TestBackfillCancelledExcluyeOperacionesCanceladas(t *testing.T) {
	pool := shadowOnlySetup(t)
	ctx := context.Background()
	offer := "cancelled-backfill-test"
	if _, err := pool.Exec(ctx, `
		INSERT INTO shadow.local_operations
			(uuid, offer_type, coin, amount, receive, rate, state, auto_applied,
			 order_uuid, created_at, updated_at)
		VALUES ($1, 'sell', 'BANK_CUP', 10, 11, 1.1, 'cancelled', true, '', 100, 100)`,
		offer); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM shadow.local_operations WHERE uuid = $1`, offer)
		_, _ = pool.Exec(context.Background(), `DELETE FROM shadow.runtime_settings WHERE key = $1`, "excluded_offer:"+offer)
	})
	repository := postgres.NewOfferExclusionRepository(pool)
	if _, err := repository.BackfillCancelled(ctx, 200); err != nil {
		t.Fatal(err)
	}
	excluded, err := repository.IsOfferExcluded(ctx, offer)
	if err != nil || !excluded {
		t.Fatalf("excluded=%v err=%v", excluded, err)
	}
}
