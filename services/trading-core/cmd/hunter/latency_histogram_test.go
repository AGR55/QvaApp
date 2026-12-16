package main

import (
	"bytes"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLatencyHistogramObserveAndRender(t *testing.T) {
	histogram := newLatencyHistogram()
	for _, value := range []int64{5, 50, 5000, -1} {
		histogram.Observe(value)
	}
	buckets, count, sum := histogram.Snapshot()
	if count != 4 || sum != 5055 {
		t.Fatalf("count=%d sum=%d", count, sum)
	}
	if buckets[0] != 2 { // le=10: 5 y -1→0
		t.Fatalf("le=10 = %d, quiero 2", buckets[0])
	}
	if buckets[2] != 3 { // le=50: 5, 50, 0
		t.Fatalf("le=50 = %d, quiero 3", buckets[2])
	}
	if buckets[8] != 4 { // le=5000: todos
		t.Fatalf("le=5000 = %d, quiero 4", buckets[8])
	}

	var output bytes.Buffer
	writeLatencyHistogram(&output, "hunter_test_latency_ms", "prueba", &histogram)
	text := output.String()
	for _, fragment := range []string{
		"# TYPE hunter_test_latency_ms histogram",
		`hunter_test_latency_ms_bucket{le="10"} 2`,
		`hunter_test_latency_ms_bucket{le="+Inf"} 4`,
		"hunter_test_latency_ms_sum 5055",
		"hunter_test_latency_ms_count 4",
	} {
		if !strings.Contains(text, fragment) {
			t.Fatalf("falta %q en:\n%s", fragment, text)
		}
	}
}

func TestServiceRecordSeparatesLatencySources(t *testing.T) {
	service := &service{
		logger:      slog.Default(),
		streamLag:   newLatencyHistogram(),
		pollLatency: newLatencyHistogram(),
		webhookLag:  newLatencyHistogram(),
	}
	service.record(&pollResult{Source: "stream", LatencyMS: 9})
	service.record(&pollResult{Source: "poll", LatencyMS: 150})
	service.record(&pollResult{Source: "webhook", LatencyMS: 31000})

	if _, count, _ := service.streamLag.Snapshot(); count != 1 {
		t.Fatalf("stream count = %d", count)
	}
	if _, count, sum := service.pollLatency.Snapshot(); count != 1 || sum != 150 {
		t.Fatalf("poll count=%d sum=%d", count, sum)
	}
	if _, count, _ := service.webhookLag.Snapshot(); count != 1 {
		t.Fatalf("webhook count = %d", count)
	}
}

func TestHunterMetricsExposeLatencyHistograms(t *testing.T) {
	service := &service{
		streamLag:   newLatencyHistogram(),
		pollLatency: newLatencyHistogram(),
		webhookLag:  newLatencyHistogram(),
	}
	service.streamLag.Observe(9)
	service.pollLatency.Observe(150)
	service.webhookLag.Observe(31000)
	recorder := httptest.NewRecorder()
	service.metrics(recorder)
	body := recorder.Body.String()
	for _, name := range []string{
		"hunter_stream_lag_ms",
		"hunter_poll_latency_ms",
		"hunter_webhook_lag_ms",
	} {
		if !strings.Contains(body, "# TYPE "+name+" histogram") {
			t.Fatalf("falta el histograma %s en /metrics", name)
		}
	}
	if !strings.Contains(body, `hunter_webhook_lag_ms_bucket{le="+Inf"} 1`) {
		t.Fatalf("webhook +Inf inesperado:\n%s", body)
	}
}
