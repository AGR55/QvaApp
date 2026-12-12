package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/qvapay"
)

func fetchTestServer(t *testing.T, offersStatus, averagesStatus int) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/p2p":
			if offersStatus != http.StatusOK {
				http.Error(w, "ofertas no disponibles", offersStatus)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"uuid":"offer-1","type":"sell",`+
				`"coin":"BANK_CUP","amount":"10","receive":"10000","rate":"1000",`+
				`"status":"open","available_amount":"10","reserved_amount":0,`+
				`"User":{"uuid":"peer-1"},"Peer":null}],"total":1}`)
		case "/p2p/averages":
			if averagesStatus != http.StatusOK {
				http.Error(w, "promedios no disponibles", averagesStatus)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"BANK_CUP":{"median_buy":"990","median_sell":"1010"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func fetchTestSource(server *httptest.Server) *qvapaySource {
	return &qvapaySource{
		client:  &qvapay.Client{BaseURL: server.URL, Token: "test-token", HTTP: server.Client()},
		ownUUID: "me",
	}
}

func TestFetchKeepsOffersWhenAveragesRefreshInProgress(t *testing.T) {
	server := fetchTestServer(t, http.StatusOK, http.StatusOK)
	source := fetchTestSource(server)
	source.refreshing = true
	missing := 0
	source.onAveragesError = func(err error) {
		if err == nil {
			t.Error("el callback recibió un error nil")
		}
		missing++
	}

	offers, averages, err := source.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch devolvió error y descartó las ofertas: %v", err)
	}
	if len(offers) != 1 {
		t.Fatalf("ofertas = %d, quiero 1", len(offers))
	}
	if len(averages) != 0 {
		t.Fatalf("promedios = %+v, quiero vacío", averages)
	}
	if missing != 1 {
		t.Fatalf("callback de promedios = %d, quiero 1", missing)
	}
}

func TestFetchKeepsOffersWhenAveragesEndpointFails(t *testing.T) {
	server := fetchTestServer(t, http.StatusOK, http.StatusServiceUnavailable)
	source := fetchTestSource(server)
	missing := 0
	source.onAveragesError = func(error) { missing++ }

	offers, averages, err := source.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch devolvió error y descartó las ofertas: %v", err)
	}
	if len(offers) != 1 {
		t.Fatalf("ofertas = %d, quiero 1", len(offers))
	}
	if len(averages) != 0 {
		t.Fatalf("promedios = %+v, quiero vacío", averages)
	}
	if missing != 1 {
		t.Fatalf("callback de promedios = %d, quiero 1", missing)
	}
}

func TestFetchStillFailsWhenOffersFail(t *testing.T) {
	server := fetchTestServer(t, http.StatusInternalServerError, http.StatusOK)
	source := fetchTestSource(server)

	offers, averages, err := source.Fetch(context.Background())
	if err == nil {
		t.Fatal("se esperaba error si falla el listado")
	}
	if offers != nil || averages != nil {
		t.Fatalf("ofertas=%v promedios=%v, quiero nil", offers, averages)
	}
}

func TestFetchUsesAveragesWhenAvailable(t *testing.T) {
	server := fetchTestServer(t, http.StatusOK, http.StatusOK)
	source := fetchTestSource(server)

	offers, averages, err := source.Fetch(context.Background())
	if err != nil || len(offers) != 1 {
		t.Fatalf("ofertas=%d err=%v", len(offers), err)
	}
	if averages["BANK_CUP"].MedianSell.Format(8) != "1010.00000000" {
		t.Fatalf("promedios = %+v", averages)
	}
}

func TestMetricsReportPollAveragesMissing(t *testing.T) {
	service := &service{}
	service.pollAveragesMissing.Store(3)
	recorder := httptest.NewRecorder()

	service.metrics(recorder)
	if body := recorder.Body.String(); !strings.Contains(body, "hunter_poll_averages_missing_total 3") {
		t.Fatalf("métricas sin el contador de promedios ausentes:\n%s", body)
	}
}
