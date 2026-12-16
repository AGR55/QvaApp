package postgres_test

import (
	"context"
	"errors"
	"maps"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AGR55/QvaApp/services/shared/decimal"
	"github.com/AGR55/QvaApp/services/trading-core/internal/core"
	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/postgres"
)

func coreOperationsSetup(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_URL no configurado")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), "TRUNCATE shadow.core_operations"); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func newCoreOperation(t *testing.T, id string, now int64) core.Operation {
	t.Helper()
	operation, err := core.NewOperation(
		id,
		decimal.MustParse("12.5"),
		decimal.MustParse("22500"),
		now,
	)
	if err != nil {
		t.Fatal(err)
	}
	return operation
}

func TestCoreOperationRepositoryCreateGetTransition(t *testing.T) {
	pool := coreOperationsSetup(t)
	repository := postgres.NewCoreOperationRepository(pool)
	ctx := context.Background()

	operation := newCoreOperation(t, "op-1", 100)
	if err := repository.Create(ctx, operation); err != nil {
		t.Fatal(err)
	}

	got, err := repository.Get(ctx, "op-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != operation.ID || got.State != core.StateCreated || got.UpdatedAt != 100 {
		t.Fatalf("operación creada = %+v", got)
	}
	if got.QusdAmount.Cmp(operation.QusdAmount) != 0 ||
		got.FiatAmount.Cmp(operation.FiatAmount) != 0 {
		t.Fatalf("importes alterados: %+v", got)
	}

	reserved, err := repository.Transition(ctx, "op-1", core.StateReserved, 200)
	if err != nil {
		t.Fatal(err)
	}
	if reserved.State != core.StateReserved || reserved.UpdatedAt != 200 {
		t.Fatalf("transición = %+v", reserved)
	}
	persisted, err := repository.Get(ctx, "op-1")
	if err != nil {
		t.Fatal(err)
	}
	if persisted.State != core.StateReserved || persisted.UpdatedAt != 200 {
		t.Fatalf("transición no persistida = %+v", persisted)
	}

	submitted, err := repository.Transition(ctx, "op-1", core.StateSubmitted, 300)
	if err != nil {
		t.Fatal(err)
	}
	if submitted.State != core.StateSubmitted || submitted.UpdatedAt != 300 {
		t.Fatalf("segunda transición = %+v", submitted)
	}
	if submitted.QusdAmount.Cmp(operation.QusdAmount) != 0 ||
		submitted.FiatAmount.Cmp(operation.FiatAmount) != 0 {
		t.Fatalf("importes alterados tras transición: %+v", submitted)
	}

	if _, err := repository.Get(ctx, "op-inexistente"); err == nil {
		t.Fatal("Get aceptó una operación inexistente")
	}
	if _, err := repository.Transition(ctx, "op-inexistente", core.StateReserved, 400); err == nil {
		t.Fatal("Transition aceptó una operación inexistente")
	}
}

func TestCoreOperationRepositoryRejectsInvalidTransitions(t *testing.T) {
	pool := coreOperationsSetup(t)
	repository := postgres.NewCoreOperationRepository(pool)
	ctx := context.Background()

	operation := newCoreOperation(t, "op-invalid", 100)
	if err := repository.Create(ctx, operation); err != nil {
		t.Fatal(err)
	}

	// created solo puede pasar a reserved.
	if _, err := repository.Transition(ctx, "op-invalid", core.StateConfirmed, 200); err == nil {
		t.Fatal("Transition aceptó created -> confirmed")
	}
	if _, err := repository.Transition(ctx, "op-invalid", core.OperationState("teleported"), 200); err == nil {
		t.Fatal("Transition aceptó un estado desconocido")
	}
	if _, err := repository.Transition(ctx, "op-invalid", core.StateCreated, 200); err == nil {
		t.Fatal("Transition aceptó una transición no-op")
	}
	if _, err := repository.Transition(ctx, "op-invalid", core.StateReserved, 99); err == nil {
		t.Fatal("Transition aceptó un timestamp que retrocede")
	}

	persisted, err := repository.Get(ctx, "op-invalid")
	if err != nil {
		t.Fatal(err)
	}
	if persisted.State != core.StateCreated || persisted.UpdatedAt != 100 {
		t.Fatalf("una transición inválida mutó la operación: %+v", persisted)
	}

	invalid := newCoreOperation(t, "op-not-created", 100)
	invalid.State = core.StateConfirmed
	if err := repository.Create(ctx, invalid); err == nil {
		t.Fatal("Create aceptó una operación que no está en created ni reserved")
	}
	if _, err := repository.Get(ctx, "op-not-created"); err == nil {
		t.Fatal("Create persistió una operación con estado inválido")
	}
}

