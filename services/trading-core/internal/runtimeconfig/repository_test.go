package runtimeconfig_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AGR55/QvaApp/services/trading-core/internal/runtimeconfig"
)

// testActorPrefix identifica las filas creadas por estas pruebas para poder
// restaurar la tabla sin tocar configuraciones ajenas.
const testActorPrefix = "runtimeconfig-test-"

type configRow struct {
	configJSON []byte
	version    int64
	reason     string
	updatedBy  string
	updatedAt  int64
}

type revisionRow struct {
	version    int64
	configJSON []byte
	reason     string
	updatedBy  string
	createdAt  int64
}

func repositorySetup(t *testing.T) *pgxpool.Pool {
	t.Helper()

	dsn := os.Getenv("TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_URL no configurado")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	for _, name := range []string{"0017_runtime_config.sql", "0020_fiat_ledger_balance.sql"} {
		migration, err := os.ReadFile(filepath.Join(
			"..", "..", "..", "db", "migrations", name,
		))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(migration)); err != nil {
			t.Fatalf("no se pudo aplicar %s: %v", name, err)
		}
	}

	// La tabla de configuración es un singleton: para que Seed y Save sean
	// deterministas se guarda el contenido actual y se restaura al terminar.
	previousConfig, err := snapshotConfig(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	previousRevisions, err := snapshotRevisions(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := pool.Exec(ctx, `DELETE FROM shadow.runtime_config`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM shadow.runtime_config_revisions`); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := restoreSnapshot(cleanupCtx, pool, previousConfig, previousRevisions); err != nil {
			t.Errorf("no se pudo restaurar shadow.runtime_config: %v", err)
		}
	})

	return pool
}

func snapshotConfig(ctx context.Context, pool *pgxpool.Pool) ([]configRow, error) {
	rows, err := pool.Query(ctx, `
		SELECT config_json, version, reason, updated_by, updated_at
		FROM shadow.runtime_config
		ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	snapshot := make([]configRow, 0, 1)
	for rows.Next() {
		var row configRow
		if err := rows.Scan(
			&row.configJSON, &row.version, &row.reason, &row.updatedBy, &row.updatedAt,
		); err != nil {
			return nil, err
		}
		snapshot = append(snapshot, row)
	}
	return snapshot, rows.Err()
}

func snapshotRevisions(ctx context.Context, pool *pgxpool.Pool) ([]revisionRow, error) {
	rows, err := pool.Query(ctx, `
		SELECT version, config_json, reason, updated_by, created_at
		FROM shadow.runtime_config_revisions
		ORDER BY version`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	snapshot := make([]revisionRow, 0)
	for rows.Next() {
		var row revisionRow
		if err := rows.Scan(
			&row.version, &row.configJSON, &row.reason, &row.updatedBy, &row.createdAt,
		); err != nil {
			return nil, err
		}
		snapshot = append(snapshot, row)
	}
	return snapshot, rows.Err()
}

func restoreSnapshot(
	ctx context.Context,
	pool *pgxpool.Pool,
	config []configRow,
	revisions []revisionRow,
) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // el rollback tras commit es inocuo

	if _, err := tx.Exec(ctx, `DELETE FROM shadow.runtime_config_revisions`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM shadow.runtime_config`); err != nil {
		return err
	}

	for _, row := range config {
		if _, err := tx.Exec(ctx, `
			INSERT INTO shadow.runtime_config
				(id, config_json, version, reason, updated_by, updated_at)
			VALUES (1, $1::jsonb, $2, $3, $4, $5)`,
			string(row.configJSON), row.version, row.reason, row.updatedBy, row.updatedAt,
		); err != nil {
			return err
		}
	}
	for _, row := range revisions {
		if _, err := tx.Exec(ctx, `
			INSERT INTO shadow.runtime_config_revisions
				(version, config_json, reason, updated_by, created_at)
			VALUES ($1, $2::jsonb, $3, $4, $5)
			ON CONFLICT (version) DO UPDATE
			SET config_json = EXCLUDED.config_json,
				reason = EXCLUDED.reason,
				updated_by = EXCLUDED.updated_by,
				created_at = EXCLUDED.created_at`,
			row.version, string(row.configJSON), row.reason,
			row.updatedBy, row.createdAt,
		); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func TestRepositorySeedIsIdempotent(t *testing.T) {
	pool := repositorySetup(t)
	repository := &runtimeconfig.Repository{Pool: pool}
	ctx := context.Background()

	if _, _, err := repository.Load(ctx); !errors.Is(err, runtimeconfig.ErrNotFound) {
		t.Fatalf("Load sin fila = %v, quiero ErrNotFound", err)
	}

	config := validConfig()
	now := time.UnixMilli(1_700_000_000_000)
	if err := repository.Seed(ctx, config, now); err != nil {
		t.Fatal(err)
	}

	loaded, version, err := repository.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if version != 1 {
		t.Fatalf("version = %d, quiero 1", version)
	}
	assertConfigEqual(t, loaded, config)

	// La segunda siembra no debe pisar la configuración existente.
	other := config
	other.MaxOpenOffers = 99
	if err := repository.Seed(ctx, other, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	loaded, version, err = repository.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if version != 1 || loaded.MaxOpenOffers != config.MaxOpenOffers {
		t.Fatalf("Seed pisó la configuración: version=%d config=%+v", version, loaded)
	}

	invalid := config
	invalid.Version = 2
	if err := repository.Seed(ctx, invalid, now); !errors.Is(err, runtimeconfig.ErrInvalidConfig) {
		t.Fatalf("Seed inválido = %v, quiero ErrInvalidConfig", err)
	}
	if _, version, err = repository.Load(ctx); err != nil || version != 1 {
		t.Fatalf("Seed inválido alteró la fila: version=%d err=%v", version, err)
	}
}

func TestRepositorySaveIncrementsVersionAndCreatesRevision(t *testing.T) {
	pool := repositorySetup(t)
	repository := &runtimeconfig.Repository{Pool: pool}
	ctx := context.Background()

	config := validConfig()
	now := time.UnixMilli(1_700_000_000_000)
	if err := repository.Seed(ctx, config, now); err != nil {
		t.Fatal(err)
	}

	first := config
	first.MaxOpenOffers = 7
	first.Markets[0].Label = "Bitcoin actualizado"
	firstVersion, err := repository.Save(
		ctx, first, "  ajuste del panel  ", testActorPrefix+"save", now.Add(time.Minute),
	)
	if err != nil {
		t.Fatal(err)
	}
	if firstVersion != 2 {
		t.Fatalf("Save version = %d, quiero 2", firstVersion)
	}

	loaded, version, err := repository.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if version != 2 {
		t.Fatalf("Load version = %d, quiero 2", version)
	}
	assertConfigEqual(t, loaded, first)

	second := first
	second.MaxOpenOffers = 9
	secondVersion, err := repository.Save(
		ctx, second, "segundo ajuste", testActorPrefix+"save-2", now.Add(2*time.Minute),
	)
	if err != nil {
		t.Fatal(err)
	}
	if secondVersion != 3 {
		t.Fatalf("segundo Save version = %d, quiero 3", secondVersion)
	}

	revisions, err := repository.Revisions(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(revisions) != 2 {
		t.Fatalf("revisiones = %d, quiero 2", len(revisions))
	}
	if revisions[0].Version != 3 || revisions[1].Version != 2 {
		t.Fatalf("orden de revisiones = %d, %d",
			revisions[0].Version, revisions[1].Version)
	}
	if revisions[1].Reason != "ajuste del panel" {
		t.Fatalf("reason = %q", revisions[1].Reason)
	}
	if revisions[1].Actor != testActorPrefix+"save" {
		t.Fatalf("actor = %q", revisions[1].Actor)
	}
	if revisions[1].CreatedAt != now.Add(time.Minute).UnixMilli() {
		t.Fatalf("createdAt = %d", revisions[1].CreatedAt)
	}
	assertConfigEqual(t, revisions[1].Config, first)
	assertConfigEqual(t, revisions[0].Config, second)

	limited, err := repository.Revisions(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(limited) != 1 || limited[0].Version != 3 {
		t.Fatalf("Revisions(limit=1) = %+v", limited)
	}
	// Un límite fuera de rango usa el valor por defecto.
	fallback, err := repository.Revisions(ctx, -5)
	if err != nil {
		t.Fatal(err)
	}
	if len(fallback) != 2 {
		t.Fatalf("Revisions(limit=-5) = %d revisiones, quiero 2", len(fallback))
	}

	invalid := second
	invalid.Version = 0
	if _, err := repository.Save(
		ctx, invalid, "no debe guardarse", testActorPrefix+"invalid", now,
	); !errors.Is(err, runtimeconfig.ErrInvalidConfig) {
		t.Fatalf("Save inválido = %v, quiero ErrInvalidConfig", err)
	}
	loaded, version, err = repository.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if version != 3 {
		t.Fatalf("Save inválido cambió la versión a %d", version)
	}
	assertConfigEqual(t, loaded, second)
	revisions, err = repository.Revisions(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(revisions) != 2 {
		t.Fatalf("Save inválido creó revisiones: %d", len(revisions))
	}
}

func TestRepositorySaveCreatesFirstVersion(t *testing.T) {
	pool := repositorySetup(t)
	repository := &runtimeconfig.Repository{Pool: pool}
	ctx := context.Background()

	config := validConfig()
	now := time.UnixMilli(1_700_000_000_000)
	version, err := repository.Save(
		ctx, config, "alta inicial", testActorPrefix+"first", now,
	)
	if err != nil {
		t.Fatal(err)
	}
	if version != 1 {
		t.Fatalf("Save version = %d, quiero 1", version)
	}

	loaded, loadedVersion, err := repository.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if loadedVersion != 1 {
		t.Fatalf("Load version = %d, quiero 1", loadedVersion)
	}
	assertConfigEqual(t, loaded, config)

	revisions, err := repository.Revisions(ctx, runtimeconfig.DefaultRevisionLimit)
	if err != nil {
		t.Fatal(err)
	}
	if len(revisions) != 1 {
		t.Fatalf("revisiones = %d, quiero 1", len(revisions))
	}
	if revisions[0].Version != 1 || revisions[0].Reason != "alta inicial" ||
		revisions[0].Actor != testActorPrefix+"first" {
		t.Fatalf("revisión inesperada: %+v", revisions[0])
	}
}

func TestRepositoryTruncatesMetadata(t *testing.T) {
	pool := repositorySetup(t)
	repository := &runtimeconfig.Repository{Pool: pool}
	ctx := context.Background()

	longReason := strings.Repeat("r", runtimeconfig.MaxReasonLength+50)
	longActor := strings.Repeat("a", runtimeconfig.MaxActorLength+50)
	now := time.UnixMilli(1_700_000_000_000)
	if _, err := repository.Save(
		ctx, validConfig(), "  "+longReason+"  ", longActor, now,
	); err != nil {
		t.Fatal(err)
	}

	revisions, err := repository.Revisions(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(revisions) != 1 {
		t.Fatalf("revisiones = %d, quiero 1", len(revisions))
	}
	if len(revisions[0].Reason) != runtimeconfig.MaxReasonLength {
		t.Fatalf("reason = %d caracteres", len(revisions[0].Reason))
	}
	if len(revisions[0].Actor) != runtimeconfig.MaxActorLength {
		t.Fatalf("actor = %d caracteres", len(revisions[0].Actor))
	}
}

func assertConfigEqual(t *testing.T, got, want runtimeconfig.Config) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("config = %+v, quiero %+v", got, want)
	}
}

func TestRepositoryApplyManualFiatMovementComposesAndRejectsNegative(t *testing.T) {
	pool := repositorySetup(t)
	repository := &runtimeconfig.Repository{Pool: pool}
	ctx := context.Background()
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := pool.Exec(cleanupCtx,
			`DELETE FROM shadow.fiat_ledger WHERE operation_uuid LIKE 'manual:runtimeconfig-test-%'`); err != nil {
			t.Errorf("limpieza del libro fiat: %v", err)
		}
	})
	now := time.UnixMilli(1_700_000_000_000)
	if err := repository.Seed(ctx, validConfig(), now); err != nil {
		t.Fatal(err)
	}

	credit, err := repository.ApplyManualFiatMovement(ctx, runtimeconfig.FiatMovement{
		Key: "manual:runtimeconfig-test-credit", Coin: "BTC_USD",
		Direction: "credit", Amount: 300, Source: "ingreso externo", At: now.UnixMilli(),
	})
	if err != nil || !credit.Applied {
		t.Fatalf("crédito = %+v err=%v", credit, err)
	}
	if credit.Before != 100 || credit.After != 400 || credit.Currency != "USD" {
		t.Fatalf("crédito = %+v", credit)
	}
	loaded, _, err := repository.Load(ctx)
	if err != nil || loaded.Markets[0].FiatBalance != 400 {
		t.Fatalf("saldo tras crédito = %+v err=%v", loaded.Markets[0].FiatBalance, err)
	}

	repeated, err := repository.ApplyManualFiatMovement(ctx, runtimeconfig.FiatMovement{
		Key: "manual:runtimeconfig-test-credit", Coin: "BTC_USD",
		Direction: "credit", Amount: 300, Source: "ingreso externo", At: now.UnixMilli(),
	})
	if err != nil || repeated.Applied {
		t.Fatalf("reintento = %+v err=%v", repeated, err)
	}
	loaded, _, err = repository.Load(ctx)
	if err != nil || loaded.Markets[0].FiatBalance != 400 {
		t.Fatalf("el reintento alteró el saldo = %+v err=%v", loaded.Markets[0].FiatBalance, err)
	}

	debit, err := repository.ApplyManualFiatMovement(ctx, runtimeconfig.FiatMovement{
		Key: "manual:runtimeconfig-test-debit", Coin: "BTC_USD",
		Direction: "debit", Amount: 500, Source: "gasto externo", At: now.UnixMilli(),
	})
	if !errors.Is(err, runtimeconfig.ErrFiatInsufficient) || debit.Before != 400 || debit.After != -100 {
		t.Fatalf("débito insuficiente = %+v err=%v", debit, err)
	}
	loaded, _, err = repository.Load(ctx)
	if err != nil || loaded.Markets[0].FiatBalance != 400 {
		t.Fatalf("el débito rechazado alteró el saldo = %+v err=%v", loaded.Markets[0].FiatBalance, err)
	}
	var ledger int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM shadow.fiat_ledger WHERE operation_uuid = 'manual:runtimeconfig-test-debit'`).Scan(&ledger); err != nil {
		t.Fatal(err)
	}
	if ledger != 0 {
		t.Fatalf("el débito rechazado dejó %d fila(s) en el libro", ledger)
	}

	exact, err := repository.ApplyManualFiatMovement(ctx, runtimeconfig.FiatMovement{
		Key: "manual:runtimeconfig-test-zero", Coin: "BTC_USD",
		Direction: "debit", Amount: 400, Source: "vaciar saldo", At: now.UnixMilli(),
	})
	if err != nil || !exact.Applied || exact.After != 0 {
		t.Fatalf("vaciar saldo = %+v err=%v", exact, err)
	}
	loaded, _, err = repository.Load(ctx)
	if err != nil || loaded.Markets[0].FiatBalance != 0 {
		t.Fatalf("saldo tras vaciar = %+v err=%v", loaded.Markets[0].FiatBalance, err)
	}
}

func TestRepositoryRecordsNegativeOperationAndCoverCreditIdempotently(t *testing.T) {
	pool := repositorySetup(t)
	repository := &runtimeconfig.Repository{Pool: pool}
	ctx := context.Background()
	now := time.UnixMilli(1_700_000_000_000)
	if err := repository.Seed(ctx, validConfig(), now); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := pool.Exec(cleanupCtx,
			`DELETE FROM shadow.fiat_ledger WHERE operation_uuid IN ('order-cover', 'partner-cover:order-cover')`); err != nil {
			t.Errorf("limpieza del libro fiat: %v", err)
		}
	})

	debit, err := repository.RecordOperationFiatResult(
		ctx, "BTC_USD", "order-cover", "sell", 150, "paid", "prueba", now.UnixMilli())
	if err != nil || !debit.Applied || debit.After != -50.5 {
		t.Fatalf("débito = %+v err=%v", debit, err)
	}
	credit, err := repository.ApplyFiatMovementResult(ctx, runtimeconfig.FiatMovement{
		Key: "partner-cover:order-cover", Coin: "BTC_USD", Direction: "credit",
		Amount: 50.5, Source: "cobertura", At: now.UnixMilli(),
	})
	if err != nil || !credit.Applied || credit.After != 0 {
		t.Fatalf("crédito = %+v err=%v", credit, err)
	}
	repeated, err := repository.ApplyFiatMovementResult(ctx, runtimeconfig.FiatMovement{
		Key: "partner-cover:order-cover", Coin: "BTC_USD", Direction: "credit",
		Amount: 50.5, Source: "cobertura", At: now.UnixMilli(),
	})
	if err != nil || repeated.Applied {
		t.Fatalf("crédito repetido = %+v err=%v", repeated, err)
	}
	loaded, _, err := repository.Load(ctx)
	if err != nil || loaded.Markets[0].FiatBalance != 0 {
		t.Fatalf("saldo final = %+v err=%v", loaded.Markets[0].FiatBalance, err)
	}
}

