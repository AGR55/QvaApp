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

func TestFiatReadTokenConfiguradoYValidado(t *testing.T) {
	t.Setenv("EDGE_FIAT_READ_TOKEN", "")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.FiatReadToken != "" {
		t.Fatalf("token inesperado: %q", cfg.FiatReadToken)
	}

	t.Setenv("EDGE_FIAT_READ_TOKEN", "short-token")
	if _, err := loadConfig(); err == nil {
		t.Fatal("un token fiat corto debe rechazarse")
	}

	valid := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	t.Setenv("EDGE_FIAT_READ_TOKEN", valid)
	cfg, err = loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.FiatReadToken != valid {
		t.Fatal("el token fiat válido debe cargarse")
	}
}
