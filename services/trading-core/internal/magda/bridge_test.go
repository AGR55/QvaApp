package magda

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/AGR55/QvaApp/services/shared/decimal"
)

type cacheFiatServer struct {
	mu      sync.Mutex
	fail    bool
	partner string
}

func (server *cacheFiatServer) handler(w http.ResponseWriter, r *http.Request) {
	server.mu.Lock()
	fail, partner := server.fail, server.partner
	server.mu.Unlock()
	if fail {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"version": 1,
		"balances": map[string]any{
			"BANK_CUP": map[string]any{
				"partner": partner, "qvaapply": "0", "combined": "999999",
				"partnerUpdatedAt": "2026-11-30T16:47:58+00:00",
			},
		},
	})
}

func TestBridgeKeepsCacheForStaleWindowThenFallsBackToZero(t *testing.T) {
	fake := &cacheFiatServer{partner: "50000"}
	socket := startUnixBridge(t, http.HandlerFunc(fake.handler))
	config := testConfig(socket)
	bridge := NewBridge(config, nil)
	now := time.UnixMilli(1_700_000_000_000)
	bridge.now = func() time.Time { return now }
	ctx := context.Background()

	bridge.poll(ctx)
	if got := bridge.PartnerFiat("BANK_CUP"); got.Cmp(decimal.MustParse("50000")) != 0 {
		t.Fatalf("partner = %s", got.Format(2))
	}
	stats := bridge.Stats(now)
	if !stats.Up || stats.CacheAge != 0 || stats.Balances["BANK_CUP"].Value.Cmp(decimal.MustParse("50000")) != 0 {
		t.Fatalf("stats = %+v", stats)
	}

	fake.mu.Lock()
	fake.fail = true
	fake.mu.Unlock()
	now = now.Add(20 * time.Second)
	bridge.poll(ctx)
	if got := bridge.PartnerFiat("BANK_CUP"); got.Cmp(decimal.MustParse("50000")) != 0 {
		t.Fatalf("dentro de stale el partner debe conservarse: %s", got.Format(2))
	}
	if stats = bridge.Stats(now); !stats.Up || stats.PollFailures != 1 {
		t.Fatalf("stats dentro de stale = %+v", stats)
	}

	now = now.Add(11 * time.Second)
	if got := bridge.PartnerFiat("BANK_CUP"); got.Sign() != 0 {
		t.Fatalf("fuera de stale el partner debe ser cero: %s", got.Format(2))
	}
	stats = bridge.Stats(now)
	if stats.Up || stats.Balances["BANK_CUP"].Value.Sign() != 0 {
		t.Fatalf("stats fuera de stale = %+v", stats)
	}

	fake.mu.Lock()
	fake.fail = false
	fake.mu.Unlock()
	bridge.poll(ctx)
	if got := bridge.PartnerFiat("BANK_CUP"); got.Cmp(decimal.MustParse("50000")) != 0 {
		t.Fatalf("partner tras recuperar = %s", got.Format(2))
	}
	if stats = bridge.Stats(now); !stats.Up || stats.LastError != "" {
		t.Fatalf("stats recuperado = %+v", stats)
	}
}

func TestBridgeWithoutDataReturnsZero(t *testing.T) {
	bridge := NewBridge(testConfig(""), nil)
	bridge.now = func() time.Time { return time.UnixMilli(1_700_000_000_000) }
	if got := bridge.PartnerFiat("BANK_CUP"); got.Sign() != 0 {
		t.Fatalf("partner = %s", got.Format(2))
	}
	if stats := bridge.Stats(time.Now()); stats.Up || stats.HasData {
		t.Fatalf("stats = %+v", stats)
	}
}
