package postgres_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/postgres"
)

func retentionPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_URL no configurado")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func hasShadowIndex(t *testing.T, pool *pgxpool.Pool, name string) bool {
	t.Helper()
	var exists bool
	if err := pool.QueryRow(context.Background(), `
		SELECT EXISTS (
			SELECT 1 FROM pg_indexes
			WHERE schemaname = 'shadow' AND indexname = $1
		)`, name).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	return exists
}

func retentionPrefix() string {
	return fmt.Sprintf("retention-test-%d", time.Now().UnixNano())
}

func retentionCleanup(t *testing.T, pool *pgxpool.Pool, prefix string) {
	t.Helper()
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM shadow.qvapay_feed_forward_outbox WHERE event_key LIKE $1`, prefix+"%")
		_, _ = pool.Exec(ctx, `DELETE FROM shadow.qvapay_feed_events WHERE event_key LIKE $1`, prefix+"%")
		_, _ = pool.Exec(ctx, `DELETE FROM shadow.core_decisions WHERE event_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(ctx, `DELETE FROM shadow.hunter_events WHERE event_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(ctx, `DELETE FROM shadow.hunter_candidates WHERE offer_uuid LIKE $1`, prefix+"%")
		_, _ = pool.Exec(ctx, `DELETE FROM shadow.hunter_polls WHERE source = 'retention-test'`)
	})
}

func insertHunterEvent(t *testing.T, pool *pgxpool.Pool, eventID, state string, processedAt int64) {
	t.Helper()
	_, err := pool.Exec(context.Background(), `
		INSERT INTO shadow.hunter_events
			(event_id, offer_uuid, coin, side, decision, rate, payload_json,
			 state, available_at, processed_at, created_at)
		VALUES ($1, $2, 'BANK_CUP', 'buy', 'auto_buy', '1', '{}',
		        $3, $4, $4, $4)`,
		eventID, eventID+"-offer", state, processedAt)
	if err != nil {
		t.Fatalf("insertar hunter_event %s: %v", eventID, err)
	}
}

func insertDecision(t *testing.T, pool *pgxpool.Pool, eventID string) {
	t.Helper()
	_, err := pool.Exec(context.Background(), `
		INSERT INTO shadow.core_decisions
			(event_id, offer_uuid, coin, side, hunter_decision, core_kind,
			 allowed, amount, receive, rate, reason, checks_json, created_at)
		VALUES ($1, $2, 'BANK_CUP', 'buy', 'auto_buy', 'apply',
		        true, '1', '1', '1', 'test', '{}', $3)`,
		eventID, eventID+"-offer", time.Now().UnixMilli())
	if err != nil {
		t.Fatalf("insertar decision %s: %v", eventID, err)
	}
}

func TestRetentionDeletesProcessedHunterEventsAndCascadesDecisions(t *testing.T) {
	pool := retentionPool(t)
	ctx := context.Background()
	prefix := retentionPrefix()
	retentionCleanup(t, pool, prefix)
	cutoff := time.Now().Add(-24 * time.Hour).UnixMilli()
	oldProcessed := prefix + "-old-processed"
	oldPending := prefix + "-old-pending"
	newProcessed := prefix + "-new-processed"

	insertHunterEvent(t, pool, oldProcessed, "processed", cutoff-1000)
	insertHunterEvent(t, pool, oldPending, "pending", cutoff-1000)
	insertHunterEvent(t, pool, newProcessed, "processed", cutoff+1000)
	insertDecision(t, pool, oldProcessed)

	repository := postgres.NewRetentionRepository(pool)
	deleted, err := repository.DeleteProcessedHunterEvents(ctx, cutoff, 10)
	if err != nil || deleted < 1 {
		t.Fatalf("deleted=%d err=%v", deleted, err)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM shadow.hunter_events WHERE event_id = $1`, oldProcessed).Scan(&count); err != nil || count != 0 {
		t.Fatalf("evento viejo procesado sigue: %d err=%v", count, err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM shadow.core_decisions WHERE event_id = $1`, oldProcessed).Scan(&count); err != nil || count != 0 {
		t.Fatalf("decisión no cayó por cascada: %d err=%v", count, err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM shadow.hunter_events WHERE event_id = $1`, oldPending).Scan(&count); err != nil || count != 1 {
		t.Fatalf("evento pendiente no debe borrarse: %d err=%v", count, err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM shadow.hunter_events WHERE event_id = $1`, newProcessed).Scan(&count); err != nil || count != 1 {
		t.Fatalf("evento nuevo no debe borrarse: %d err=%v", count, err)
	}
}

func insertPollWithCandidate(t *testing.T, pool *pgxpool.Pool, polledAt, observedAt int64) int64 {
	t.Helper()
	var pollID int64
	if err := pool.QueryRow(context.Background(), `
		INSERT INTO shadow.hunter_polls
			(polled_at, latency_ms, offers, candidates, source)
		VALUES ($1, 1, 1, 1, 'retention-test')
		RETURNING poll_id`, polledAt).Scan(&pollID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO shadow.hunter_candidates
			(poll_id, offer_uuid, coin, side, rate, median, decision, reason, observed_at, source)
		VALUES ($1, $2, 'BANK_CUP', 'buy', '1', '1', 'auto_buy', 'test', $3, 'retention-test')`,
		pollID, fmt.Sprintf("retention-test-candidate-%d", pollID), observedAt); err != nil {
		t.Fatal(err)
	}
	return pollID
}

func TestRetentionDeletesOldCandidatesKeepsNewPoll(t *testing.T) {
	pool := retentionPool(t)
	ctx := context.Background()
	prefix := retentionPrefix()
	retentionCleanup(t, pool, prefix)
	cutoff := time.Now().Add(-24 * time.Hour).Unix()
	pollID := insertPollWithCandidate(t, pool, time.Now().Unix(), cutoff-1000)

	repository := postgres.NewRetentionRepository(pool)
	deleted, err := repository.DeleteHunterCandidatesBefore(ctx, cutoff, 10)
	if err != nil || deleted < 1 {
		t.Fatalf("deleted=%d err=%v", deleted, err)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM shadow.hunter_candidates WHERE poll_id = $1`, pollID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("candidato viejo sigue: %d err=%v", count, err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM shadow.hunter_polls WHERE poll_id = $1`, pollID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("poll nuevo no debe borrarse: %d err=%v", count, err)
	}
}

func TestRetentionDeletesOldPollsCascadesCandidates(t *testing.T) {
	pool := retentionPool(t)
	ctx := context.Background()
	prefix := retentionPrefix()
	retentionCleanup(t, pool, prefix)
	cutoff := time.Now().Add(-24 * time.Hour).Unix()
	pollID := insertPollWithCandidate(t, pool, cutoff-1000, cutoff-1000)

	repository := postgres.NewRetentionRepository(pool)
	deleted, err := repository.DeleteHunterPollsBefore(ctx, cutoff, 10)
	if err != nil || deleted < 1 {
		t.Fatalf("deleted=%d err=%v", deleted, err)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM shadow.hunter_polls WHERE poll_id = $1`, pollID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("poll viejo sigue: %d err=%v", count, err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM shadow.hunter_candidates WHERE poll_id = $1`, pollID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("candidato no cayó por cascada: %d err=%v", count, err)
	}
}

func insertFeedEvent(t *testing.T, pool *pgxpool.Pool, eventKey string, receivedAt int64, delivered bool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO shadow.qvapay_feed_events (event_key, event, payload_json, received_at)
		VALUES ($1, 'p2p.created', '{}', $2)`, eventKey, receivedAt); err != nil {
		t.Fatal(err)
	}
	var deliveredAt any
	if delivered {
		deliveredAt = receivedAt + 1000
	}
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO shadow.qvapay_feed_forward_outbox
			(event_key, payload_json, available_at, delivered_at, created_at)
		VALUES ($1, '{}', $2, $3, $2)`, eventKey, receivedAt, deliveredAt); err != nil {
		t.Fatal(err)
	}
}

func TestRetentionDeletesDeliveredFeedEventsKeepsPending(t *testing.T) {
	pool := retentionPool(t)
	ctx := context.Background()
	prefix := retentionPrefix()
	retentionCleanup(t, pool, prefix)
	cutoff := time.Now().Add(-30 * 24 * time.Hour).UnixMilli()
	oldDelivered := prefix + "-old-delivered"
	oldPending := prefix + "-old-pending"
	newDelivered := prefix + "-new-delivered"

	insertFeedEvent(t, pool, oldDelivered, cutoff-1000, true)
	insertFeedEvent(t, pool, oldPending, cutoff-1000, false)
	insertFeedEvent(t, pool, newDelivered, cutoff+1000, true)

	repository := postgres.NewRetentionRepository(pool)
	deleted, err := repository.DeleteFeedEvents(ctx, cutoff, 10)
	if err != nil || deleted < 1 {
		t.Fatalf("deleted=%d err=%v", deleted, err)
	}
	assertFeedEvent := func(eventKey string, want int) {
		t.Helper()
		var count int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM shadow.qvapay_feed_events WHERE event_key = $1`, eventKey).Scan(&count); err != nil || count != want {
			t.Fatalf("%s feed = %d, quiero %d (err=%v)", eventKey, count, want, err)
		}
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM shadow.qvapay_feed_forward_outbox WHERE event_key = $1`, eventKey).Scan(&count); err != nil || count != want {
			t.Fatalf("%s outbox = %d, quiero %d (err=%v)", eventKey, count, want, err)
		}
	}
	assertFeedEvent(oldDelivered, 0)
	assertFeedEvent(oldPending, 1)
	assertFeedEvent(newDelivered, 1)

	if _, err := pool.Exec(ctx, `UPDATE shadow.qvapay_feed_forward_outbox SET delivered_at = $2 WHERE event_key = $1`, oldPending, cutoff); err != nil {
		t.Fatal(err)
	}
	if deleted, err := repository.DeleteFeedEvents(ctx, cutoff, 10); err != nil || deleted != 1 {
		t.Fatalf("segundo deleted=%d err=%v", deleted, err)
	}
	assertFeedEvent(oldPending, 0)
	assertFeedEvent(newDelivered, 1)
}