func TestSaveWithOptionsPreservesFiatAndRejectsStaleVersion(t *testing.T) {
	pool := repositorySetup(t)
	repository := &runtimeconfig.Repository{Pool: pool}
	ctx := context.Background()
	now := time.UnixMilli(1_700_000_000_000)
	if err := repository.Seed(ctx, validConfig(), now); err != nil {
		t.Fatal(err)
	}

	incoming := validConfig()
	incoming.MaxOpenOffers = 7
	incoming.Markets[0].FiatBalance = 999
	version, err := repository.SaveWithOptions(ctx, incoming, "edición parcial", "test", now.Add(time.Minute),
		runtimeconfig.SaveOptions{PreserveFiat: true})
	if err != nil {
		t.Fatal(err)
	}
	loaded, loadedVersion, err := repository.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if version != 2 || loadedVersion != 2 || loaded.MaxOpenOffers != 7 {
		t.Fatalf("version=%d/%d max=%d", version, loadedVersion, loaded.MaxOpenOffers)
	}
	if loaded.Markets[0].FiatBalance != 100 {
		t.Fatalf("la escritura parcial pisó el fiat: %v", loaded.Markets[0].FiatBalance)
	}

	explicit := validConfig()
	explicit.Markets[0].FiatBalance = 50
	explicit.MaxOpenOffers = 8
	version, err = repository.SaveWithOptions(ctx, explicit, "edición con fiat", "test", now.Add(2*time.Minute),
		runtimeconfig.SaveOptions{ExpectedVersion: 2})
	if err != nil {
		t.Fatal(err)
	}
	loaded, loadedVersion, err = repository.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if version != 3 || loadedVersion != 3 || loaded.Markets[0].FiatBalance != 50 {
		t.Fatalf("version=%d/%d fiat=%v", version, loadedVersion, loaded.Markets[0].FiatBalance)
	}

	stale := validConfig()
	stale.Markets[0].FiatBalance = 1
	if _, err := repository.SaveWithOptions(ctx, stale, "panel viejo", "test", now.Add(3*time.Minute),
		runtimeconfig.SaveOptions{ExpectedVersion: 2}); !errors.Is(err, runtimeconfig.ErrVersionConflict) {
		t.Fatalf("se esperaba ErrVersionConflict, fue %v", err)
	}
	loaded, loadedVersion, err = repository.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if loadedVersion != 3 || loaded.Markets[0].FiatBalance != 50 {
		t.Fatalf("la versión vieja alteró el fiat: version=%d fiat=%v", loadedVersion, loaded.Markets[0].FiatBalance)
	}
}

