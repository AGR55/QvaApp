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

type priceAlertTestEnv struct {
	runtime *telegramRuntime

	mu         sync.Mutex
	hunting    []map[string]any
	offerEdits []priceAlertOfferEdit
	telegram   []map[string]any
}

type priceAlertOfferEdit struct {
	Path string
	Body map[string]any
}

func newPriceAlertTestRuntime(t *testing.T) *priceAlertTestEnv {
	t.Helper()
	env := &priceAlertTestEnv{}
	edgeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/session":
			writeTestJSON(w, map[string]any{"data": map[string]any{"csrfToken": "csrf"}})
		case r.URL.Path == "/api/config":
			writeTestJSON(w, map[string]any{"data": map[string]any{
				"hunting": map[string]any{"buyRunning": true, "sellRunning": true},
				"markets": []any{map[string]any{
					"code": "CLASICA", "label": "Clásica", "currency": "USD",
					"active": true, "huntBuyEnabled": true, "huntSellEnabled": true,
					"buyMaxRate": 1.15, "sellMinRate": 0.95, "fiatBalance": 100.0,
					"purchaseMaxQusd": 50.0, "purchaseMinQusd": 1.0,
					"sellFeePercent": 0.0, "outgoingTransferFee": 0.0,
				}},
			}})
		case r.URL.Path == "/api/dashboard":
			writeTestJSON(w, map[string]any{"data": map[string]any{
				"averages": map[string]any{},
				"market": map[string]any{"CLASICA": map[string]any{
					"offers": []any{
						map[string]any{"type": "buy", "rate": 1.00, "status": "open"},
						map[string]any{"type": "buy", "rate": 1.00, "status": "open"},
						map[string]any{"type": "sell", "rate": 1.10, "status": "open"},
						map[string]any{"type": "sell", "rate": 1.10, "status": "open"},
					},
				}},
				"ownOffers": []any{
					map[string]any{
						"uuid": "offer-buy", "type": "buy", "coin": "CLASICA",
						"amount": 50.0, "receive": 60.0, "rate": 1.20, "status": "open",
						"availableAmount": 50.0, "reservedAmount": 0.0,
						"offerKind": "fixed", "orderMin": 0.0, "orderMax": 0.0,
					},
					map[string]any{
						"uuid": "offer-sell", "type": "sell", "coin": "CLASICA",
						"amount": 100.0, "receive": 108.0, "rate": 1.08, "status": "open",
						"availableAmount": 40.0, "reservedAmount": 0.0,
						"offerKind": "flexible", "orderMin": 5.0, "orderMax": 20.0,
					},
				},
			}})
		case r.URL.Path == "/api/hunting" && r.Method == http.MethodPut:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			env.mu.Lock()
			env.hunting = append(env.hunting, body)
			env.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case strings.HasPrefix(r.URL.Path, "/api/offers/") && r.Method == http.MethodPut:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			env.mu.Lock()
			env.offerEdits = append(env.offerEdits, priceAlertOfferEdit{Path: r.URL.Path, Body: body})
			env.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(edgeServer.Close)
	telegramServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		env.mu.Lock()
		env.telegram = append(env.telegram, body)
		env.mu.Unlock()
		writeTestJSON(w, map[string]any{"ok": true, "result": map[string]any{}})
	}))
	t.Cleanup(telegramServer.Close)
	env.runtime = &telegramRuntime{
		edge:        newEdgeClient(edgeServer.URL, "https://panel.example", "secret"),
		client:      notifier.NewClient("token", telegramServer.URL),
		adminChatID: 123,
		logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		alertDefaults: priceAlertSettings{
			Enabled: true, Percent: 3,
			Cooldown: defaultPriceAlertCooldown, Interval: defaultPriceAlertInterval,
		},
	}
	env.runtime.priceAlertReady = true
	env.runtime.priceAlertConfig = env.runtime.configuredPriceAlertDefaults()
	return env
}

func (env *priceAlertTestEnv) telegramCount() int {
	env.mu.Lock()
	defer env.mu.Unlock()
	return len(env.telegram)
}

func TestPriceAlertCheckSendsHuntingAndOwnOfferAlerts(t *testing.T) {
	env := newPriceAlertTestRuntime(t)
	ctx := context.Background()
	if sent := env.runtime.checkPriceAlerts(ctx); sent != 4 {
		t.Fatalf("avisos enviados = %d, quiero 4", sent)
	}
	texts := make([]string, 0, 4)
	env.mu.Lock()
	for _, body := range env.telegram {
		texts = append(texts, asString(body["text"]))
	}
	env.mu.Unlock()
	joined := strings.Join(texts, "\n")
	for _, fragment := range []string{
		"Cacería compra", "Cacería venta", "Oferta propia compra", "Oferta propia venta",
		"Desvío:", "Ajusta a la mediana", "Mediana de venta", "Mediana de compra",
	} {
		if !strings.Contains(joined, fragment) {
			t.Fatalf("faltó %q en los avisos:\n%s", fragment, joined)
		}
	}
	if sent := env.runtime.checkPriceAlerts(ctx); sent != 0 {
		t.Fatalf("el segundo chequeo no debía repetir avisos: %d", sent)
	}
}