func TestCoreOperationRepositoryRejectsDuplicate(t *testing.T) {
	pool := coreOperationsSetup(t)
	repository := postgres.NewCoreOperationRepository(pool)
	ctx := context.Background()

	operation := newCoreOperation(t, "op-duplicate", 100)
	if err := repository.Create(ctx, operation); err != nil {
		t.Fatal(err)
	}
	duplicate := newCoreOperation(t, "op-duplicate", 200)
	if err := repository.Create(ctx, duplicate); !errors.Is(err, postgres.ErrCoreOperationExists) {
		t.Fatal("Create aceptó un operation_id duplicado")
	}

	persisted, err := repository.Get(ctx, "op-duplicate")
	if err != nil {
		t.Fatal(err)
	}
	if persisted.UpdatedAt != 100 {
		t.Fatalf("el duplicado sobrescribió la operación: %+v", persisted)
	}
}

func TestCoreOperationRepositoryTransitionConflict(t *testing.T) {
	pool := coreOperationsSetup(t)
	repository := postgres.NewCoreOperationRepository(pool)
	ctx := context.Background()

	operation := newCoreOperation(t, "op-conflict", 100)
	if err := repository.Create(ctx, operation); err != nil {
		t.Fatal(err)
	}

	dsn := os.Getenv("TEST_POSTGRES_URL")
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx) //nolint:errcheck

	// La transacción concurrente bloquea la fila. La lectura de Transition no
	// se bloquea (MVCC), pero su UPDATE sí; así reproducimos la carrera entre
	// la lectura de version y el compare-and-swap.
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	var version int
	if err := tx.QueryRow(ctx, `
		SELECT version FROM shadow.core_operations
		WHERE operation_id = $1
		FOR UPDATE`, operation.ID).Scan(&version); err != nil {
		t.Fatal(err)
	}

	result := make(chan error, 1)
	go func() {
		_, transitionErr := repository.Transition(ctx, operation.ID, core.StateReserved, 200)
		result <- transitionErr
	}()

	waitForBlockedCoreOperationUpdate(t, pool)

	// El ganador avanza la versión; el UPDATE pendiente ya no coincide.
	if _, err := tx.Exec(ctx, `
		UPDATE shadow.core_operations
		SET state = $2, updated_at = $3, version = version + 1
		WHERE operation_id = $1`,
		operation.ID, string(core.StateReserved), int64(200),
	); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	if err := <-result; !errors.Is(err, postgres.ErrCoreOperationConflict) {
		t.Fatalf("conflicto = %v, quiero %v", err, postgres.ErrCoreOperationConflict)
	}

	persisted, err := repository.Get(ctx, operation.ID)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.State != core.StateReserved || persisted.UpdatedAt != 200 {
		t.Fatalf("estado tras conflicto = %+v", persisted)
	}
	var persistedVersion int
	if err := pool.QueryRow(ctx, `
		SELECT version FROM shadow.core_operations
		WHERE operation_id = $1`, operation.ID).Scan(&persistedVersion); err != nil {
		t.Fatal(err)
	}
	if persistedVersion != 2 {
		t.Fatalf("version = %d, quiero 2", persistedVersion)
	}
}

func waitForBlockedCoreOperationUpdate(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var blocked int
		err := pool.QueryRow(context.Background(), `
			SELECT count(*)
			FROM pg_stat_activity
			WHERE datname = current_database()
			  AND state = 'active'
			  AND wait_event_type = 'Lock'
			  AND query LIKE '%UPDATE shadow.core_operations%'`).Scan(&blocked)
		if err != nil {
			t.Fatal(err)
		}
		if blocked > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("la actualización optimista no quedó bloqueada")
}

