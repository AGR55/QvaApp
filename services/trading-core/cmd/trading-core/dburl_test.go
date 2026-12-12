package main

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestDatabaseURLSocketConFallbackTCP(t *testing.T) {
	url := "postgres://qvaapply:secreto@/qvaapply?host=/var/run/postgresql,postgres&sslmode=disable&pool_max_conns=10"
	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	if config.ConnConfig.Host != "/var/run/postgresql" {
		t.Fatalf("host primario = %q", config.ConnConfig.Host)
	}
	if len(config.ConnConfig.Fallbacks) != 1 || config.ConnConfig.Fallbacks[0].Host != "postgres" {
		t.Fatalf("fallback = %+v", config.ConnConfig.Fallbacks)
	}
}