func TestPriceAlertAutoCorrectsHuntingToOppositeMedian(t *testing.T) {
	env := newPriceAlertTestRuntime(t)
	reply, _ := env.runtime.autoCorrectHunting(context.Background(), "CLASICA", "buy")
	if !strings.Contains(reply, "ajustado a la mediana 1.1") {
		t.Fatalf("respuesta inesperada: %q", reply)
	}
	env.mu.Lock()
	defer env.mu.Unlock()
	if len(env.hunting) != 1 {
		t.Fatalf("actualizaciones = %d", len(env.hunting))
	}
	market := asMap(env.hunting[0]["market"])
	if asFloat(market["buyMaxRate"]) != 1.10 {
		t.Fatalf("buyMaxRate = %v", market["buyMaxRate"])
	}
}

func TestPriceAlertAutoCorrectsFixedOffer(t *testing.T) {
	env := newPriceAlertTestRuntime(t)
	reply, _ := env.runtime.autoCorrectOwnOffer(context.Background(), "offer-buy")
	if !strings.Contains(reply, "corregida") {
		t.Fatalf("respuesta inesperada: %q", reply)
	}
	env.mu.Lock()
	defer env.mu.Unlock()
	if len(env.offerEdits) != 1 {
		t.Fatalf("ediciones = %d", len(env.offerEdits))
	}
	edit := env.offerEdits[0]
	if edit.Path != "/api/offers/offer-buy" {
		t.Fatalf("path = %s", edit.Path)
	}
	if asFloat(edit.Body["amount"]) != 50 || asFloat(edit.Body["receive"]) != 55 {
		t.Fatalf("body = %#v", edit.Body)
	}
	if _, ok := edit.Body["available_amount"]; ok {
		t.Fatalf("una oferta fija no debe enviar available_amount: %#v", edit.Body)
	}
}

func TestPriceAlertAutoCorrectsFlexibleOfferUsesAvailableAmount(t *testing.T) {
	env := newPriceAlertTestRuntime(t)
	reply, _ := env.runtime.autoCorrectOwnOffer(context.Background(), "offer-sell")
	if !strings.Contains(reply, "corregida") {
		t.Fatalf("respuesta inesperada: %q", reply)
	}
	env.mu.Lock()
	defer env.mu.Unlock()
	if len(env.offerEdits) != 1 {
		t.Fatalf("ediciones = %d", len(env.offerEdits))
	}
	body := env.offerEdits[0].Body
	if asFloat(body["available_amount"]) != 40 || asFloat(body["receive"]) != 40 {
		t.Fatalf("body = %#v", body)
	}
	if _, ok := body["amount"]; ok {
		t.Fatalf("una oferta flexible no debe enviar amount: %#v", body)
	}
}

func TestPriceAlertManualRateEditsOffer(t *testing.T) {
	env := newPriceAlertTestRuntime(t)
	ctx := context.Background()
	if _, handled := env.runtime.handle(ctx, notifier.Update{
		ChatID: 123, MessageID: 77, CallbackData: "price:ask:offer:offer-buy",
	}); !handled {
		t.Fatal("no se abrió la edición manual")
	}
	reply, handled := env.runtime.handle(ctx, notifier.Update{ChatID: 123, Text: "1,25"})
	if !handled || !strings.Contains(reply, "actualizada a tasa 1.25") {
		t.Fatalf("reply=%q handled=%v", reply, handled)
	}
	env.mu.Lock()
	defer env.mu.Unlock()
	if len(env.offerEdits) != 1 {
		t.Fatalf("ediciones = %d", len(env.offerEdits))
	}
	body := env.offerEdits[0].Body
	if asFloat(body["amount"]) != 50 || asFloat(body["receive"]) != 62.5 {
		t.Fatalf("body = %#v", body)
	}
}

func TestPriceAlertSettingsCommandPersistsInMemory(t *testing.T) {
	env := newPriceAlertTestRuntime(t)
	text, _ := env.runtime.alertsCommand(context.Background(), []string{"5"})
	if !strings.Contains(text, "Umbral: 5.0 %") {
		t.Fatalf("texto = %q", text)
	}
	if settings := env.runtime.priceAlertSettingsSnapshot(); settings.Percent != 5 {
		t.Fatalf("percent = %v", settings.Percent)
	}
	text, _ = env.runtime.alertsCommand(context.Background(), []string{"off"})
	if !strings.Contains(text, "Estado: pausados") {
		t.Fatalf("texto = %q", text)
	}
	if sent := env.runtime.checkPriceAlerts(context.Background()); sent != 0 {
		t.Fatalf("con avisos pausados no se envía nada: %d", sent)
	}
}

func TestPriceAlertFiatRoundingForCup(t *testing.T) {
	total, err := fiatTotalForRate(10, 1100.5, "buy", "CUP")
	if err != nil || total != 11000 {
		t.Fatalf("buy CUP total = %v err=%v", total, err)
	}
	total, err = fiatTotalForRate(10, 1100.5, "sell", "CUP")
	if err != nil || total != 11010 {
		t.Fatalf("sell CUP total = %v err=%v", total, err)
	}
	total, err = fiatTotalForRate(10, 1.105, "buy", "USD")
	if err != nil || total != 11.05 {
		t.Fatalf("USD total = %v err=%v", total, err)
	}
}
