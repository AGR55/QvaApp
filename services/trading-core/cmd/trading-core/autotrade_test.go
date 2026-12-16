package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/AGR55/QvaApp/services/shared/decimal"
	"github.com/AGR55/QvaApp/services/trading-core/internal/core"
	"github.com/AGR55/QvaApp/services/trading-core/internal/domain/riskpolicy"
	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/postgres"
	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/qvapay"
	"github.com/AGR55/QvaApp/services/trading-core/internal/runtimeconfig"
)

type fakeOperationRepo struct {
	operation core.Operation
	orders    []string
}

func (repo *fakeOperationRepo) Get(context.Context, string) (core.Operation, error) {
	return repo.operation, nil
}

func (repo *fakeOperationRepo) SubmitReserved(ctx context.Context, id string, now int64) (bool, error) {
	if repo.operation.State != core.StateReserved {
		return false, nil
	}
	_, err := repo.Transition(ctx, id, core.StateSubmitted, now)
	return err == nil, err
}

func (repo *fakeOperationRepo) SetOrder(_ context.Context, _ string, orderUUID string) error {
	repo.orders = append(repo.orders, orderUUID)
	repo.operation.OrderUUID = orderUUID
	return nil
}

func (repo *fakeOperationRepo) Transition(_ context.Context, _ string, state core.OperationState, now int64) (core.Operation, error) {
	next, err := repo.operation.Transition(state, now)
	if err == nil {
		repo.operation = next
	}
	return next, err
}

type fakeExecutor struct {
	calls int
	err   error
	order string
}

func (executor *fakeExecutor) Apply(context.Context, string, *decimal.Value) (string, error) {
	executor.calls++
	if executor.err != nil {
		return "", executor.err
	}
	return executor.order, nil
}

func reservedOperation(t *testing.T) core.Operation {
	t.Helper()
	operation, err := core.NewOperation("op-1", decimal.MustParse("10"), decimal.MustParse("11"), 1000)
	if err != nil {
		t.Fatal(err)
	}
	operation, err = operation.Transition(core.StateReserved, 2000)
	if err != nil {
		t.Fatal(err)
	}
	return operation
}

func TestAutoTraderDryRunDoesNotCallQvaPay(t *testing.T) {
	repo := &fakeOperationRepo{operation: reservedOperation(t)}
	executor := &fakeExecutor{}
	trader := &autoTrader{dryRun: true, executor: executor}
	state, err := trader.Execute(context.Background(), repo, "op-1", "offer-1", decimal.MustParse("10"), true, "sell")
	if err != nil || state != core.StateDryRun || executor.calls != 0 {
		t.Fatalf("state=%s err=%v calls=%d", state, err, executor.calls)
	}
}

func TestAutoTraderLiveOutcomes(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		state   core.OperationState
		wantErr bool
	}{
		{"success", nil, core.StateConfirmed, false},
		{"rejected", &qvapay.MutationError{Status: 409}, core.StateRejected, true},
		{"uncertain", errors.New("timeout"), core.StateUncertain, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &fakeOperationRepo{operation: reservedOperation(t)}
			executor := &fakeExecutor{err: tc.err, order: "order-1"}
			trader := &autoTrader{executor: executor}
			state, err := trader.Execute(context.Background(), repo, "op-1", "offer-1", decimal.MustParse("10"), true, "sell")
			if (err != nil) != tc.wantErr || state != tc.state || executor.calls != 1 {
				t.Fatalf("state=%s err=%v calls=%d", state, err, executor.calls)
			}
			if tc.state == core.StateConfirmed && len(repo.orders) != 1 {
				t.Fatalf("orden no persistida: %+v", repo.orders)
			}
		})
	}
}

type fakeOfferReader struct {
	offer qvapay.Offer
	user  qvapay.User
	err   error
}

func (reader *fakeOfferReader) Offer(context.Context, string) (qvapay.Offer, error) {
	return reader.offer, reader.err
}

func (reader *fakeOfferReader) User(context.Context) (qvapay.User, error) {
	return reader.user, reader.err
}

