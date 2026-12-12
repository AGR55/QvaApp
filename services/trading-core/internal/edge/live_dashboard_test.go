package edge

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AGR55/QvaApp/services/shared/decimal"
	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/qvapay"
)

type fakeLiveReader struct {
	userCalls   atomic.Int64
	offers      []qvapay.Offer
	txs         []qvapay.Transaction
	err         error
	userStarted chan struct{}
	userBlock   chan struct{}
}

func (fake *fakeLiveReader) User(context.Context) (qvapay.User, error) {
	block := fake.userBlock
	started := fake.userStarted
	fake.userCalls.Add(1)
	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if block != nil {
		<-block
	}
	if fake.err != nil {
		return qvapay.User{}, fake.err
	}
	return qvapay.User{UUID: "user-1", Balance: decimal.MustParse("123.45000000")}, nil
}

func (fake *fakeLiveReader) Offers(_ context.Context, params url.Values) ([]qvapay.Offer, error) {
	if fake.err != nil {
		return nil, fake.err
	}
	if params.Get("my") == "true" {
		return fake.offers[:1], nil
	}
	return fake.offers, nil
}

func (fake *fakeLiveReader) Offer(_ context.Context, uuid string) (qvapay.Offer, error) {
	if fake.err != nil {
		return qvapay.Offer{}, fake.err
	}
	for _, offer := range fake.offers {
		if offer.UUID == uuid {
			return offer, nil
		}
	}
	return qvapay.Offer{}, nil
}

func (fake *fakeLiveReader) Averages(context.Context) (map[string]qvapay.Average, error) {
	if fake.err != nil {
		return nil, fake.err
	}
	return map[string]qvapay.Average{
		"CLASICA": {MedianBuy: decimal.MustParse("1.07"), MedianSell: decimal.MustParse("1.10"), Count: 10},
	}, nil
}

func (fake *fakeLiveReader) Transactions(context.Context, int, int) (qvapay.TransactionPage, error) {
	if fake.err != nil {
		return qvapay.TransactionPage{}, fake.err
	}
	return qvapay.TransactionPage{Transactions: fake.txs}, nil
}

func TestLiveDashboardSnapshotAndCache(t *testing.T) {
	reader := &fakeLiveReader{
		offers: []qvapay.Offer{
			{UUID: "offer-1", Type: "sell", Coin: "CLASICA", Amount: decimal.MustParse("10"), Receive: decimal.MustParse("11"), Status: "open"},
			{UUID: "offer-2", Type: "buy", Coin: "BANK_CUP", Amount: decimal.MustParse("5"), Receive: decimal.MustParse("5500"), Rate: decimal.MustParse("1100"), Status: "open"},
		},
		txs: []qvapay.Transaction{{
			UUID: "tx-1", Amount: decimal.MustParse("2"), Description: "Pago", Status: "paid",
			CreatedAt: "2026-11-15T10:00:00Z",
			P2P:       json.RawMessage(`{"uuid":"p2p-1","coin":"CLASICA","type":"sell","status":"completed","amount":"2","receive":"2.2"}`),
		}},
	}
	now := time.Unix(1_700_000_000, 0)
	live := &LiveDashboard{Reader: reader, TTL: time.Minute, Now: func() time.Time { return now }}

	snapshot := live.Snapshot(context.Background())
	if !snapshot.Live || snapshot.Balance != 123.45 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	if snapshot.OwnOffers[0]["rate"].(float64) != 1.1 {
		t.Fatalf("rate derivada = %v", snapshot.OwnOffers[0]["rate"])
	}
	if len(snapshot.OwnOffers) != 1 || len(snapshot.Transactions) != 1 {
		t.Fatalf("own=%d tx=%d", len(snapshot.OwnOffers), len(snapshot.Transactions))
	}
	if len(snapshot.Market["CLASICA"]["offers"].([]any)) != 1 || len(snapshot.Market["BANK_CUP"]["offers"].([]any)) != 1 {
		t.Fatalf("market = %+v", snapshot.Market)
	}
	if snapshot.Averages["CLASICA"].(map[string]any)["medianSell"].(float64) != 1.10 {
		t.Fatalf("market = %+v", snapshot.Market)
	}
	if snapshot.Transactions[0]["createdAt"].(int64) == 0 {
		t.Fatal("createdAt no se parseó")
	}
	if len(snapshot.Operations) != 1 || snapshot.Operations[0]["uuid"] != "p2p-1" {
		t.Fatalf("operations = %+v", snapshot.Operations)
	}

	live.Snapshot(context.Background())
	if reader.userCalls.Load() != 1 {
		t.Fatalf("cache no aplicada: userCalls=%d", reader.userCalls.Load())
	}
}