func TestCoreOperationRepositoryCountByState(t *testing.T) {
	pool := coreOperationsSetup(t)
	repository := postgres.NewCoreOperationRepository(pool)
	ctx := context.Background()

	if err := repository.Create(ctx, newCoreOperation(t, "op-created", 100)); err != nil {
		t.Fatal(err)
	}
	if err := repository.Create(ctx, newCoreOperation(t, "op-reserved", 100)); err != nil {
		t.Fatal(err)
	}
	if err := repository.Create(ctx, newCoreOperation(t, "op-submitted", 100)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.Transition(ctx, "op-reserved", core.StateReserved, 110); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.Transition(ctx, "op-submitted", core.StateReserved, 110); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.Transition(ctx, "op-submitted", core.StateSubmitted, 120); err != nil {
		t.Fatal(err)
	}

	counts, err := repository.CountByState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[core.OperationState]int64{
		core.StateCreated:   1,
		core.StateReserved:  1,
		core.StateSubmitted: 1,
	}
	if !maps.Equal(counts, want) {
		t.Fatalf("counts = %v, quiero %v", counts, want)
	}
}

func TestActiveForOfferBloqueaHastaTerminarLaOperacionLocal(t *testing.T) {
	pool := coreOperationsSetup(t)
	repository := postgres.NewCoreOperationRepository(pool)
	ctx := context.Background()
	offer := "offer-active-test"
	for _, query := range []string{
		`DELETE FROM shadow.core_operations WHERE operation_id = 'op-active-test'`,
		`DELETE FROM shadow.core_decisions WHERE event_id = 'op-active-test'`,
		`DELETE FROM shadow.hunter_events WHERE event_id = 'op-active-test'`,
		`DELETE FROM shadow.local_operations WHERE uuid = 'offer-active-test'`,
	} {
		if _, err := pool.Exec(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	operation := newCoreOperation(t, "op-active-test", 100)
	operation.State = core.StateReserved
	if err := repository.CreateReserved(ctx, operation, offer, "buy"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO shadow.hunter_events
			(event_id, offer_uuid, coin, side, decision, rate, payload_json, state, available_at, created_at)
		VALUES ($1, $2, 'BANK_CUP', 'buy', 'auto_buy', '1.1', '{}', 'processed', 1, 100)`,
		operation.ID, offer); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO shadow.core_decisions
			(event_id, offer_uuid, coin, side, hunter_decision, core_kind,
			 allowed, amount, receive, rate, reason, checks_json, created_at)
		VALUES ($1, $2, 'BANK_CUP', 'buy', 'auto_buy', 'apply', true,
			'10', '11', '1.1', 'test', 'null', 100)`, operation.ID, offer); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO shadow.local_operations
			(uuid, offer_type, coin, amount, receive, rate, state, auto_applied,
			 order_uuid, created_at, updated_at)
		VALUES ($1, 'sell', 'BANK_CUP', 10, 11, 1.1, 'applied', true, '', 100, 100)`,
		offer); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM shadow.local_operations WHERE uuid = $1`, offer)
		_, _ = pool.Exec(context.Background(), `DELETE FROM shadow.core_decisions WHERE offer_uuid = $1`, offer)
	})
	if active, err := repository.ActiveForOffer(ctx, offer); err != nil || !active {
		t.Fatalf("con operación applied debe bloquear: active=%v err=%v", active, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE shadow.local_operations SET state='completed' WHERE uuid=$1`, offer); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.Transition(ctx, operation.ID, core.StateSubmitted, 200); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.Transition(ctx, operation.ID, core.StateConfirmed, 300); err != nil {
		t.Fatal(err)
	}
	if active, err := repository.ActiveForOffer(ctx, offer); err != nil || active {
		t.Fatalf("con operación terminada no debe bloquear: active=%v err=%v", active, err)
	}
}

func TestCreateReservedValidaAntesDeEscribir(t *testing.T) {
	repository := &postgres.CoreOperationRepository{}
	operation := newCoreOperation(t, "op-validate", 100)
	operation.State = core.StateReserved
	if err := repository.CreateReserved(context.Background(), operation, "", "buy"); err == nil {
		t.Fatal("sin oferta debe rechazarse")
	}
	if err := repository.CreateReserved(context.Background(), operation, "offer-1", "lateral"); err == nil {
		t.Fatal("un lado inválido debe rechazarse")
	}
	created := operation
	created.State = core.StateConfirmed
	if err := repository.CreateReserved(context.Background(), created, "offer-1", "buy"); err == nil {
		t.Fatal("solo puede reservar una operación en estado reserved")
	}
}

func TestActiveForOfferSinFilaDeDecision(t *testing.T) {
	pool := coreOperationsSetup(t)
	repository := postgres.NewCoreOperationRepository(pool)
	ctx := context.Background()
	operation := newCoreOperation(t, "op-no-decision", 100)
	operation.State = core.StateReserved
	if err := repository.CreateReserved(ctx, operation, "offer-no-decision", "sell"); err != nil {
		t.Fatal(err)
	}
	active, err := repository.ActiveForOffer(ctx, "offer-no-decision")
	if err != nil || !active {
		t.Fatalf("una reserva sin decisión escrita debe bloquear la oferta: active=%v err=%v", active, err)
	}
	usage, err := repository.Usage(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if usage.SellQusdExposure.Format(2) != "12.50" || usage.ActiveOperations.Format(0) != "1" {
		t.Fatalf("uso = sell:%s activas:%s", usage.SellQusdExposure.Format(2), usage.ActiveOperations.Format(0))
	}
	if err := repository.CreateReserved(ctx, operation, "offer-no-decision", "sell"); !errors.Is(err, postgres.ErrCoreOperationExists) {
		t.Fatalf("un duplicado debe reconocerse: %v", err)
	}
}

func TestOfferGuardYRecuperacionDeDecision(t *testing.T) {
	pool := coreOperationsSetup(t)
	repository := postgres.NewCoreOperationRepository(pool)
	events := postgres.NewHunterEventRepository(pool)
	ctx := context.Background()
	const eventID, offer = "op-guard", "offer-guard"
	for _, query := range []string{
		`DELETE FROM shadow.core_operations WHERE operation_id = 'op-guard'`,
		`DELETE FROM shadow.core_decisions WHERE event_id = 'op-guard'`,
		`DELETE FROM shadow.hunter_events WHERE event_id = 'op-guard'`,
	} {
		if _, err := pool.Exec(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	guard, err := repository.OfferGuard(ctx, eventID, offer)
	if err != nil || guard.EventExists || guard.OfferActive {
		t.Fatalf("guarda inicial = %+v err=%v", guard, err)
	}
	operation := newCoreOperation(t, eventID, 100)
	operation.State = core.StateReserved
	if err := repository.CreateReserved(ctx, operation, offer, "buy"); err != nil {
		t.Fatal(err)
	}
	guard, err = repository.OfferGuard(ctx, eventID, offer)
	if err != nil || !guard.EventExists || !guard.OfferActive {
		t.Fatalf("guarda con reserva = %+v err=%v", guard, err)
	}
	if written, err := repository.DecisionExists(ctx, eventID); err != nil || written {
		t.Fatalf("la decisión aún no debe existir: %v %v", written, err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO shadow.hunter_events
			(event_id, offer_uuid, coin, side, decision, rate, payload_json, state, available_at, created_at)
		VALUES ($1, $2, 'BANK_CUP', 'buy', 'auto_buy', '1', '{}', 'claimed', 1, 1)`, eventID, offer); err != nil {
		t.Fatal(err)
	}
	if err := events.MarkProcessed(ctx, eventID, 200); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := pool.QueryRow(ctx, `SELECT state FROM shadow.hunter_events WHERE event_id=$1`, eventID).Scan(&state); err != nil || state != "processed" {
		t.Fatalf("estado = %q err=%v", state, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE shadow.hunter_events SET state='claimed' WHERE event_id=$1`, eventID); err != nil {
		t.Fatal(err)
	}
	if reset, err := events.ResetClaimed(ctx, 300); err != nil || reset < 1 {
		t.Fatalf("reset = %d err=%v", reset, err)
	}
}

func TestClaimOrInsertReclamaSinDuplicar(t *testing.T) {
	pool := coreOperationsSetup(t)
	events := postgres.NewHunterEventRepository(pool)
	ctx := context.Background()
	const eventID, offer = "op-ingest", "offer-ingest"
	for _, query := range []string{
		`DELETE FROM shadow.core_operations WHERE operation_id = 'op-ingest'`,
		`DELETE FROM shadow.core_decisions WHERE event_id = 'op-ingest'`,
		`DELETE FROM shadow.hunter_events WHERE event_id = 'op-ingest'`,
	} {
		if _, err := pool.Exec(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	event := postgres.HunterEvent{EventID: eventID, PayloadJSON: `{"offerUuid":"offer-ingest"}`, Attempts: 1}
	claimed, err := events.ClaimOrInsert(ctx, event, offer, "BANK_CUP", "buy", "auto_buy", "1200", "ingest", 100)
	if err != nil || !claimed {
		t.Fatalf("primer claim = %v err=%v", claimed, err)
	}
	if claimed, err := events.ClaimOrInsert(ctx, event, offer, "BANK_CUP", "buy", "auto_buy", "1200", "ingest", 200); err != nil || claimed {
		t.Fatalf("un evento ya reclamado no debe reclamarse: %v err=%v", claimed, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE shadow.hunter_events SET state='pending' WHERE event_id=$1`, eventID); err != nil {
		t.Fatal(err)
	}
	if claimed, err := events.ClaimOrInsert(ctx, event, offer, "BANK_CUP", "buy", "auto_buy", "1200", "ingest", 300); err != nil || !claimed {
		t.Fatalf("un evento pendiente debe reclamarse: %v err=%v", claimed, err)
	}
}

func TestGuardAndUsageCombinaGuardaYUso(t *testing.T) {
	pool := coreOperationsSetup(t)
	repository := postgres.NewCoreOperationRepository(pool)
	ctx := context.Background()
	operation := newCoreOperation(t, "op-combined", 100)
	operation.State = core.StateReserved
	if err := repository.CreateReserved(ctx, operation, "offer-combined", "sell"); err != nil {
		t.Fatal(err)
	}
	confirmed := newCoreOperation(t, "op-daily", 150)
	confirmed.State = core.StateReserved
	if err := repository.CreateReserved(ctx, confirmed, "offer-daily", "buy"); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.SubmitReserved(ctx, "op-daily", 200); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.Transition(ctx, "op-daily", core.StateConfirmed, 300); err != nil {
		t.Fatal(err)
	}
	guard, usage, err := repository.GuardAndUsage(ctx, "op-combined", "offer-combined", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !guard.EventExists || !guard.OfferActive {
		t.Fatalf("guarda = %+v", guard)
	}
	if usage.SellQusdExposure.Format(2) != "12.50" || usage.ActiveOperations.Format(0) != "1" {
		t.Fatalf("uso = sell:%s activas:%s", usage.SellQusdExposure.Format(2), usage.ActiveOperations.Format(0))
	}
	if usage.DailyAppliedQusd.Format(2) != "12.50" {
		t.Fatalf("volumen diario = %s", usage.DailyAppliedQusd.Format(2))
	}
	separate, err := repository.OfferGuard(ctx, "op-combined", "offer-combined")
	if err != nil || separate != guard {
		t.Fatalf("la consulta combinada difiere de OfferGuard: %+v vs %+v err=%v", guard, separate, err)
	}
}

func TestSubmitReservedTransicionaUnaSolaVez(t *testing.T) {
	pool := coreOperationsSetup(t)
	repository := postgres.NewCoreOperationRepository(pool)
	ctx := context.Background()
	operation := newCoreOperation(t, "op-submit", 100)
	operation.State = core.StateReserved
	if err := repository.CreateReserved(ctx, operation, "offer-submit", "buy"); err != nil {
		t.Fatal(err)
	}
	submitted, err := repository.SubmitReserved(ctx, "op-submit", 200)
	if err != nil || !submitted {
		t.Fatalf("submit = %v err=%v", submitted, err)
	}
	persisted, err := repository.Get(ctx, "op-submit")
	if err != nil || persisted.State != core.StateSubmitted {
		t.Fatalf("estado = %s err=%v", persisted.State, err)
	}
	if submitted, err := repository.SubmitReserved(ctx, "op-submit", 300); err != nil || submitted {
		t.Fatalf("no debe transicionar dos veces: %v err=%v", submitted, err)
	}
}

func TestGuardAndUsageReturnsCommittedFiatUntilLedgerDebitExists(t *testing.T) {
	pool := coreOperationsSetup(t)
	repository := postgres.NewCoreOperationRepository(pool)
	ctx := context.Background()
	const offerUUID = "offer-committed-test"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM shadow.fiat_ledger WHERE operation_uuid = $1`, offerUUID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM shadow.local_operations WHERE uuid = $1`, offerUUID)
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO shadow.local_operations
			(uuid, offer_type, coin, amount, receive, rate, state, auto_applied, created_at, updated_at)
		VALUES ($1, 'sell', 'BANK_CUP', 10, 100, 10, 'applied', true, 1, 1)`,
		offerUUID); err != nil {
		t.Fatal(err)
	}
	_, usage, err := repository.GuardAndUsage(ctx, "event-committed", "other-offer", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if usage.CommittedFiat["BANK_CUP"].Cmp(decimal.MustParse("100")) != 0 ||
		usage.CommittedOperations["BANK_CUP"] != 1 {
		t.Fatalf("fiat comprometido = %+v", usage)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO shadow.fiat_ledger
			(operation_uuid, coin, direction, amount, source, created_at)
		VALUES ($1, 'BANK_CUP', 'debit', 100, 'prueba', 2)`, offerUUID); err != nil {
		t.Fatal(err)
	}
	_, usage, err = repository.GuardAndUsage(ctx, "event-committed", "other-offer", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if usage.CommittedFiat["BANK_CUP"].Sign() != 0 || usage.CommittedOperations["BANK_CUP"] != 0 {
		t.Fatalf("el débito ya registrado no debe seguir comprometido: %+v", usage)
	}
}

func TestGuardAndUsageCountsReservedCoreOperationAsCommittedFiat(t *testing.T) {
	pool := coreOperationsSetup(t)
	repository := postgres.NewCoreOperationRepository(pool)
	ctx := context.Background()
	const eventID, offerUUID = "event-reserved-committed", "offer-reserved-committed"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM shadow.fiat_ledger WHERE operation_uuid = $1`, offerUUID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM shadow.core_operations WHERE operation_id = $1`, eventID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM shadow.hunter_events WHERE event_id = $1`, eventID)
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO shadow.hunter_events
			(event_id, offer_uuid, coin, side, decision, rate, payload_json,
			 state, attempts, available_at, created_at)
		VALUES ($1, $2, 'BANK_CUP', 'buy', 'auto_buy', '1', '{}', 'claimed', 1, 1, 1)`,
		eventID, offerUUID); err != nil {
		t.Fatal(err)
	}
	operation, err := core.NewOperation(eventID, decimal.MustParse("10"), decimal.MustParse("50"), 1)
	if err != nil {
		t.Fatal(err)
	}
	operation.State = core.StateReserved
	if err := repository.CreateReserved(ctx, operation, offerUUID, "buy"); err != nil {
		t.Fatal(err)
	}
	_, usage, err := repository.GuardAndUsage(ctx, "other-event", "other-offer", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if usage.CommittedFiat["BANK_CUP"].Cmp(decimal.MustParse("50")) != 0 ||
		usage.CommittedOperations["BANK_CUP"] != 1 {
		t.Fatalf("una reserva debe contar como fiat comprometido: %+v", usage)
	}
	if submitted, err := repository.SubmitReserved(ctx, eventID, 2); err != nil || !submitted {
		t.Fatalf("submit = %v err=%v", submitted, err)
	}
	if _, err := repository.Transition(ctx, eventID, core.StateConfirmed, 3); err != nil {
		t.Fatal(err)
	}
	_, usage, err = repository.GuardAndUsage(ctx, "other-event", "other-offer", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if usage.CommittedFiat["BANK_CUP"].Cmp(decimal.MustParse("50")) != 0 {
		t.Fatalf("una confirmada sin local_operation debe seguir comprometida: %+v", usage)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO shadow.fiat_ledger
			(operation_uuid, coin, direction, amount, source, created_at)
		VALUES ($1, 'BANK_CUP', 'debit', 50, 'prueba', 2)`, offerUUID); err != nil {
		t.Fatal(err)
	}
	_, usage, err = repository.GuardAndUsage(ctx, "other-event", "other-offer", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if usage.CommittedFiat["BANK_CUP"].Sign() != 0 {
		t.Fatalf("un débito ya registrado no debe seguir comprometido: %+v", usage)
	}
}