func TestRetentionNormalizesHunterEventCreatedAt(t *testing.T) {
	pool := retentionPool(t)
	ctx := context.Background()
	prefix := retentionPrefix()
	retentionCleanup(t, pool, prefix)
	// La base de test es desechable: quitamos cualquier fila en segundos que
	// hayan dejado otros tests para que el lote sea determinista.
	if _, err := pool.Exec(ctx, `
		DELETE FROM shadow.hunter_events
		WHERE created_at > 0 AND created_at < 100000000000`); err != nil {
		t.Fatal(err)
	}
	seconds1 := prefix + "-seconds-1"
	seconds2 := prefix + "-seconds-2"
	millis := prefix + "-millis"
	insertHunterEvent(t, pool, seconds1, "processed", 1_700_000_000)
	insertHunterEvent(t, pool, seconds2, "processed", 1_700_000_001)
	insertHunterEvent(t, pool, millis, "processed", 1_700_000_000_000)

	repository := postgres.NewRetentionRepository(pool)
	normalized, err := repository.NormalizeHunterEventCreatedAt(ctx, 1, 1)
	if err != nil || normalized != 1 {
		t.Fatalf("primer lote = %d, err=%v", normalized, err)
	}
	if got := eventCreatedAt(t, pool, seconds1); got != 1_700_000_000_000 {
		t.Fatalf("seconds1 = %d", got)
	}
	if got := eventCreatedAt(t, pool, seconds2); got != 1_700_000_001 {
		t.Fatalf("seconds2 no debía normalizarse aún: %d", got)
	}
	if got := eventCreatedAt(t, pool, millis); got != 1_700_000_000_000 {
		t.Fatalf("millis cambió: %d", got)
	}

	if normalized, err := repository.NormalizeHunterEventCreatedAt(ctx, 1, 1); err != nil || normalized != 1 {
		t.Fatalf("segundo lote = %d, err=%v", normalized, err)
	}
	if got := eventCreatedAt(t, pool, seconds2); got != 1_700_000_001_000 {
		t.Fatalf("seconds2 = %d", got)
	}
	if normalized, err := repository.NormalizeHunterEventCreatedAt(ctx, 1, 1); err != nil || normalized != 0 {
		t.Fatalf("tercer lote = %d, err=%v", normalized, err)
	}
}

