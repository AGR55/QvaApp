package main

import "testing"

func TestAutoCancelPorTiempoDesactivadoPorDefecto(t *testing.T) {
	t.Setenv("EDGE_AUTO_CANCEL_ENABLED", "")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AutoCancelEnabled {
		t.Fatal("el autocancel por tiempo debe estar desactivado por defecto")
	}

	t.Setenv("EDGE_AUTO_CANCEL_ENABLED", "true")
	cfg, err = loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AutoCancelEnabled {
		t.Fatal("la bandera EDGE_AUTO_CANCEL_ENABLED=true debe habilitarlo")
	}
}