func TestAutoTraderSoloNotificaAplicacionesNuevas(t *testing.T) {
	cases := []struct {
		name         string
		dryRun       bool
		err          error
		preConfirmed bool
		want         int
		wantErr      bool
	}{
		{"aplicada", false, nil, false, 1, false},
		{"rechazada", false, &qvapay.MutationError{Status: 409}, false, 0, true},
		{"incierta", false, errors.New("timeout"), false, 0, true},
		{"dry-run", true, nil, false, 0, false},
		{"ya confirmada", false, nil, true, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			operation := reservedOperation(t)
			if tc.preConfirmed {
				operation, _ = operation.Transition(core.StateSubmitted, 3000)
				operation, _ = operation.Transition(core.StateConfirmed, 4000)
			}
			repo := &fakeOperationRepo{operation: operation}
			calls := 0
			order := ""
			offerType := ""
			trader := &autoTrader{
				dryRun: tc.dryRun, executor: &fakeExecutor{err: tc.err, order: "order-1"},
				onApplied: func(_ context.Context, _, _, orderUUID, appliedOfferType string) {
					calls++
					order = orderUUID
					offerType = appliedOfferType
				},
			}
			if _, err := trader.Execute(context.Background(), repo, "op-1", "offer-1",
				decimal.MustParse("10"), true, "sell"); (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr=%v", err, tc.wantErr)
			}
			if calls != tc.want {
				t.Fatalf("onApplied calls = %d, quiero %d", calls, tc.want)
			}
			if tc.want > 0 && order != "order-1" {
				t.Fatalf("order = %q", order)
			}
			if tc.want > 0 && offerType != "sell" {
				t.Fatalf("offerType = %q, quiero sell", offerType)
			}
		})
	}
}

func TestAutoTraderConfirmedIsIdempotent(t *testing.T) {
	operation := reservedOperation(t)
	operation, _ = operation.Transition(core.StateSubmitted, 3000)
	operation, _ = operation.Transition(core.StateConfirmed, 4000)
	repo := &fakeOperationRepo{operation: operation}
	executor := &fakeExecutor{order: "order-1"}
	trader := &autoTrader{executor: executor}
	state, err := trader.Execute(context.Background(), repo, "op-1", "offer-1", decimal.MustParse("10"), true, "sell")
	if err != nil || state != core.StateConfirmed || executor.calls != 0 {
		t.Fatalf("state=%s err=%v calls=%d", state, err, executor.calls)
	}
}

func TestReconcilerTransitionsUncertain(t *testing.T) {
	cases := []struct {
		name   string
		status string
		state  core.OperationState
	}{
		{"applied", "processing", core.StateReconciled},
		{"not applied", "open", core.StateRejected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			operation := reservedOperation(t)
			operation, _ = operation.Transition(core.StateSubmitted, 3000)
			operation, _ = operation.Transition(core.StateUncertain, 4000)
			repo := &fakeOperationRepo{operation: operation}
			reconciler := &operationReconciler{
				reader: &fakeOfferReader{offer: qvapay.Offer{Status: tc.status}},
				repo:   repo, now: func() time.Time { return time.Unix(1_700_000_000, 0) },
			}
			reconciler.reconcileOne(context.Background(), "op-1", "offer-1", "", string(core.StateUncertain))
			if repo.operation.State != tc.state {
				t.Fatalf("state=%s, se esperaba %s", repo.operation.State, tc.state)
			}
		})
	}
}

