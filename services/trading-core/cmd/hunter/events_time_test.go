package main

import "testing"

func TestHunterEventCreatedAtUsesMilliseconds(t *testing.T) {
	if got := hunterEventCreatedAt(1_700_000_000); got != 1_700_000_000_000 {
		t.Fatalf("created_at = %d, quiero milisegundos", got)
	}
	if got := hunterEventCreatedAt(0); got != 0 {
		t.Fatalf("created_at cero = %d", got)
	}
}
