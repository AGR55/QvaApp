package postgres_test

import (
	"context"
	"strings"
	"testing"
)

func TestPgStatStatementsExtensionInstalled(t *testing.T) {
	pool := retentionPool(t)
	var installed bool
	if err := pool.QueryRow(context.Background(), `
		SELECT EXISTS (
			SELECT 1 FROM pg_extension WHERE extname = 'pg_stat_statements'
		)`).Scan(&installed); err != nil {
		t.Fatal(err)
	}
	if !installed {
		t.Fatal("falta la extensión pg_stat_statements")
	}
}

func TestPgStatStatementsSettingsWhenPreloaded(t *testing.T) {
	pool := retentionPool(t)
	ctx := context.Background()
	var preload string
	if err := pool.QueryRow(ctx, `SHOW shared_preload_libraries`).Scan(&preload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(preload, "pg_stat_statements") {
		t.Skip("pg_stat_statements no está precargado en este Postgres")
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_statements`).Scan(&count); err != nil {
		t.Fatalf("pg_stat_statements no responde: %v", err)
	}
	var logMin string
	if err := pool.QueryRow(ctx, `SHOW log_min_duration_statement`).Scan(&logMin); err != nil {
		t.Fatal(err)
	}
	if logMin != "500ms" {
		t.Fatalf("log_min_duration_statement = %q, quiero 500ms", logMin)
	}
}
