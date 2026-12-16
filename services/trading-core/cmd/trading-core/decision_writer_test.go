package main

import (
	"context"
	"testing"
)

func TestDecisionWriterSubmitSinEscritorDevuelveFalso(t *testing.T) {
	var writer *decisionWriter
	if writer.submit(context.Background(), decisionJob{}) {
		t.Fatal("un escritor nulo no debe aceptar trabajos: el llamador escribe de forma síncrona")
	}
}

func TestDecisionWriterSubmitConContextoTerminadoDevuelveFalso(t *testing.T) {
	writer := newDecisionWriter(nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if writer.submit(ctx, decisionJob{eventID: "evento"}) {
		t.Fatal("con el contexto terminado no debe aceptarse el trabajo")
	}
}

func TestShortErrorTruncaSinPanico(t *testing.T) {
	if got := shortError(nil2Error("abcdef"), 3); got != "abc" {
		t.Fatalf("shortError = %q", got)
	}
	if got := shortError(nil2Error("ab"), 3); got != "ab" {
		t.Fatalf("shortError corto = %q", got)
	}
}

type nil2Error string

func (e nil2Error) Error() string { return string(e) }
