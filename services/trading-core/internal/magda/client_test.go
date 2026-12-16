package magda

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AGR55/QvaApp/services/shared/decimal"
)

type bridgeServer struct {
	mu           sync.Mutex
	fiatCalls    int
	debitCalls   int
	publishBody  map[string]any
	debitStatus  int
	handoffs     map[string]map[string]any
	handoffPosts int
	handoffGets  int
	lastAuth     string
}

func (server *bridgeServer) handler(t *testing.T) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		server.mu.Lock()
		server.lastAuth = auth
		server.mu.Unlock()
		allowed := auth == "Bearer token-de-prueba" ||
			(r.Method == http.MethodGet && auth == "Bearer token-read")
		if !allowed {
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
		case "/api/bridge/v1/handoffs":
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			offerUUID, _ := body["offerUuid"].(string)
			server.mu.Lock()
			if server.handoffs == nil {
				server.handoffs = map[string]map[string]any{}
			}
			server.handoffPosts++
			stored, exists := server.handoffs[offerUUID]
			if !exists {
				stored = map[string]any{
					"offerUuid": offerUUID,
					"coin":      body["coin"],
					"amount":    body["amount"],
					"receive":   body["receive"],
					"rate":      body["rate"],
					"reason":    body["reason"],
					"status":    "pending",
					"error":     nil,
				}
				server.handoffs[offerUUID] = stored
			}
			server.mu.Unlock()
			writeJSON(t, w, map[string]any{"data": stored})
		default:
			if strings.HasPrefix(r.URL.Path, "/api/bridge/v1/handoffs/") {
				offerUUID := strings.TrimPrefix(r.URL.Path, "/api/bridge/v1/handoffs/")
				server.mu.Lock()
				server.handoffGets++
				stored, ok := server.handoffs[offerUUID]
				server.mu.Unlock()
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": "Traspaso no encontrado"})
					return
				}
				writeJSON(t, w, map[string]any{"data": stored})
				return
			}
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

func TestClientCreatesGetHandoffAndUsesReadToken(t *testing.T) {
	fake := &bridgeServer{}
	socket := startUnixBridge(t, fake.handler(t))
	config := testConfig(socket)
	config.ReadToken = "token-read"
	client := NewClient(config)
	ctx := context.Background()
	created, err := client.CreateHandoff(ctx, Handoff{
		OfferUUID: "offer-handoff-1", Coin: "bank_cup",
		Amount: decimal.MustParse("50"), Receive: decimal.MustParse("57500"),
		Rate: decimal.MustParse("1150"), Reason: HandoffReasonFiatInsufficient,
		RequestedAmount: decimal.MustParse("50"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if created.Status != "pending" || created.OfferUUID != "offer-handoff-1" ||
		created.Amount.Cmp(decimal.MustParse("50")) != 0 {
		t.Fatalf("created = %+v", created)
	}
	again, err := client.CreateHandoff(ctx, Handoff{
		OfferUUID: "offer-handoff-1", Coin: "BANK_CUP",
		Amount: decimal.MustParse("50"), Reason: HandoffReasonManual,
	})
	if err != nil {
		t.Fatal(err)
	}
	if again.Status != "pending" || fake.handoffPosts != 2 {
		t.Fatalf("again=%+v posts=%d", again, fake.handoffPosts)
	}
	got, err := client.GetHandoff(ctx, "offer-handoff-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.OfferUUID != "offer-handoff-1" || got.Status != "pending" || fake.handoffGets != 1 {
		t.Fatalf("got=%+v gets=%d", got, fake.handoffGets)
	}
	if fake.lastAuth != "Bearer token-de-prueba" {
		t.Fatalf("GET handoff auth = %q, quiero token de escritura del puente", fake.lastAuth)
	}
	if _, err := client.GetHandoff(ctx, "no-existe"); !errors.Is(err, ErrHandoffNotFound) {
		t.Fatalf("err = %v, quiero ErrHandoffNotFound", err)
	}
}

func TestClientHandoffFallsBackToTCP(t *testing.T) {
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
	created, err := client.CreateHandoff(context.Background(), Handoff{
		OfferUUID: "offer-tcp", Coin: "CLASICA",
		Amount: decimal.MustParse("10"), Reason: HandoffReasonLimitExceeded,
	})
	if err != nil || created.Status != "pending" || created.OfferUUID != "offer-tcp" {
		t.Fatalf("created=%+v err=%v", created, err)
	}
}

func TestConfigFromEnvUsesContractDefaults(t *testing.T) {
	values := map[string]string{"MAGDA_BRIDGE_TOKEN": " secreto ", "MAGDA_BRIDGE_READ_TOKEN": " lectura "}
	config, err := ConfigFromEnv(func(key string) string { return values[key] })
	if err != nil {
		t.Fatal(err)
	}
	if !config.Enabled() || config.Token != "secreto" || config.ReadToken != "lectura" ||
		config.Socket != DefaultSocket ||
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

func TestClientFiatUsesConfiguredReadToken(t *testing.T) {
	fake := &bridgeServer{}
	socket := startUnixBridge(t, fake.handler(t))
	config := testConfig(socket)
	config.ReadToken = "token-read"
	client := NewClient(config)
	if _, err := client.Fiat(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fake.lastAuth != "Bearer token-read" {
		t.Fatalf("GET fiat auth = %q, quiero el token de lectura", fake.lastAuth)
	}
}
