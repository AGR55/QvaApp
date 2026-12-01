package main

import (
	"context"
	"testing"
	"time"

	"github.com/AGR55/QvaApp/services/shared/decimal"
	"github.com/AGR55/QvaApp/services/trading-core/internal/core"
	"github.com/AGR55/QvaApp/services/trading-core/internal/domain/riskpolicy"
	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/postgres"
	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/qvapay"
)

type fakePartnerFiat map[string]decimal.Value

func (fiat fakePartnerFiat) PartnerFiat(coin string) decimal.Value {
	return fiat[coin]
}

func TestCombinedFiatUsesOnlyCachedPartnerAndSizesWithIt(t *testing.T) {
	config := core.Config{
		Limits: riskpolicy.Limits{
			MaxQusdPerOperation:       decimal.MustParse("500"),
			MaxConcurrentQusdExposure: decimal.MustParse("1000"),
			MaxDailyAppliedQusd:       decimal.MustParse("1000"),
		},
		Markets: map[string]core.Market{
			"CLASICA": {
				Code: "CLASICA", Active: true,
				PurchaseMaxQusd: decimal.MustParse("1000"),
			},
		},
		Fiat: map[string]decimal.Value{"CLASICA": decimal.MustParse("100")},
	}
	consumer := &hunterConsumer{partnerFiat: fakePartnerFiat{
		"CLASICA": decimal.MustParse("50"),
	}}
	combined := consumer.withPartnerFiat(config, "CLASICA")
	if combined.Fiat["CLASICA"].Cmp(decimal.MustParse("150")) != 0 {
		t.Fatalf("fiat combinado = %s", combined.Fiat["CLASICA"].Format(2))
	}
	if config.Fiat["CLASICA"].Cmp(decimal.MustParse("100")) != 0 {
		t.Fatalf("el snapshot compartido se contaminó: %s", config.Fiat["CLASICA"].Format(2))
	}
	payload := hunterPayload{
		OfferUUID: "offer-1", Coin: "CLASICA", Side: "buy", Decision: "auto_buy",
		Amount: "100", Receive: "133", Rate: "1.33",
		OfferKind: "flexible", Available: "100", OrderMin: "5", OrderMax: "100",
	}
	amount, receive, sized, _ := sizePayloadAmount(payload, combined, core.Usage{}, decimal.MustParse("1.33"))
	if !sized || amount.Cmp(decimal.MustParse("100")) != 0 || receive.Cmp(decimal.MustParse("133")) != 0 {
		t.Fatalf("amount=%s receive=%s sized=%v", amount.Compact(), receive.Compact(), sized)
	}

	consumer.partnerFiat = fakePartnerFiat{}
	withoutPartner := consumer.withPartnerFiat(config, "CLASICA")
	amount, _, _, _ = sizePayloadAmount(payload, withoutPartner, core.Usage{}, decimal.MustParse("1.33"))
	if amount.Cmp(decimal.MustParse("75.18")) != 0 {
		t.Fatalf("sin partner amount=%s", amount.Compact())
	}
}

func TestFiatPublishSnapshotIsStable(t *testing.T) {
	balances := map[string]decimal.Value{
		"BANK_CUP": decimal.MustParse("10"),
		"ETECSA":   decimal.MustParse("20"),
	}
	first := fiatPublishSnapshot(balances)
	second := fiatPublishSnapshot(map[string]decimal.Value{
		"ETECSA": decimal.MustParse("20"), "BANK_CUP": decimal.MustParse("10"),
	})
	if first != second || first != "BANK_CUP=10.00000000;ETECSA=20.00000000;" {
		t.Fatalf("snapshot = %q / %q", first, second)
	}
}

type fakeFiatCoverer struct {
	calls       int
	operationID string
	coin        string
	missing     decimal.Value
}

func (coverer *fakeFiatCoverer) Cover(
	_ context.Context, operationID, coin string, missing decimal.Value, _ string,
) {
	coverer.calls++
	coverer.operationID, coverer.coin, coverer.missing = operationID, coin, missing
}

func TestReconcilerEnqueuesCoverageWhenOwnFiatGoesNegative(t *testing.T) {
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
	fiat := &fakeOperationFiat{after: -25}
	coverer := &fakeFiatCoverer{}
	refreshes := 0
	usageRefreshes := 0
	reconciler := &operationReconciler{
		reader: &fakeOfferReader{offer: qvapay.Offer{Status: "paid"}},
		repo:   repo, localOps: local, fiat: fiat, coverage: coverer,
		runtimeRefresh: func() { refreshes++ },
		usageRefresh:   func() { usageRefreshes++ },
		now:            func() time.Time { return time.Unix(1_700_000_000, 0) },
	}
	reconciler.reconcileOne(context.Background(), "op-1", "offer-1", "", string(core.StateConfirmed))
	if coverer.calls != 1 || coverer.operationID != "offer-1" ||
		coverer.coin != "CLASICA" || coverer.missing.Cmp(decimal.MustParse("25")) != 0 {
		t.Fatalf("cobertura = %+v", coverer)
	}
	if local.state != "paid" || fiat.debits != 1 {
		t.Fatalf("local=%+v fiat=%+v", local, fiat)
	}
	if refreshes != 1 || usageRefreshes != 1 {
		t.Fatalf("refrescos runtime=%d uso=%d", refreshes, usageRefreshes)
	}
}

func TestReconcilerIgnoresFloatingResidueForCoverage(t *testing.T) {
	operation := reservedOperation(t)
	operation, _ = operation.Transition(core.StateSubmitted, 3000)
	operation, _ = operation.Transition(core.StateConfirmed, 4000)
	repo := &fakeOperationRepo{operation: operation}
	local := &fakeLocalOps{
		found: true,
		record: postgres.LocalOperation{
			UUID: "offer-residue", OfferType: "sell", Coin: "CLASICA",
			State: "applied", Receive: 10.6,
		},
	}
	fiat := &fakeOperationFiat{after: -1e-13}
	coverer := &fakeFiatCoverer{}
	reconciler := &operationReconciler{
		reader: &fakeOfferReader{offer: qvapay.Offer{Status: "paid"}},
		repo:   repo, localOps: local, fiat: fiat, coverage: coverer,
		now: func() time.Time { return time.Unix(1_700_000_000, 0) },
	}
	reconciler.reconcileOne(context.Background(), "op-residue", "offer-residue", "", string(core.StateConfirmed))
	if coverer.calls != 0 {
		t.Fatalf("un residuo de coma flotante no debe generar cobertura: %+v", coverer)
	}
}
