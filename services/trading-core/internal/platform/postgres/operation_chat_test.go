package postgres_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/postgres"
)

func operationChatCleanup(t *testing.T, pool *pgxpool.Pool, uuid string) {
	t.Helper()
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM shadow.operation_chat_state WHERE operation_uuid = $1`, uuid)
		_, _ = pool.Exec(ctx, `DELETE FROM shadow.local_operations WHERE uuid = $1`, uuid)
	})
}

func operationChatFixture(t *testing.T, pool *pgxpool.Pool) (string, *postgres.OperationChatRepository) {
	t.Helper()
	uuid := fmt.Sprintf("chat-test-%d", time.Now().UnixNano())
	local := postgres.NewLocalOperationRepository(pool)
	if err := local.Upsert(context.Background(), postgres.LocalOperation{
		UUID: uuid, OfferType: "sell", Coin: "BANK_CUP", State: "applied",
		Amount: 10, Receive: 10000, Rate: 1000,
		OrderUUID: "order-1", CounterpartyID: "peer-1",
		CreatedAt: time.Now().Add(-time.Minute).UnixMilli(),
		UpdatedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	operationChatCleanup(t, pool, uuid)
	return uuid, postgres.NewOperationChatRepository(pool)
}

func TestOperationChatStateIdempotency(t *testing.T) {
	pool := retentionPool(t)
	ctx := context.Background()
	uuid, repository := operationChatFixture(t, pool)
	now := time.Now().UnixMilli()

	if err := repository.EnsureChatState(ctx, uuid, now-60_000, now); err != nil {
		t.Fatal(err)
	}
	state, err := repository.ChatState(ctx, uuid)
	if err != nil {
		t.Fatal(err)
	}
	if state.LastMessageAt != now-60_000 {
		t.Fatalf("cursor inicial = %d", state.LastMessageAt)
	}

	if err := repository.MarkStartNotice(ctx, uuid, now); err != nil {
		t.Fatal(err)
	}
	if err := repository.MarkPaymentNotice(ctx, uuid, now+1); err != nil {
		t.Fatal(err)
	}
	if err := repository.MarkRatingNotice(ctx, uuid, now+2); err != nil {
		t.Fatal(err)
	}
	state, err = repository.ChatState(ctx, uuid)
	if err != nil {
		t.Fatal(err)
	}
	if state.StartNoticeAt != now || state.PaymentNoticeAt != now+1 || state.RatingNoticeAt != now+2 {
		t.Fatalf("avisos = %+v", state)
	}

	if err := repository.AdvanceChatMessages(ctx, uuid, now+10, "m-2", now+20); err != nil {
		t.Fatal(err)
	}
	if err := repository.AdvanceChatMessages(ctx, uuid, now+5, "m-1", now+21); err != nil {
		t.Fatal(err)
	}
	state, _ = repository.ChatState(ctx, uuid)
	if state.LastMessageAt != now+10 || state.LastMessageID != "m-2" {
		t.Fatalf("cursor retrocedió: %+v", state)
	}
}

func TestOperationChatCancelClaimIsExclusive(t *testing.T) {
	pool := retentionPool(t)
	ctx := context.Background()
	uuid, repository := operationChatFixture(t, pool)
	now := time.Now().UnixMilli()
	if err := repository.EnsureChatState(ctx, uuid, now-60_000, now); err != nil {
		t.Fatal(err)
	}

	claimed, err := repository.ClaimChatCancel(ctx, uuid, now, time.Minute)
	if err != nil || !claimed {
		t.Fatalf("primer claim = %v, err=%v", claimed, err)
	}
	claimed, err = repository.ClaimChatCancel(ctx, uuid, now+1_000, time.Minute)
	if err != nil || claimed {
		t.Fatalf("claim durante cooldown = %v, err=%v", claimed, err)
	}
	claimed, err = repository.ClaimChatCancel(ctx, uuid, now+61_000, time.Minute)
	if err != nil || !claimed {
		t.Fatalf("claim tras cooldown = %v, err=%v", claimed, err)
	}
	if err := repository.ConfirmChatCancel(ctx, uuid, now+61_000); err != nil {
		t.Fatal(err)
	}
	claimed, err = repository.ClaimChatCancel(ctx, uuid, now+200_000, time.Minute)
	if err != nil || claimed {
		t.Fatalf("una cancelación confirmada no se repite: %v, err=%v", claimed, err)
	}
}

func TestOperationChatClearCancel(t *testing.T) {
	pool := retentionPool(t)
	ctx := context.Background()
	uuid, repository := operationChatFixture(t, pool)
	now := time.Now().UnixMilli()
	if err := repository.EnsureChatState(ctx, uuid, now-60_000, now); err != nil {
		t.Fatal(err)
	}
	claimed, err := repository.ClaimChatCancel(ctx, uuid, now, time.Minute)
	if err != nil || !claimed {
		t.Fatalf("claim=%v err=%v", claimed, err)
	}
	if err := repository.MarkCancelReply(ctx, uuid, now); err != nil {
		t.Fatal(err)
	}
	if err := repository.ClearChatCancel(ctx, uuid, now+1_000); err != nil {
		t.Fatal(err)
	}
	state, err := repository.ChatState(ctx, uuid)
	if err != nil {
		t.Fatal(err)
	}
	if state.CancelRequestedAt != 0 || state.CancelReplyAt != 0 {
		t.Fatalf("el estado pendiente no se limpió: %+v", state)
	}
}

func TestOperationChatListIncludesActiveAndRecentCompleted(t *testing.T) {
	pool := retentionPool(t)
	ctx := context.Background()
	uuid, repository := operationChatFixture(t, pool)
	now := time.Now()

	operations, err := repository.ListWatchOperations(ctx, now.Add(-time.Hour).UnixMilli(), 200)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, operation := range operations {
		if operation.UUID == uuid {
			found = true
			if operation.CounterpartyID != "peer-1" || operation.OrderUUID != "order-1" {
				t.Fatalf("operación = %+v", operation)
			}
		}
	}
	if !found {
		t.Fatal("la operación activa no aparece en la lista")
	}

	if _, err := pool.Exec(ctx, `UPDATE shadow.local_operations SET state = 'completed', updated_at = $2 WHERE uuid = $1`, uuid, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	operations, err = repository.ListWatchOperations(ctx, now.Add(-time.Hour).UnixMilli(), 200)
	if err != nil {
		t.Fatal(err)
	}
	found = false
	for _, operation := range operations {
		if operation.UUID == uuid {
			found = true
		}
	}
	if !found {
		t.Fatal("la operación completada reciente debe pedir valoración")
	}

	if err := repository.EnsureChatState(ctx, uuid, now.Add(-time.Minute).UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := repository.MarkRatingNotice(ctx, uuid, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	operations, err = repository.ListWatchOperations(ctx, now.Add(-time.Hour).UnixMilli(), 200)
	if err != nil {
		t.Fatal(err)
	}
	for _, operation := range operations {
		if operation.UUID == uuid {
			t.Fatal("una valoración ya enviada no debe volver a listarse")
		}
	}
}
