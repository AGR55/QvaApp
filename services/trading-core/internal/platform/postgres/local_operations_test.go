package postgres_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/postgres"
)

func TestLocalOperationUpsertRefrescaCreatedAtEnNuevaAplicacion(t *testing.T) {
	pool := shadowOnlySetup(t)
	ctx := context.Background()
	repository := postgres.NewLocalOperationRepository(pool)
	uuid := fmt.Sprintf("local-op-test-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM shadow.local_operations WHERE uuid = $1`, uuid)
	})

	first := postgres.LocalOperation{
		UUID: uuid, OfferType: "sell", Coin: "BANK_CUP", State: "cancelled",
		Amount: 1, Receive: 999, Rate: 999, CreatedAt: 100, UpdatedAt: 100,
	}
	if err := repository.Upsert(ctx, first); err != nil {
		t.Fatal(err)
	}

	reapplied := first
	reapplied.State = "applied"
	reapplied.CreatedAt, reapplied.UpdatedAt = 200, 200
	if err := repository.Upsert(ctx, reapplied); err != nil {
		t.Fatal(err)
	}
	operation, found, err := repository.Get(ctx, uuid)
	if err != nil || !found {
		t.Fatalf("found=%v err=%v", found, err)
	}
	if operation.State != "applied" {
		t.Fatalf("estado = %q", operation.State)
	}
	if operation.CreatedAt != 200 {
		t.Fatalf("created_at = %d, quiero 200", operation.CreatedAt)
	}

	// Una sincronización antigua no debe retroceder el created_at.
	stale := reapplied
	stale.CreatedAt = 150
	stale.UpdatedAt = 300
	if err := repository.Upsert(ctx, stale); err != nil {
		t.Fatal(err)
	}
	operation, _, err = repository.Get(ctx, uuid)
	if err != nil {
		t.Fatal(err)
	}
	if operation.CreatedAt != 200 {
		t.Fatalf("created_at retrocedió a %d", operation.CreatedAt)
	}
}