func TestSizePayloadAmount(t *testing.T) {
	config := core.Config{
		Limits: riskpolicy.Limits{
			MaxQusdPerOperation:       decimal.MustParse("500"),
			MaxConcurrentQusdExposure: decimal.MustParse("1000"),
			MaxDailyAppliedQusd:       decimal.MustParse("1000"),
		},
		Markets: map[string]core.Market{
			"CLASICA": {Code: "CLASICA", Active: true, PurchaseMaxQusd: decimal.MustParse("1000")},
		},
		Fiat: map[string]decimal.Value{"CLASICA": decimal.MustParse("1000")},
	}
	payload := hunterPayload{
		OfferUUID: "offer-1", Coin: "CLASICA", Side: "buy", Decision: "auto_buy",
		Amount: "100", Receive: "133", Rate: "1.33",
		OfferKind: "flexible", Available: "100", OrderMin: "5", OrderMax: "100",
	}
	amount, receive, sized, _ := sizePayloadAmount(payload, config, core.Usage{}, decimal.MustParse("1.33"))
	if !sized || amount.Cmp(decimal.MustParse("100")) != 0 || receive.Cmp(decimal.MustParse("133")) != 0 {
		t.Fatalf("amount=%s receive=%s sized=%v", amount.Compact(), receive.Compact(), sized)
	}

	config.Fiat["CLASICA"] = decimal.MustParse("100")
	amount, receive, sized, reason := sizePayloadAmount(payload, config, core.Usage{}, decimal.MustParse("1.33"))
	if !sized || amount.Cmp(decimal.MustParse("75.18")) != 0 || reason == "" {
		t.Fatalf("fondos: amount=%s reason=%q", amount.Compact(), reason)
	}
	if receive.Cmp(decimal.MustParse("99.9894")) != 0 {
		t.Fatalf("receive = %s", receive.Compact())
	}

	config.Fiat["CLASICA"] = decimal.MustParse("1000")
	amount, receive, sized, _ = sizePayloadAmount(payload, config,
		core.Usage{CommittedFiat: map[string]decimal.Value{"CLASICA": decimal.MustParse("900")}},
		decimal.MustParse("1.33"))
	if !sized || amount.Cmp(decimal.MustParse("75.18")) != 0 || receive.Cmp(decimal.MustParse("99.9894")) != 0 {
		t.Fatalf("fiat comprometido: amount=%s receive=%s sized=%v", amount.Compact(), receive.Compact(), sized)
	}

	config.Markets["CLASICA"] = core.Market{Code: "CLASICA", Active: true, PurchaseMaxQusd: decimal.MustParse("4")}
	amount, _, _, _ = sizePayloadAmount(payload, config, core.Usage{}, decimal.MustParse("1.33"))
	if amount.Sign() != 0 {
		t.Fatalf("se esperaba rechazo por mínimo, amount=%s", amount.Compact())
	}
}

func TestSizePayloadAmountIgnoresFixedOffers(t *testing.T) {
	payload := hunterPayload{OfferUUID: "o", Coin: "CLASICA", Side: "buy", Amount: "10", Receive: "11", Rate: "1.1"}
	if _, _, sized, _ := sizePayloadAmount(payload, core.Config{}, core.Usage{}, decimal.MustParse("1.1")); sized {
		t.Fatal("una oferta fija no debe dimensionarse")
	}
}

func TestQvapayTradeExecutorValidatesResponse(t *testing.T) {
	const offerUUID = "a617538e-e8a0-4797-bafe-3e8c00aa5cda"
	const orderUUID = "9c190663-340f-4b39-b237-bf0365f5cfe7"

	cases := []struct {
		name    string
		body    string
		amount  string
		wantErr bool
	}{
		{"ok", `{"order":"` + orderUUID + `","amount":5,"receive":5.5}`, "5", false},
		{"sin orden", `{"amount":5,"receive":5.5}`, "5", true},
		{"importe distinto", `{"order":"` + orderUUID + `","amount":4,"receive":5.5}`, "5", true},
		{"recepción cero", `{"order":"` + orderUUID + `","amount":5,"receive":0}`, "5", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			client := qvapay.NewMutationClient(server.URL, "token")
			client.Enable()
			executor := &qvapayTradeExecutor{client: client}
			amount := decimal.MustParse(tc.amount)
			order, err := executor.Apply(context.Background(), offerUUID, &amount)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("se esperaba error, order=%q", order)
				}
				return
			}
			if err != nil || order != orderUUID {
				t.Fatalf("order=%q err=%v", order, err)
			}
		})
	}
}

