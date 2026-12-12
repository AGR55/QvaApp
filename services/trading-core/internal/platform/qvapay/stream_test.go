package qvapay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type streamRoundTripper func(*http.Request) (*http.Response, error)

func (roundTrip streamRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}

func TestStreamReceivesEvents(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/p2p/stream" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("app-id") != "app" || r.Header.Get("app-secret") != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Accept") != "text/event-stream" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("servidor sin flusher")
		}
		fmt.Fprint(w, "event: init\ndata: {\"expires_at\":\"2026-11-15T00:00:00Z\"}\n\n")
		fmt.Fprint(w, "event: p2p.created\ndata: {\"event\":\"p2p.created\",\"data\":{\"uuid\":\"offer-1\"}}\n\n")
		flusher.Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)

	stream := NewStream()
	stream.URL = server.URL + "/v2/p2p/stream"
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	events := make(chan StreamEvent, 1)
	err := stream.Run(ctx, StreamCredentials{AppID: "app", AppSecret: "secret"}, func(event StreamEvent) {
		if event.Event == "p2p.created" {
			events <- event
			cancel()
		}
	}, nil)
	if err == nil {
		t.Fatal("Run debía terminar al cancelar")
	}
	select {
	case event := <-events:
		if event.Event != "p2p.created" || !strings.Contains(string(event.Data), "offer-1") {
			t.Fatalf("evento inesperado: %+v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("no llegó el evento SSE")
	}
}

func TestStreamRejectsUnauthorized(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, "no autorizado")
	}))
	t.Cleanup(server.Close)

	stream := NewStream()
	stream.URL = server.URL
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := stream.Run(ctx, StreamCredentials{AppID: "app", AppSecret: "secret"}, nil, nil)
	if err == nil {
		t.Fatal("se esperaba error")
	}
}

func TestStreamClassifiesCleanEOFAsNormalReconnect(t *testing.T) {
	stream := NewStream()
	stream.HTTP = &http.Client{Transport: streamRoundTripper(func(request *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(": keepalive\n\n")),
			Request:    request,
		}, nil
	})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	states := make(chan StreamState, 4)
	err := stream.Run(ctx, StreamCredentials{AppID: "app", AppSecret: "secret"}, nil, func(state StreamState) {
		states <- state
		if state.Phase == "backoff" {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run error = %v; se esperaba cancelación", err)
	}

	var cleanClose *StreamState
	for len(states) > 0 {
		state := <-states
		if state.Phase == "backoff" && state.Cause == StreamCauseEOF {
			copy := state
			cleanClose = &copy
			break
		}
	}
	if cleanClose == nil {
		t.Fatal("no se notificó el cierre SSE limpio")
	}
	if cleanClose.Error != "" || cleanClose.ConnectionDuration <= 0 {
		t.Fatalf("cierre limpio mal clasificado: %+v", *cleanClose)
	}
}

func TestStreamClassifiesUnauthorizedReconnect(t *testing.T) {
	stream := NewStream()
	stream.HTTP = &http.Client{Transport: streamRoundTripper(func(request *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("unauthorized")),
			Request:    request,
		}, nil
	})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	states := make(chan StreamState, 4)
	err := stream.Run(ctx, StreamCredentials{AppID: "app", AppSecret: "secret"}, nil, func(state StreamState) {
		states <- state
		if state.Phase == "backoff" {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run error = %v; se esperaba cancelación", err)
	}
	state := <-states
	for state.Phase != "backoff" {
		state = <-states
	}
	if state.Cause != StreamCauseAuth || state.Error == "" {
		t.Fatalf("401 mal clasificado: %+v", state)
	}
}

func TestStreamExitCauseUsesBoundedCategories(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		connected bool
		want      string
	}{
		{name: "clean EOF", connected: true, want: StreamCauseEOF},
		{name: "unknown nil exit", want: StreamCauseOther},
		{name: "authentication", err: &streamHTTPError{status: http.StatusForbidden}, want: StreamCauseAuth},
		{name: "subscription", err: &streamHTTPError{status: http.StatusPaymentRequired}, want: StreamCauseSubscription},
		{name: "other client response", err: &streamHTTPError{status: http.StatusTooManyRequests}, want: StreamCauseHTTP4xx},
		{name: "server response", err: &streamHTTPError{status: http.StatusBadGateway}, want: StreamCauseHTTP5xx},
		{name: "timeout", err: context.DeadlineExceeded, want: StreamCauseTimeout},
		{name: "protocol", err: errors.New("evento SSE con JSON inválido"), want: StreamCauseProtocol},
		{name: "network", err: errors.New("connection reset"), want: StreamCauseNetwork},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := streamExitCause(test.err, test.connected); got != test.want {
				t.Fatalf("causa = %q; se esperaba %q", got, test.want)
			}
		})
	}
}

func TestParseSSEMultiline(t *testing.T) {
	event, data, retry := parseSSEBlock("event: p2p.created\ndata: {\"a\":\ndata: 1}\nretry: 1500\n")
	if event != "p2p.created" || string(data) != "{\"a\":\n1}" || retry != 1500 {
		t.Fatalf("parse inesperado: %q %q %d", event, data, retry)
	}
}
