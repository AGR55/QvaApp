package main

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AGR55/QvaApp/services/trading-core/internal/magda"
)

func TestPostgresCoverStorePersistsAndDeletes(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_URL no configurado")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	store := newPostgresCoverStore(pool)
	ctx := context.Background()
	task := magda.CoverTask{
		OperationID: "cover-store-test", Coin: "BANK_CUP",
		Amount: "12.5", Reason: "prueba", Attempts: 2, NextAtMS: 123, Alerted: true,
	}
	t.Cleanup(func() { _ = store.Delete(context.Background(), task.OperationID) })
	if err := store.Save(ctx, task); err != nil {
		t.Fatal(err)
	}
	tasks, err := store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, loaded := range tasks {
		if loaded.OperationID == task.OperationID {
			found = true
			if loaded.Coin != task.Coin || loaded.Amount != task.Amount ||
				loaded.Attempts != task.Attempts || loaded.NextAtMS != task.NextAtMS ||
				!loaded.Alerted {
				t.Fatalf("tarea = %+v", loaded)
			}
		}
	}
	if !found {
		t.Fatal("no se recuperó la cobertura persistida")
	}
	if err := store.Delete(ctx, task.OperationID); err != nil {
		t.Fatal(err)
	}
	tasks, err = store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, loaded := range tasks {
		if loaded.OperationID == task.OperationID {
			t.Fatal("la cobertura no se borró")
		}
	}
}