func TestAutoTraderFixedOfferNeedsNoOrder(t *testing.T) {
	repo := &fakeOperationRepo{operation: reservedOperation(t)}
	executor := &fakeExecutor{order: ""}
	trader := &autoTrader{executor: executor}
	state, err := trader.Execute(context.Background(), repo, "op-1", "offer-1", decimal.MustParse("10"), false, "sell")
	if err != nil || state != core.StateConfirmed || executor.calls != 1 {
		t.Fatalf("state=%s err=%v calls=%d", state, err, executor.calls)
	}
	if len(repo.orders) != 0 {
		t.Fatalf("una oferta fija no debe persistir orden: %+v", repo.orders)
	}
}

func TestLocalOperationStateMapping(t *testing.T) {
	cases := map[core.OperationState]string{
		core.StateConfirmed:  "applied",
		core.StateDryRun:     "dry_run",
		core.StateRejected:   "rejected",
		core.StateUncertain:  "uncertain",
		core.StateReconciled: "completed",
		core.StateReserved:   "",
	}
	for state, expected := range cases {
		if got := localOperationState(state); got != expected {
			t.Fatalf("%s -> %q, se esperaba %q", state, got, expected)
		}
	}
}

type fakeLocalOps struct {
	state  string
	calls  int
	record postgres.LocalOperation
	found  bool
}

func (fake *fakeLocalOps) Get(_ context.Context, _ string) (postgres.LocalOperation, bool, error) {
	return fake.record, fake.found, nil
}

func (fake *fakeLocalOps) SetState(_ context.Context, _ string, state string, _ int64) error {
	fake.state = state
	fake.calls++
	return nil
}

type fakeOperationFiat struct {
	debits     int
	credits    int
	reversals  int
	lastKey    string
	lastType   string
	lastAmount float64
	after      float64
}

func (fake *fakeOperationFiat) RecordOperationFiatResult(
	_ context.Context, _, key, offerType string, receive float64, _, _ string, _ int64,
) (runtimeconfig.FiatMovementResult, error) {
	fake.lastKey, fake.lastType, fake.lastAmount = key, offerType, receive
	if offerType == "sell" {
		fake.debits++
	} else {
		fake.credits++
	}
	return runtimeconfig.FiatMovementResult{Applied: true, After: fake.after}, nil
}

func (fake *fakeOperationFiat) ReverseOperationFiat(
	_ context.Context, _, key, offerType string, receive float64, _ string, _ int64,
) (bool, error) {
	fake.lastKey, fake.lastType, fake.lastAmount = key, offerType, receive
	fake.reversals++
	return true, nil
}

func TestReconcilerRefreshesConfirmedLocalState(t *testing.T) {
	operation := reservedOperation(t)
	operation, _ = operation.Transition(core.StateSubmitted, 3000)
	operation, _ = operation.Transition(core.StateConfirmed, 4000)
	repo := &fakeOperationRepo{operation: operation}
	local := &fakeLocalOps{
		found: true,
		record: postgres.LocalOperation{
			UUID: "offer-1", OfferType: "sell", Coin: "CLASICA",
			State: "applied", Receive: 10.6,
		},
	}
	fiat := &fakeOperationFiat{}
	reconciler := &operationReconciler{
		reader: &fakeOfferReader{offer: qvapay.Offer{Status: "paid"}},
		repo:   repo, localOps: local, fiat: fiat,
		now: func() time.Time { return time.Unix(1_700_000_000, 0) },
	}
	reconciler.reconcileOne(context.Background(), "op-1", "offer-1", "", string(core.StateConfirmed))
	if local.state != "paid" || local.calls != 1 || fiat.debits != 1 {
		t.Fatalf("local = %+v fiat = %+v", local, fiat)
	}
	if repo.operation.State != core.StateConfirmed {
		t.Fatalf("no debía transicionar el core: %s", repo.operation.State)
	}
}

