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
	"time"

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
						"amount": 100.0, "receive": 120.0, "rate": 1.20, "status": "open",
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

func TestPriceAlertCheckSendsOneConsolidatedMessage(t *testing.T) {
	env := newPriceAlertTestRuntime(t)
	ctx := context.Background()
	sent, affected := env.runtime.checkPriceAlerts(ctx, false)
	if sent != 1 || affected != 4 {
		t.Fatalf("enviados=%d afectados=%d, quiero 1/4", sent, affected)
	}
	env.mu.Lock()
	if len(env.telegram) != 1 {
		t.Fatalf("mensajes Telegram = %d, quiero 1", len(env.telegram))
	}
	message := env.telegram[0]
	env.mu.Unlock()
	text := asString(message["text"])
	for _, fragment := range []string{
		"Desvíos de precio · 4 afectado(s)", "🎯 Cacerías", "💼 Ofertas propias",
		"Clásica compra", "Clásica venta", "disp. 40.00",
	} {
		if !strings.Contains(text, fragment) {
			t.Fatalf("faltó %q en el aviso:\n%s", fragment, text)
		}
	}
	markup := asMap(message["reply_markup"])
	rows := asList(markup["inline_keyboard"])
	if len(rows) != 6 {
		t.Fatalf("filas de botones = %d, quiero 6: %#v", len(rows), rows)
	}
	callbacks := make([]string, 0, 8)
	for _, row := range rows {
		for _, button := range asList(row) {
			callbacks = append(callbacks, asString(asMap(button)["callback_data"]))
		}
	}
	joined := strings.Join(callbacks, " ")
	for _, fragment := range []string{
		"price:auto:hunt:CLASICA:buy", "price:auto:hunt:CLASICA:sell",
		"price:ask:hunt:CLASICA:buy", "price:ask:hunt:CLASICA:sell",
		"price:auto:offer:offer-buy", "price:auto:offer:offer-sell",
		"price:mute:all",
	} {
		if !strings.Contains(joined, fragment) {
			t.Fatalf("faltó el botón %q: %s", fragment, joined)
		}
	}
	if sent, affected := env.runtime.checkPriceAlerts(ctx, false); sent != 0 || affected != 4 {
		t.Fatalf("el segundo chequeo no debía enviar: enviados=%d afectados=%d", sent, affected)
	}
	_, _ = env.runtime.updatePriceAlertSettings(ctx, func(settings *priceAlertSettings) {
		settings.LastAlertAt = time.Now().Add(-61 * time.Minute)
	})
	if sent, affected := env.runtime.checkPriceAlerts(ctx, false); sent != 1 || affected != 4 {
		t.Fatalf("tras una hora debía enviar: enviados=%d afectados=%d", sent, affected)
	}
}

func TestPriceAlertForceCheckBypassesFrequency(t *testing.T) {
	env := newPriceAlertTestRuntime(t)
	ctx := context.Background()
	if sent, _ := env.runtime.checkPriceAlerts(ctx, false); sent != 1 {
		t.Fatal("el primer aviso debía enviarse")
	}
	if sent, _ := env.runtime.checkPriceAlerts(ctx, false); sent != 0 {
		t.Fatal("el segundo aviso no debía enviarse")
	}
	if sent, affected := env.runtime.checkPriceAlerts(ctx, true); sent != 1 || affected != 4 {
		t.Fatalf("la revisión manual debía enviar: enviados=%d afectados=%d", sent, affected)
	}
}

func TestPriceAlertAutoCorrectsHuntingToSameSideMedian(t *testing.T) {
	env := newPriceAlertTestRuntime(t)
	reply, _ := env.runtime.autoCorrectHunting(context.Background(), "CLASICA", "buy")
	if !strings.Contains(reply, "ajustado a la mediana 1 ") {
		t.Fatalf("respuesta inesperada: %q", reply)
	}
	env.mu.Lock()
	defer env.mu.Unlock()
	if len(env.hunting) != 1 {
		t.Fatalf("actualizaciones = %d", len(env.hunting))
	}
	market := asMap(env.hunting[0]["market"])
	if asFloat(market["buyMaxRate"]) != 1.00 {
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
	if asFloat(edit.Body["amount"]) != 50 || asFloat(edit.Body["receive"]) != 50 {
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
	if asFloat(body["available_amount"]) != 40 || asFloat(body["receive"]) != 44 {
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
	if sent, _ := env.runtime.checkPriceAlerts(context.Background(), false); sent != 0 {
		t.Fatalf("con avisos pausados no se envía nada: %d", sent)
	}
	if !strings.Contains(text, "Aviso consolidado: máximo 1 cada 60 min") {
		t.Fatalf("texto sin frecuencia consolidada: %q", text)
	}
}

func TestDashboardTextShowsDeviationReferences(t *testing.T) {
	runtime, _, _ := newRateTestRuntime(t)
	text, _ := runtime.dashboardText(context.Background())
	for _, fragment := range []string{
		"📉 Desvíos vs mediana", "compra", "venta", "🟢", "+0.9%",
	} {
		if !strings.Contains(text, fragment) {
			t.Fatalf("faltó %q en el panel:\n%s", fragment, text)
		}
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
