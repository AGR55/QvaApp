package main

import (
	"context"
	"testing"
	"time"

	"github.com/AGR55/QvaApp/services/shared/decimal"
	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/qvapay"
)

func TestAveragesCachedNoBloqueaConCacheVencida(t *testing.T) {
	source := &qvapaySource{
		averages: map[string]qvapay.Average{
			"BANK_CUP": {MedianSell: decimal.MustParse("1200")},
		},
		averagesAt: time.Now().Add(-6 * time.Minute),
		refreshing: true,
	}
	started := time.Now()
	averages, err := source.AveragesCached()
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 50*time.Millisecond {
		t.Fatalf("AveragesCached bloqueó %s", elapsed)
	}
	if averages["BANK_CUP"].MedianSell.Cmp(decimal.MustParse("1200")) != 0 {
		t.Fatalf("promedios = %+v", averages)
	}
}

func TestAveragesCachedRechazaPromediosDemasiadoViejos(t *testing.T) {
	source := &qvapaySource{
		averages:   map[string]qvapay.Average{"BANK_CUP": {MedianSell: decimal.MustParse("1200")}},
		averagesAt: time.Now().Add(-16 * time.Minute),
		refreshing: true,
	}
	if _, err := source.AveragesCached(); err == nil {
		t.Fatal("se esperaba rechazo por promedios vencidos")
	}
}

func TestAveragesDePollNoBloqueaSiHayCache(t *testing.T) {
	source := &qvapaySource{
		averages:   map[string]qvapay.Average{"BANK_CUP": {MedianSell: decimal.MustParse("1200")}},
		averagesAt: time.Now().Add(-6 * time.Minute),
		refreshing: true,
	}
	started := time.Now()
	averages, err := source.Averages(context.Background())
	if err != nil || averages["BANK_CUP"].MedianSell.Cmp(decimal.MustParse("1200")) != 0 {
		t.Fatalf("averages = %+v err=%v", averages, err)
	}
	if elapsed := time.Since(started); elapsed > 50*time.Millisecond {
		t.Fatalf("Averages bloqueó %s", elapsed)
	}
}

func TestHandleStreamStateReconectadoDespiertaPoll(t *testing.T) {
	service := &service{pollWake: make(chan struct{}, 1)}
	service.handleStreamState(qvapay.StreamState{Connected: true, Phase: "connected"})
	if len(service.pollWake) != 1 || service.streamReconnectPolls.Load() != 1 {
		t.Fatalf("wake=%d polls=%d", len(service.pollWake), service.streamReconnectPolls.Load())
	}
	service.handleStreamState(qvapay.StreamState{Connected: true, Phase: "connected"})
	if len(service.pollWake) != 1 || service.streamReconnectPolls.Load() != 1 {
		t.Fatalf("no debe duplicar el wake: %d/%d", len(service.pollWake), service.streamReconnectPolls.Load())
	}
}
