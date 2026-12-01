package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const candidateTestBody = `{"eventId":"hunter-test","offerUuid":"offer-1","coin":"BANK_CUP","side":"buy","decision":"auto_buy","amount":"1","receive":"1200","rate":"1200","observedAt":1}`

func candidateTestApp(queue int) *app {
	return &app{
		ingestEnabled: true, ingestToken: "secreto",
		consumer: &hunterConsumer{ingestQueue: make(chan candidateIngest, queue)},
	}
}

func candidateRequest(body, token string) *http.Request {
	request := httptest.NewRequest(http.MethodPost, "/internal/candidates", strings.NewReader(body))
	if token != "" {
		request.Header.Set("X-Hunter-Feed-Token", token)
	}
	return request
}

func TestHandleCandidateAceptaYEncola(t *testing.T) {
	handler := candidateTestApp(1)
	recorder := httptest.NewRecorder()
	handler.handleCandidate(recorder, candidateRequest(candidateTestBody, "secreto"))
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("código = %d, cuerpo = %s", recorder.Code, recorder.Body.String())
	}
	if len(handler.consumer.ingestQueue) != 1 {
		t.Fatalf("cola = %d", len(handler.consumer.ingestQueue))
	}
	job := <-handler.consumer.ingestQueue
	if job.payload.EventID != "hunter-test" || job.payload.OfferUUID != "offer-1" {
		t.Fatalf("payload encolado = %+v", job.payload)
	}
	if len(job.body) == 0 {
		t.Fatal("el cuerpo durable debe conservarse para la auditoría")
	}
}

func TestHandleCandidateRechazaTokenInvalido(t *testing.T) {
	handler := candidateTestApp(1)
	recorder := httptest.NewRecorder()
	handler.handleCandidate(recorder, candidateRequest(candidateTestBody, "otro"))
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("código = %d", recorder.Code)
	}
}

func TestHandleCandidateRechazaCuerpoInvalido(t *testing.T) {
	handler := candidateTestApp(1)
	recorder := httptest.NewRecorder()
	handler.handleCandidate(recorder, candidateRequest(`{"eventId":"x"}`, "secreto"))
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("código = %d", recorder.Code)
	}
}

func TestHandleCandidateDevuelve503SiLaColaEstaLlena(t *testing.T) {
	handler := candidateTestApp(1)
	handler.consumer.ingestQueue <- candidateIngest{body: []byte("ocupado"), payload: hunterPayload{EventID: "hunter-busy"}}
	recorder := httptest.NewRecorder()
	handler.handleCandidate(recorder, candidateRequest(candidateTestBody, "secreto"))
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("código = %d", recorder.Code)
	}
}

func TestHandleCandidateDeshabilitado(t *testing.T) {
	handler := candidateTestApp(1)
	handler.ingestEnabled = false
	recorder := httptest.NewRecorder()
	handler.handleCandidate(recorder, candidateRequest(candidateTestBody, "secreto"))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("código = %d", recorder.Code)
	}
}
