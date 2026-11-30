package magda

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/AGR55/QvaApp/services/shared/decimal"
	"github.com/AGR55/QvaApp/services/trading-core/internal/runtimeconfig"
)

type fakeDebitClient struct {
	mu           sync.Mutex
	insufficient bool
	calls        int
	lastKey      string
	lastAmount   decimal.Value
}

func (client *fakeDebitClient) Debit(
	_ context.Context, _ string, amount decimal.Value, key, _ string,
) (DebitResult, error) {
	client.mu.Lock()
	defer client.mu.Unlock()
	client.calls++
	client.lastKey = key
	client.lastAmount = amount
	if client.insufficient {
		return DebitResult{Insufficient: true}, ErrInsufficientFiat
	}
	return DebitResult{Applied: true}, nil
}

type fakeLocalFiat struct {
	mu      sync.Mutex
	calls   int
	applied bool
	last    runtimeconfig.FiatMovement
}

func (local *fakeLocalFiat) ApplyFiatMovementResult(
	_ context.Context, movement runtimeconfig.FiatMovement,
) (runtimeconfig.FiatMovementResult, error) {
	local.mu.Lock()
	defer local.mu.Unlock()
	local.calls++
	local.last = movement
	return runtimeconfig.FiatMovementResult{Applied: local.applied}, nil
}

type fakeCoverStore struct {
	mu    sync.Mutex
	saved map[string]CoverTask
}

func (store *fakeCoverStore) Save(_ context.Context, task CoverTask) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.saved == nil {
		store.saved = map[string]CoverTask{}
	}
	store.saved[task.OperationID] = task
	return nil
}

func (store *fakeCoverStore) Delete(_ context.Context, operationID string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	delete(store.saved, operationID)
	return nil
}

func (store *fakeCoverStore) Load(context.Context) ([]CoverTask, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	tasks := make([]CoverTask, 0, len(store.saved))
	for _, task := range store.saved {
		tasks = append(tasks, task)
	}
	return tasks, nil
}

func TestCovererDebitsMagdaAndCreditsLocalIdempotently(t *testing.T) {
	client := &fakeDebitClient{}
	local := &fakeLocalFiat{applied: true}
	store := &fakeCoverStore{}
	alerts := 0
	credits := 0
	coverer := NewCoverer(client, local, store, nil, func(context.Context, string, string) { alerts++ })
	coverer.SetOnCredit(func() { credits++ })
	now := time.UnixMilli(1_700_000_000_000)
	coverer.now = func() time.Time { return now }

	coverer.Cover(context.Background(), "op-1", "BANK_CUP", decimal.MustParse("100"), "cobertura")
	coverer.runDue(context.Background())

	if client.calls != 1 || client.lastKey != "cover:op-1" ||
		client.lastAmount.Cmp(decimal.MustParse("100")) != 0 {
		t.Fatalf("cliente = %+v key=%s amount=%s", client, client.lastKey, client.lastAmount.Format(2))
	}
	if local.calls != 1 || local.last.Key != "partner-cover:op-1" ||
		local.last.Direction != "credit" ||
		local.last.Amount != 100 {
		t.Fatalf("local = %+v", local.last)
	}
	if stats := coverer.Stats(); stats.Applied != 1 || stats.Pending != 0 {
		t.Fatalf("stats = %+v", stats)
	}
	if len(store.saved) != 0 {
		t.Fatalf("quedaron tareas persistidas: %+v", store.saved)
	}
	if alerts != 0 || credits != 1 {
		t.Fatalf("alertas = %d créditos = %d", alerts, credits)
	}
}

func TestCovererRetriesInsufficientWithBackoff(t *testing.T) {
	client := &fakeDebitClient{insufficient: true}
	local := &fakeLocalFiat{applied: true}
	store := &fakeCoverStore{}
	alerts := 0
	coverer := NewCoverer(client, local, store, nil, func(context.Context, string, string) { alerts++ })
	now := time.UnixMilli(1_700_000_000_000)
	coverer.now = func() time.Time { return now }

	coverer.Cover(context.Background(), "op-2", "BANK_CUP", decimal.MustParse("100"), "cobertura")
	coverer.runDue(context.Background())
	if local.calls != 0 {
		t.Fatalf("no debía acreditar localmente: %d", local.calls)
	}
	stats := coverer.Stats()
	if stats.Pending != 1 || stats.Rejected != 1 || alerts != 1 {
		t.Fatalf("stats = %+v alerts=%d", stats, alerts)
	}
	task := store.saved["op-2"]
	if task.Attempts != 1 || task.NextAtMS <= now.UnixMilli() || !task.Alerted {
		t.Fatalf("tarea = %+v", task)
	}

	now = time.UnixMilli(task.NextAtMS)
	client.mu.Lock()
	client.insufficient = false
	client.mu.Unlock()
	coverer.runDue(context.Background())
	if local.calls != 1 || local.last.Key != "partner-cover:op-2" {
		t.Fatalf("local = %+v calls=%d", local.last, local.calls)
	}
	if stats = coverer.Stats(); stats.Pending != 0 || stats.Applied != 1 {
		t.Fatalf("stats final = %+v", stats)
	}
	if alerts != 1 {
		t.Fatalf("no debía alertar dos veces: %d", alerts)
	}
	if len(store.saved) != 0 {
		t.Fatalf("quedaron tareas persistidas: %+v", store.saved)
	}
}

func TestCovererLoadsPendingTaskAndResumes(t *testing.T) {
	client := &fakeDebitClient{}
	local := &fakeLocalFiat{applied: true}
	store := &fakeCoverStore{saved: map[string]CoverTask{
		"op-3": {
			OperationID: "op-3", Coin: "BANK_CUP", Amount: "40.00000000",
			Reason: "cobertura", Attempts: 2, NextAtMS: 1,
		},
	}}
	coverer := NewCoverer(client, local, store, nil, nil)
	if err := coverer.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	coverer.runDue(context.Background())
	if client.calls != 1 || local.calls != 1 || local.last.Key != "partner-cover:op-3" {
		t.Fatalf("client=%+v local=%+v", client, local.last)
	}
	if stats := coverer.Stats(); stats.Pending != 0 || stats.Applied != 1 {
		t.Fatalf("stats = %+v", stats)
	}
}
