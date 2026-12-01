package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/AGR55/QvaApp/services/trading-core/internal/notifier"
)

func fiatTestMarkets() []any {
	return []any{
		map[string]any{
			"code": "ETECSA", "label": "ETECSA", "currency": "CUP",
			"active": true, "huntBuyEnabled": true, "huntSellEnabled": true,
			"buyMaxRate": 1100.0, "sellMinRate": 1180.0, "fiatBalance": 100.0,
			"purchaseMaxQusd": 200.0, "sellFeePercent": 0.0,
		},
		map[string]any{
			"code": "BANDECPREPAGO", "label": "Tropical", "currency": "USD",
			"active": true, "huntBuyEnabled": true, "huntSellEnabled": true,
			"buyMaxRate": 1.07, "sellMinRate": 1.12, "fiatBalance": 100.0,
			"purchaseMaxQusd": 100.0, "sellFeePercent": 0.0,
		},
		map[string]any{
			"code": "BANK_CUP", "label": "CUP", "currency": "CUP",
			"active": true, "huntBuyEnabled": true, "huntSellEnabled": true,
			"buyMaxRate": 1100.0, "sellMinRate": 1180.0, "fiatBalance": 100.0,
			"purchaseMaxQusd": 200.0, "sellFeePercent": 0.0,
		},
		map[string]any{
			"code": "CLASICA", "label": "Clásica", "currency": "USD",
			"active": true, "huntBuyEnabled": true, "huntSellEnabled": true,
			"buyMaxRate": 1.07, "sellMinRate": 1.12, "fiatBalance": 100.0,
			"purchaseMaxQusd": 100.0, "sellFeePercent": 0.0,
		},
	}
}

func TestFiatCommandResolvesNameAndKeepsAtomicAdjustment(t *testing.T) {
	var mu sync.Mutex
	var adjustments []map[string]any
	var configWrites []map[string]any
	edgeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session":
			writeTestJSON(w, map[string]any{"data": map[string]any{"csrfToken": "csrf"}})
		case "/api/fiat-adjust":
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			adjustments = append(adjustments, body)
			mu.Unlock()
			currency := "CUP"
			if body["coin"] == "BANDECPREPAGO" || body["coin"] == "CLASICA" {
				currency = "USD"
			}
			before, after := 100.0, 400.0
			if delta := asFloat(body["delta"]); delta < 0 {
				before, after = 400.0, 100.0
			}
			writeTestJSON(w, map[string]any{"data": map[string]any{
				"coin": body["coin"], "currency": currency,
				"before": before, "after": after, "delta": body["delta"], "applied": true,
			}})
		case "/api/config":
			if r.Method == http.MethodPut {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				configWrites = append(configWrites, body)
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
				return
			}
			writeTestJSON(w, map[string]any{"version": 1, "data": map[string]any{
				"hunting": map[string]any{"buyRunning": true, "sellRunning": true},
				"markets": fiatTestMarkets(),
			}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(edgeServer.Close)
	runtime := &telegramRuntime{
		edge:        newEdgeClient(edgeServer.URL, "https://panel.example", "secret"),
		adminChatID: 123,
		logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	ctx := context.Background()

	reply, _ := runtime.dispatch(ctx, notifier.Command{Name: "/fiat", Args: []string{"tropical", "+300"}})
	if !strings.Contains(reply, "Tropical") || !strings.Contains(reply, "+300.00 USD") ||
		!strings.Contains(reply, "Antes: 100.00 USD") || !strings.Contains(reply, "Ahora: 400.00 USD") {
		t.Fatalf("respuesta = %q", reply)
	}
	mu.Lock()
	if len(adjustments) != 1 {
		t.Fatalf("ajustes = %d", len(adjustments))
	}
	adjustment := adjustments[0]
	mu.Unlock()
	if adjustment["coin"] != "BANDECPREPAGO" || adjustment["delta"] != float64(300) ||
		strings.TrimSpace(asString(adjustment["idempotencyKey"])) == "" ||
		!strings.Contains(asString(adjustment["reason"]), "Tropical") {
		t.Fatalf("ajuste = %#v", adjustment)
	}
	if len(configWrites) != 0 {
		t.Fatalf("el ajuste relativo no debe reescribir toda la configuración: %d", len(configWrites))
	}

	reply, _ = runtime.dispatch(ctx, notifier.Command{Name: "/fiat", Args: []string{"tropical", "-300"}})
	if !strings.Contains(reply, "-300.00 USD") || !strings.Contains(reply, "Ahora: 100.00 USD") {
		t.Fatalf("respuesta negativa = %q", reply)
	}

	reply, _ = runtime.dispatch(ctx, notifier.Command{Name: "/fiat", Args: []string{"clasica", "+10"}})
	if !strings.Contains(reply, "Clásica") || !strings.Contains(reply, "+10.00 USD") {
		t.Fatalf("respuesta con tilde = %q", reply)
	}
	mu.Lock()
	if len(adjustments) != 3 || adjustments[2]["coin"] != "CLASICA" {
		t.Fatalf("ajustes = %#v", adjustments)
	}
	mu.Unlock()

	reply, _ = runtime.dispatch(ctx, notifier.Command{Name: "/fiat", Args: []string{"cup", "500"}})
	if !strings.Contains(reply, "BANK_CUP") || !strings.Contains(reply, "500.00") {
		t.Fatalf("respuesta absoluta = %q", reply)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(configWrites) != 1 {
		t.Fatalf("escrituras de configuración = %d", len(configWrites))
	}
	if configWrites[0]["expectedVersion"] != float64(1) {
		t.Fatalf("expectedVersion = %#v", configWrites[0]["expectedVersion"])
	}
	market := findMarket(asMap(configWrites[0]["config"]), "BANK_CUP")
	if market["fiatBalance"] != float64(500) {
		t.Fatalf("saldo absoluto = %#v", market)
	}
}

func TestFiatCommandRejectsZeroAdjustment(t *testing.T) {
	runtime := &telegramRuntime{adminChatID: 123, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	reply, _ := runtime.dispatch(context.Background(), notifier.Command{Name: "/fiat", Args: []string{"ETECSA", "+0"}})
	if !strings.Contains(reply, "distinto de cero") {
		t.Fatalf("respuesta = %q", reply)
	}
}
