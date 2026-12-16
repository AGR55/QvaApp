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
)

func newHandoffNotifierRuntime(t *testing.T, status string, detail string) (*telegramRuntime, *[]map[string]any) {
	t.Helper()
	var mu sync.Mutex
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session":
			writeTestJSON(w, map[string]any{"data": map[string]any{"csrfToken": "csrf-handoff"}})
		case "/api/handoffs":
			if r.Method != http.MethodPost || r.Header.Get("X-CSRF-Token") != "csrf-handoff" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			bodies = append(bodies, body)
			mu.Unlock()
			writeTestJSON(w, map[string]any{"data": map[string]any{
				"offerUuid": body["offerUuid"], "status": status,
				"error": detail, "message": "Oferta pasada a Magda",
			}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	runtime := &telegramRuntime{
		edge:   newEdgeClient(server.URL, "https://panel.example", "secret"),
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	return runtime, &bodies
}

func TestTelegramHandoffCallbackConfirmsPending(t *testing.T) {
	runtime, bodies := newHandoffNotifierRuntime(t, "pending", "")
	reply, keyboard := runtime.handleCallback(context.Background(), "123",
		"handoff:offer-1:fiat_insufficient", 10)
	if !strings.Contains(reply, "Oferta pasada a Magda") {
		t.Fatalf("reply = %q", reply)
	}
	if len(keyboard) != 0 {
		t.Fatalf("el botón debía retirarse tras confirmar: %#v", keyboard)
	}
	if len(*bodies) != 1 || (*bodies)[0]["offerUuid"] != "offer-1" ||
		(*bodies)[0]["reason"] != "fiat_insufficient" {
		t.Fatalf("bodies = %#v", *bodies)
	}
	text, _ := runtime.handleCallback(context.Background(), "123", "handoff:offer-1:fiat_insufficient", 10)
	if !strings.Contains(text, "Oferta pasada a Magda") {
		t.Fatalf("segunda respuesta = %q", text)
	}
}

func TestTelegramHandoffCallbackWarnsFailedAndAllowsReconsider(t *testing.T) {
	runtime, _ := newHandoffNotifierRuntime(t, "failed", "La oferta ya no está abierta")
	reply, keyboard := runtime.handleCallback(context.Background(), "123",
		"handoff:offer-2:limit_exceeded", 10)
	if !strings.Contains(reply, "Magda no pudo aplicar") ||
		!strings.Contains(reply, "reconsiderarla") {
		t.Fatalf("reply = %q", reply)
	}
	if len(keyboard) != 0 {
		t.Fatalf("teclado inesperado: %#v", keyboard)
	}
}

func TestTelegramHandoffCallbackRejectsInvalidData(t *testing.T) {
	runtime := &telegramRuntime{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for _, data := range []string{"handoff:", "handoff:offer-1", "handoff:offer-1:otro", "handoff:/x:manual"} {
		if uuid, reason, ok := parseHandoffCallback(data); ok {
			t.Fatalf("callback %q aceptado: %s %s", data, uuid, reason)
		}
	}
	reply, _ := runtime.handleCallback(context.Background(), "123", "handoff:offer-1:otro", 10)
	if !strings.Contains(reply, "inválida") {
		t.Fatalf("reply = %q", reply)
	}
}
