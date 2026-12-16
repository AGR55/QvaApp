package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/AGR55/QvaApp/services/shared/decimal"
	"github.com/AGR55/QvaApp/services/trading-core/internal/hunter"
)

func TestCandidateEventIDEsEstableYCambiaPorMinuto(t *testing.T) {
	evaluation := hunter.Evaluation{
		OfferUUID: "offer-1", Decision: "auto_buy",
		Rate: decimal.MustParse("1200"), Amount: decimal.MustParse("5"),
		Receive: decimal.MustParse("6000"), Available: decimal.MustParse("5"),
		OrderMin: decimal.MustParse("1"), OrderMax: decimal.MustParse("10"),
	}
	first := candidateEventID(evaluation, 1_700_000_000)
	if again := candidateEventID(evaluation, 1_700_000_001); again != first {
		t.Fatalf("el mismo minuto debe dar el mismo id: %s != %s", again, first)
	}
	if next := candidateEventID(evaluation, 1_700_000_060); next == first {
		t.Fatal("un minuto distinto debe generar otro id")
	}
}

func TestSendFastCandidatesPublicaElCandidato(t *testing.T) {
	received := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Hunter-Feed-Token") != "token" {
			t.Errorf("token = %q", r.Header.Get("X-Hunter-Feed-Token"))
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("body: %v", err)
		}
		received <- body
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()
	service := &service{
		cfg:        config{CoreIngestURL: server.URL, FeedToken: "token"},
		fastClient: server.Client(),
	}
	result := &pollResult{
		PolledAt: 1_700_000_000, Source: "stream", Candidates: 1,
		Evaluations: []hunter.Evaluation{{
			OfferUUID: "offer-1", Coin: "BANK_CUP", Side: "buy", Decision: "auto_buy",
			Amount: decimal.MustParse("5"), Receive: decimal.MustParse("6000"),
			Rate: decimal.MustParse("1200"), ObservedAt: 1_700_000_000_000,
		}},
	}
	service.sendFastCandidates(context.Background(), result)
	select {
	case body := <-received:
		if body["eventId"] == "" || body["offerUuid"] != "offer-1" {
			t.Fatalf("candidato = %+v", body)
		}
	case <-time.After(time.Second):
		t.Fatal("el core no recibió el candidato")
	}
	if service.fastIngest.Load() != 1 || service.fastErrors.Load() != 0 {
		t.Fatalf("métricas ingest=%d errors=%d", service.fastIngest.Load(), service.fastErrors.Load())
	}
}

func TestEnqueueFastIncluyeCandidatosDePoll(t *testing.T) {
	service := &service{fastEnabled: true, fastQueue: make(chan *pollResult, 1)}
	result := &pollResult{Source: "poll", Candidates: 1}
	service.enqueueFast(result)
	if len(service.fastQueue) != 1 {
		t.Fatalf("cola = %d", len(service.fastQueue))
	}
	service.enqueueFast(&pollResult{Source: "poll", Candidates: 0})
	if len(service.fastQueue) != 1 {
		t.Fatalf("un resultado sin candidatos no debe encolarse: %d", len(service.fastQueue))
	}
}

func TestSendFastCandidatesNoRepiteElMismoEventID(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()
	service := &service{
		cfg:        config{CoreIngestURL: server.URL},
		fastClient: server.Client(),
	}
	result := &pollResult{
		PolledAt: 1_700_000_000, Source: "poll", Candidates: 1,
		Evaluations: []hunter.Evaluation{{
			OfferUUID: "offer-1", Coin: "BANK_CUP", Side: "buy", Decision: "auto_buy",
			Amount: decimal.MustParse("5"), Receive: decimal.MustParse("6000"),
			Rate: decimal.MustParse("1200"), ObservedAt: 1_700_000_000_000,
		}},
	}
	service.sendFastCandidates(context.Background(), result)
	service.sendFastCandidates(context.Background(), result)
	if requests != 1 {
		t.Fatalf("peticiones = %d, quiero 1", requests)
	}
}
