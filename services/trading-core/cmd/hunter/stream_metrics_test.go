package main

import (
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/qvapay"
)

func TestNormalStreamCloseIsReconnectNotError(t *testing.T) {
	service := &service{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	service.handleStreamState(qvapay.StreamState{Connected: true, Phase: "connected"})
	service.handleStreamState(qvapay.StreamState{
		Phase: "backoff", Cause: qvapay.StreamCauseEOF, ConnectionDuration: 2 * time.Minute,
	})

	if got := service.streamErrors.Load(); got != 0 {
		t.Fatalf("stream errors = %d; un EOF limpio no debe contarse como error", got)
	}
	if got := service.streamConsecutive.Load(); got != 0 {
		t.Fatalf("errores consecutivos = %d; un EOF limpio no debe incrementarlos", got)
	}
	if got := service.streamReconnects[streamCauseIndex(qvapay.StreamCauseEOF)].Load(); got != 1 {
		t.Fatalf("reconexiones EOF = %d; se esperaba 1", got)
	}
	if got := service.streamDurationCount.Load(); got != 1 {
		t.Fatalf("duraciones medidas = %d; se esperaba 1", got)
	}

	recorder := httptest.NewRecorder()
	service.metrics(recorder)
	metrics := recorder.Body.String()
	for _, want := range []string{
		"hunter_stream_errors_total 0",
		"hunter_stream_reconnects_total{cause=\"eof\"} 1",
		"hunter_stream_connection_duration_seconds_bucket{le=\"300\"} 1",
		"hunter_stream_connection_duration_seconds_count 1",
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("métricas no contienen %q", want)
		}
	}
}

func TestStreamFailureUsesBoundedCauseAndIncrementsConsecutiveErrors(t *testing.T) {
	service := &service{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	service.handleStreamState(qvapay.StreamState{
		Phase: "backoff", Cause: qvapay.StreamCauseAuth, Error: "SSE QvaPay respondió 401",
	})

	if got := service.streamErrors.Load(); got != 1 {
		t.Fatalf("stream errors = %d; se esperaba 1", got)
	}
	if got := service.streamConsecutive.Load(); got != 1 {
		t.Fatalf("errores consecutivos = %d; se esperaba 1", got)
	}
	if got := service.streamReconnects[streamCauseIndex(qvapay.StreamCauseAuth)].Load(); got != 1 {
		t.Fatalf("reconexiones de autenticación = %d; se esperaba 1", got)
	}
	if got := streamCauseLabel("unexpected-dynamic-cause"); got != qvapay.StreamCauseOther {
		t.Fatalf("causa dinámica no acotada: %q", got)
	}
}