func eventCreatedAt(t *testing.T, pool *pgxpool.Pool, eventID string) int64 {
	t.Helper()
	var value int64
	if err := pool.QueryRow(context.Background(),
		`SELECT created_at FROM shadow.hunter_events WHERE event_id = $1`, eventID).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

// TestRetentionIndexes fija el contrato de la migración 0022: se eliminan los
// índices muertos/duplicados y quedan los que sostienen el claim y la retención.
func TestRetentionIndexes(t *testing.T) {
	pool := retentionPool(t)
	for _, name := range []string{
		"idx_shadow_hunter_candidates_offer",
		"idx_shadow_hunter_candidates_decision",
		"idx_shadow_hunter_events_offer",
		"idx_shadow_hunter_events_due",
		"idx_shadow_hunter_polls_polled",
	} {
		if hasShadowIndex(t, pool, name) {
			t.Fatalf("el índice muerto/duplicado %s sigue existiendo", name)
		}
	}
	for _, name := range []string{
		"idx_shadow_hunter_candidates_observed",
		"idx_shadow_hunter_events_due_created",
		"idx_shadow_hunter_events_processed",
		"idx_shadow_hunter_events_seconds_created",
		"idx_shadow_hunter_polls_polled_at",
		"idx_shadow_qvapay_feed_events_received",
	} {
		if !hasShadowIndex(t, pool, name) {
			t.Fatalf("falta el índice %s", name)
		}
	}
}
