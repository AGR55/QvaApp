package magda

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/AGR55/QvaApp/services/shared/decimal"
)

type bridgeServer struct {
	mu          sync.Mutex
	fiatCalls   int
	debitCalls  int
	publishBody map[string]any
	debitStatus int
}

func (server *bridgeServer) handler(t *testing.T) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer token-de-prueba" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/bridge/v1/fiat":
			server.mu.Lock()
			server.fiatCalls++
			server.mu.Unlock()
			writeJSON(t, w, map[string]any{
				"version":     4,
				"generatedAt": "2026-11-30T16:48:16.000000+00:00",
				"balances": map[string]any{
					"BANK_CUP": map[string]any{
						"partner": "50000", "qvaapply": "30000", "combined": "80000",
						"partnerUpdatedAt":  "2026-11-30T16:47:58+00:00",
						"qvaapplyUpdatedAt": "2026-11-30T16:48:10+00:00",
						"sequence":          4,
					},
				},
			})
		case "/api/bridge/v1/fiat/debit":
			server.mu.Lock()
			server.debitCalls++
			status := server.debitStatus
			server.mu.Unlock()
			if status == http.StatusConflict {
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "saldo insuficiente"})
				return
			}
			writeJSON(t, w, map[string]any{"data": map[string]any{
				"applied": true, "insufficient": false, "coin": "BANK_CUP",
				"before": "50000", "after": "49500", "sequence": 5,
			}})
		case "/api/bridge/v1/qvaapply/fiat":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			server.mu.Lock()
			server.publishBody = body
			server.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func writeJSON(t *testing.T, w http.ResponseWriter, payload any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		t.Fatal(err)
	}
}

func startUnixBridge(t *testing.T, handler http.Handler) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fiat.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		_ = listener.Close()
	})
	return path
}

func testConfig(socket string) Config {
	return Config{
		Socket: socket, Token: "token-de-prueba", TCPAddress: "127.0.0.1:1",
		PollInterval: 100 * time.Millisecond, StaleAfter: 30 * time.Second,
	}
}

func TestClientReadsFiatOverUnixSocket(t *testing.T) {
	fake := &bridgeServer{}
	socket := startUnixBridge(t, fake.handler(t))
	client := NewClient(testConfig(socket))
	snapshot, err := client.Fiat(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	balance, ok := snapshot.Balances["BANK_CUP"]
	if !ok || balance.Partner.Cmp(decimal.MustParse("50000")) != 0 ||
		balance.Combined.Cmp(decimal.MustParse("80000")) != 0 ||
		balance.PartnerUpdatedAt.IsZero() {
		t.Fatalf("balance = %+v", balance)
	}
	if fake.fiatCalls != 1 {
		t.Fatalf("llamadas = %d", fake.fiatCalls)
	}
}

func TestClientFallsBackToTCPWhenSocketIsMissing(t *testing.T) {
	fake := &bridgeServer{}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: fake.handler(t)}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	config := testConfig(filepath.Join(t.TempDir(), "no-existe.sock"))
	config.TCPAddress = listener.Addr().String()
	client := NewClient(config)
	snapshot, err := client.Fiat(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Balances["BANK_CUP"].Partner.Cmp(decimal.MustParse("50000")) != 0 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
}

func TestClientDebitAndInsufficient(t *testing.T) {
	fake := &bridgeServer{}
	socket := startUnixBridge(t, fake.handler(t))
	client := NewClient(testConfig(socket))
	result, err := client.Debit(context.Background(), "BANK_CUP",
		decimal.MustParse("500"), "cover:op-1", "cobertura")
	if err != nil || !result.Applied || result.After.Cmp(decimal.MustParse("49500")) != 0 {
		t.Fatalf("result = %+v err=%v", result, err)
	}

	fake.mu.Lock()
	fake.debitStatus = http.StatusConflict
	fake.mu.Unlock()
	_, err = client.Debit(context.Background(), "BANK_CUP",
		decimal.MustParse("500"), "cover:op-2", "cobertura")
	if !errors.Is(err, ErrInsufficientFiat) {
		t.Fatalf("err = %v", err)
	}
}

func TestClientPublishesOwnFiat(t *testing.T) {
	fake := &bridgeServer{}
	socket := startUnixBridge(t, fake.handler(t))
	client := NewClient(testConfig(socket))
	err := client.PublishOwnFiat(context.Background(), map[string]decimal.Value{
		"BANK_CUP": decimal.MustParse("30000"),
	}, 12, time.UnixMilli(1_700_000_000_000))
	if err != nil {
		t.Fatal(err)
	}
	if fake.publishBody == nil || fake.publishBody["sequence"] != float64(12) {
		t.Fatalf("body = %#v", fake.publishBody)
	}
	balances := fake.publishBody["balances"].(map[string]any)
	if balances["BANK_CUP"] != "30000" {
		t.Fatalf("balances = %#v", balances)
	}
}

func TestConfigFromEnvUsesContractDefaults(t *testing.T) {
	values := map[string]string{"MAGDA_BRIDGE_TOKEN": " secreto "}
	config, err := ConfigFromEnv(func(key string) string { return values[key] })
	if err != nil {
		t.Fatal(err)
	}
	if !config.Enabled() || config.Socket != DefaultSocket ||
		config.PollInterval != time.Second || config.StaleAfter != 30*time.Second ||
		config.TCPAddress != DefaultTCP {
		t.Fatalf("config = %+v", config)
	}
	values["MAGDA_BRIDGE_POLL_MS"] = "250"
	values["MAGDA_BRIDGE_STALE_MS"] = "5000"
	config, err = ConfigFromEnv(func(key string) string { return values[key] })
	if err != nil || config.PollInterval != 250*time.Millisecond || config.StaleAfter != 5*time.Second {
		t.Fatalf("config = %+v err=%v", config, err)
	}
	values["MAGDA_BRIDGE_POLL_MS"] = "0"
	if _, err := ConfigFromEnv(func(key string) string { return values[key] }); err == nil {
		t.Fatal("se esperaba error de configuración")
	}
}