func TestRepositoryLoadRoundsFiatNoise(t *testing.T) {
	pool := repositorySetup(t)
	repository := &runtimeconfig.Repository{Pool: pool}
	ctx := context.Background()
	config := validConfig()
	config.Markets[0].FiatBalance = 11.409999999999968
	if err := repository.Seed(ctx, config, time.UnixMilli(1_700_000_000_000)); err != nil {
		t.Fatal(err)
	}
	loaded, _, err := repository.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Markets[0].FiatBalance != 11.41 {
		t.Fatalf("fiat leído = %v", loaded.Markets[0].FiatBalance)
	}
}

func TestRepositoryRecordsFiatBalanceBeforeAfter(t *testing.T) {
	pool := repositorySetup(t)
	repository := &runtimeconfig.Repository{Pool: pool}
	ctx := context.Background()
	now := time.UnixMilli(1_700_000_000_000)
	if err := repository.Seed(ctx, validConfig(), now); err != nil {
		t.Fatal(err)
	}
	const key = "balance-test-movement"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM shadow.fiat_ledger WHERE operation_uuid = $1`, key)
	})
	if _, err := repository.ApplyFiatMovementResult(ctx, runtimeconfig.FiatMovement{
		Key: key, Coin: "BTC_USD", Direction: "credit", Amount: 50,
		Source: "prueba", At: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	var before, after string
	if err := pool.QueryRow(ctx, `
		SELECT balance_before::text, balance_after::text
		FROM shadow.fiat_ledger WHERE operation_uuid = $1`, key,
	).Scan(&before, &after); err != nil {
		t.Fatal(err)
	}
	if before != "100.00000000" || after != "150.00000000" {
		t.Fatalf("before=%s after=%s", before, after)
	}
}
