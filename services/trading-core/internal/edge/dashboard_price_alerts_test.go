package edge

import (
	"context"
	"testing"

	"github.com/AGR55/QvaApp/services/trading-core/internal/runtimeconfig"
)

func TestDashboardPriceAlertsUsesSameSideLiveMedian(t *testing.T) {
	markets := []runtimeconfig.Market{{
		Code: "CLASICA", Label: "Clásica", Currency: "USD", Active: true,
		BuyMaxRate: 1.06, SellMinRate: 0.95,
	}}
	market := map[string]any{"CLASICA": map[string]any{"offers": []any{
		map[string]any{"type": "buy", "rate": 1.00, "status": "open"},
		map[string]any{"type": "buy", "rate": 1.00, "status": "open"},
		map[string]any{"type": "sell", "rate": 1.10, "status": "open"},
		map[string]any{"type": "sell", "rate": 1.10, "status": "open"},
	}}}
	api := &DashboardAPI{}
	summary := api.priceAlerts(context.Background(), markets, market, map[string]any{})
	if !summary.Enabled || summary.Percent != 3 {
		t.Fatalf("configuración = %+v", summary)
	}
	if len(summary.Items) != 2 {
		t.Fatalf("items = %d", len(summary.Items))
	}
	buy, sell := summary.Items[0], summary.Items[1]
	if buy.Side != "buy" || buy.Reference != 1.00 || buy.Status != "red" || buy.Count != 2 {
		t.Fatalf("buy = %+v", buy)
	}
	if sell.Side != "sell" || sell.Reference != 1.10 || sell.Status != "red" || sell.Count != 2 {
		t.Fatalf("sell = %+v", sell)
	}
}

func TestDashboardPriceAlertsPrefiereMedianasOficialesCompletas(t *testing.T) {
	markets := []runtimeconfig.Market{{
		Code: "CLASICA", Label: "Clásica", Currency: "USD", Active: true,
		BuyMaxRate: 1.06, SellMinRate: 0.95,
	}}
	market := map[string]any{"CLASICA": map[string]any{"offers": []any{
		map[string]any{"type": "buy", "rate": 1.00, "status": "open"},
		map[string]any{"type": "sell", "rate": 1.10, "status": "open"},
	}}}
	averages := map[string]any{"CLASICA": map[string]any{
		"medianBuy": 1.02, "medianSell": 1.08,
		"countBuy": 79.0, "countSell": 363.0,
	}}
	api := &DashboardAPI{}
	summary := api.priceAlerts(context.Background(), markets, market, averages)
	buy, sell := summary.Items[0], summary.Items[1]
	if buy.Reference != 1.02 || buy.Count != 79 {
		t.Fatalf("buy = %+v", buy)
	}
	if sell.Reference != 1.08 || sell.Count != 363 {
		t.Fatalf("sell = %+v", sell)
	}
}

func TestDashboardPriceAlertsFallsBackToAveragesAndSettings(t *testing.T) {
	markets := []runtimeconfig.Market{{
		Code: "CLASICA", Label: "Clásica", Currency: "USD", Active: true,
		BuyMaxRate: 1.02, SellMinRate: 1.08,
	}}
	averages := map[string]any{"CLASICA": map[string]any{
		"medianBuy": 1.00, "medianSell": 1.05,
		"countBuy": 10.0, "countSell": 12.0,
	}}
	api := &DashboardAPI{Settings: fakeSettings{
		"notifier.price_alerts": []byte(`{"enabled":false,"percent":5}`),
	}}
	summary := api.priceAlerts(context.Background(), markets, map[string]any{}, averages)
	if summary.Enabled || summary.Percent != 5 {
		t.Fatalf("configuración = %+v", summary)
	}
	if len(summary.Items) != 2 {
		t.Fatalf("items = %d", len(summary.Items))
	}
	buy, sell := summary.Items[0], summary.Items[1]
	if buy.Count != 10 || buy.Status != "green" {
		t.Fatalf("buy = %+v", buy)
	}
	if sell.Count != 12 || sell.Status != "green" {
		t.Fatalf("sell = %+v", sell)
	}
}