func TestLiveDashboardServesStaleWhileRefreshing(t *testing.T) {
	reader := &fakeLiveReader{
		offers: []qvapay.Offer{
			{UUID: "offer-1", Type: "sell", Coin: "CLASICA", Amount: decimal.MustParse("10"), Receive: decimal.MustParse("11"), Status: "open"},
		},
		txs: []qvapay.Transaction{},
	}
	now := time.Unix(1_700_000_000, 0)
	live := &LiveDashboard{
		Reader: reader, TTL: 10 * time.Second,
		Now: func() time.Time { return now },
	}
	first := live.Snapshot(context.Background())
	if reader.userCalls.Load() != 1 {
		t.Fatalf("carga inicial: userCalls=%d", reader.userCalls.Load())
	}

	now = now.Add(11 * time.Second)
	reader.userBlock = make(chan struct{})
	reader.userStarted = make(chan struct{}, 1)
	started := time.Now()
	stale := live.Snapshot(context.Background())
	if elapsed := time.Since(started); elapsed > 100*time.Millisecond {
		t.Fatalf("la petición esperó al refresco: %s", elapsed)
	}
	if stale.UpdatedAt != first.UpdatedAt {
		t.Fatalf("no devolvió la copia anterior: %d vs %d", stale.UpdatedAt, first.UpdatedAt)
	}
	select {
	case <-reader.userStarted:
	case <-time.After(time.Second):
		t.Fatal("no se lanzó el refresco en segundo plano")
	}
	close(reader.userBlock)
	reader.userBlock = nil
	deadline := time.Now().Add(time.Second)
	for {
		live.mu.Lock()
		refreshing := live.refreshing
		live.mu.Unlock()
		if !refreshing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("el refresco no terminó")
		}
		time.Sleep(time.Millisecond)
	}
	if reader.userCalls.Load() != 2 {
		t.Fatalf("refresco no ejecutado: userCalls=%d", reader.userCalls.Load())
	}
	fresh := live.Snapshot(context.Background())
	if fresh.UpdatedAt != now.UnixMilli() {
		t.Fatalf("snapshot refrescado = %d, quiero %d", fresh.UpdatedAt, now.UnixMilli())
	}
	if reader.userCalls.Load() != 2 {
		t.Fatalf("el snapshot refrescado debía servirse de caché: userCalls=%d", reader.userCalls.Load())
	}

	// Un refresco fallido no debe vaciar la última copia buena.
	reader.err = errors.New("boom")
	now = now.Add(11 * time.Second)
	if stale := live.Snapshot(context.Background()); stale.UpdatedAt != fresh.UpdatedAt {
		t.Fatalf("el fallo pisó la copia: %d vs %d", stale.UpdatedAt, fresh.UpdatedAt)
	}
	deadline = time.Now().Add(time.Second)
	for {
		live.mu.Lock()
		refreshing := live.refreshing
		live.mu.Unlock()
		if !refreshing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("el refresco fallido no terminó")
		}
		time.Sleep(time.Millisecond)
	}
	live.mu.Lock()
	cached := live.cached
	live.mu.Unlock()
	if cached.UpdatedAt != fresh.UpdatedAt {
		t.Fatalf("la copia buena se perdió: %d vs %d", cached.UpdatedAt, fresh.UpdatedAt)
	}
}