func TestReconcilerUsaImporteDeLaOrdenPorRango(t *testing.T) {
	operation := reservedOperation(t)
	operation, _ = operation.Transition(core.StateSubmitted, 3000)
	operation, _ = operation.Transition(core.StateConfirmed, 4000)
	repo := &fakeOperationRepo{operation: operation}
	local := &fakeLocalOps{
		found: true,
		record: postgres.LocalOperation{
			UUID: "offer-1", OfferType: "sell", Coin: "CLASICA",
			State: "applied", Receive: 99.99, OrderUUID: "order-1",
		},
	}
	fiat := &fakeOperationFiat{}
	offer := qvapay.Offer{
		UUID: "offer-1", Status: "open", Type: "sell", OfferKind: "flexible",
		Orders: []qvapay.OfferOrder{{
			UUID: "order-1", Status: "completed",
			Receive: decimal.MustParse("3.25"),
		}},
	}
	reconciler := &operationReconciler{
		reader: &fakeOfferReader{offer: offer},
		repo:   repo, localOps: local, fiat: fiat,
		now: func() time.Time { return time.Unix(1_700_000_000, 0) },
	}
	reconciler.reconcileOne(context.Background(), "op-1", "offer-1", "order-1", string(core.StateConfirmed))
	if fiat.debits != 1 || fiat.lastKey != "order-1" || fiat.lastAmount != 3.25 {
		t.Fatalf("fiat = %+v", fiat)
	}
	if local.state != "completed" {
		t.Fatalf("local.state = %q", local.state)
	}
}

func TestSizePayloadAmountRejectsFixedBelowMarketMinimum(t *testing.T) {
	config := core.Config{
		Markets: map[string]core.Market{
			"CLASICA": {Code: "CLASICA", Active: true, PurchaseMinQusd: decimal.MustParse("1")},
		},
	}
	payload := hunterPayload{
		OfferUUID: "offer-min", Coin: "CLASICA", Side: "buy", Decision: "auto_buy",
		Amount: "0.5", Receive: "1", Rate: "2",
	}
	amount, _, sized, reason := sizePayloadAmount(payload, config, core.Usage{}, decimal.MustParse("2"))
	if !sized || amount.Sign() != 0 {
		t.Fatalf("amount=%s sized=%v, se esperaba bloqueo por mínimo", amount.Compact(), sized)
	}
	if !strings.Contains(reason, "mínimo") {
		t.Fatalf("reason = %q, se esperaba mención al mínimo", reason)
	}
}

func TestAutoTraderNoReaplicaUnaOperacionYaEnviada(t *testing.T) {
	operation, _ := reservedOperation(t).Transition(core.StateSubmitted, 3000)
	repo := &fakeOperationRepo{operation: operation}
	executor := &fakeExecutor{order: "order-1"}
	trader := &autoTrader{executor: executor}
	state, err := trader.Execute(context.Background(), repo, "op-1", "offer-1", decimal.MustParse("10"), true, "sell")
	if err != nil {
		t.Fatal(err)
	}
	if state != core.StateUncertain {
		t.Fatalf("state = %s, quiero uncertain", state)
	}
	if executor.calls != 0 {
		t.Fatalf("no debía reaplicar, llamadas = %d", executor.calls)
	}
}

func TestSizePayloadAmountUsesExactOfferReceive(t *testing.T) {
	config := core.Config{
		Limits: riskpolicy.Limits{
			MaxQusdPerOperation:       decimal.MustParse("100"),
			MaxConcurrentQusdExposure: decimal.MustParse("1000"),
			MaxDailyAppliedQusd:       decimal.MustParse("1000"),
		},
		Markets: map[string]core.Market{
			"CLASICA": {Code: "CLASICA", Active: true, PurchaseMaxQusd: decimal.MustParse("100")},
		},
		Fiat: map[string]decimal.Value{"CLASICA": decimal.MustParse("1000")},
	}
	payload := hunterPayload{
		OfferUUID: "offer-exact", Coin: "CLASICA", Side: "buy", Decision: "auto_buy",
		Amount: "3", Receive: "10", Rate: "3.33333333",
		OfferKind: "flexible", Available: "3", OrderMin: "1", OrderMax: "3",
	}
	amount, receive, sized, reason := sizePayloadAmount(payload, config, core.Usage{}, decimal.MustParse("3.33333333"))
	if !sized || amount.Cmp(decimal.MustParse("3")) != 0 || receive.Cmp(decimal.MustParse("10")) != 0 {
		t.Fatalf("amount=%s receive=%s sized=%v reason=%q", amount.Compact(), receive.Compact(), sized, reason)
	}
}
