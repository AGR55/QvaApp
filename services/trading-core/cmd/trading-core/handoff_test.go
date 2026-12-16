package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AGR55/QvaApp/services/shared/decimal"
	"github.com/AGR55/QvaApp/services/trading-core/internal/core"
	"github.com/AGR55/QvaApp/services/trading-core/internal/domain/riskpolicy"
	"github.com/AGR55/QvaApp/services/trading-core/internal/handoff"
	"github.com/AGR55/QvaApp/services/trading-core/internal/magda"
	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/postgres"
)

type fakeHandoffMagda struct {
	mu          sync.Mutex
	createCalls int
	lastCreate  magda.Handoff
	createResp  magda.Handoff
	createErr   error
	getResp     magda.Handoff
	getErr      error
	getCalls    int
}

func (fake *fakeHandoffMagda) CreateHandoff(_ context.Context, item magda.Handoff) (magda.Handoff, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	fake.createCalls++
	fake.lastCreate = item
	if fake.createErr != nil {
		return magda.Handoff{}, fake.createErr
	}
	return fake.createResp, nil
}

func (fake *fakeHandoffMagda) GetHandoff(_ context.Context, _ string) (magda.Handoff, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	fake.getCalls++
	if fake.getErr != nil {
		return magda.Handoff{}, fake.getErr
	}
	return fake.getResp, nil
}

type fakeHandoffRepo struct {
	mu         sync.Mutex
	rows       map[string]postgres.OfferHandoff
	candidates map[string]postgres.OfferHandoffCandidate
}

func (repo *fakeHandoffRepo) Get(_ context.Context, offerUUID string) (postgres.OfferHandoff, error) {
	repo.mu.Lock()
	defer repo.mu.Unlock()
	row, ok := repo.rows[offerUUID]
	if !ok {
		return postgres.OfferHandoff{}, postgres.ErrOfferHandoffNotFound
	}
	return row, nil
}

func (repo *fakeHandoffRepo) Save(_ context.Context, item postgres.OfferHandoff) error {
	repo.mu.Lock()
	defer repo.mu.Unlock()
	if repo.rows == nil {
		repo.rows = map[string]postgres.OfferHandoff{}
	}
	repo.rows[item.OfferUUID] = item
	return nil
}

func (repo *fakeHandoffRepo) UpdateStatus(
	_ context.Context, offerUUID, status, orderUUID, message string, now int64,
) (bool, error) {
	repo.mu.Lock()
	defer repo.mu.Unlock()
	row, ok := repo.rows[offerUUID]
	if !ok || row.Status == status {
		return false, nil
	}
	row.Status = status
	if orderUUID != "" {
		row.OrderUUID = orderUUID
	}
	row.Error = message
	row.UpdatedAt = now
	repo.rows[offerUUID] = row
	return true, nil
}

func (repo *fakeHandoffRepo) Pending(_ context.Context, limit int) ([]postgres.OfferHandoff, error) {
	repo.mu.Lock()
	defer repo.mu.Unlock()
	items := make([]postgres.OfferHandoff, 0)
	for _, row := range repo.rows {
		if row.Status == "pending" {
			items = append(items, row)
		}
		if limit > 0 && len(items) >= limit {
			break
		}
	}
	return items, nil
}

func (repo *fakeHandoffRepo) LatestCandidate(_ context.Context, offerUUID string) (postgres.OfferHandoffCandidate, error) {
	repo.mu.Lock()
	defer repo.mu.Unlock()
	item, ok := repo.candidates[offerUUID]
	if !ok {
		return postgres.OfferHandoffCandidate{}, postgres.ErrOfferHandoffCandidateNotFound
	}
	return item, nil
}

type fakeHandoffExclusions struct {
	mu       sync.Mutex
	excluded map[string]string
	allowed  []string
}

func (fake *fakeHandoffExclusions) ExcludeOffer(_ context.Context, offerUUID, source string, _ int64) error {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.excluded == nil {
		fake.excluded = map[string]string{}
	}
	fake.excluded[offerUUID] = source
	return nil
}

func (fake *fakeHandoffExclusions) AllowOfferBySource(_ context.Context, offerUUID, source string) error {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.excluded[offerUUID] == source {
		delete(fake.excluded, offerUUID)
	}
	fake.allowed = append(fake.allowed, offerUUID)
	return nil
}

func (fake *fakeHandoffExclusions) has(offerUUID string) bool {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	_, ok := fake.excluded[offerUUID]
	return ok
}

func newHandoffTestFixture() (*handoffService, *fakeHandoffMagda, *fakeHandoffRepo, *fakeHandoffExclusions, *int) {
	fakeMagda := &fakeHandoffMagda{createResp: magda.Handoff{OfferUUID: "offer-1", Status: "pending"}}
	repo := &fakeHandoffRepo{
		rows: map[string]postgres.OfferHandoff{},
		candidates: map[string]postgres.OfferHandoffCandidate{
			"offer-1": {
				EventID: "event-1", OfferUUID: "offer-1", Coin: "BANK_CUP", Side: "buy",
				Amount: "50.00000000", Receive: "57500.00000000", Rate: "1150.00000000",
				Reason: "El capital fiat disponible no cubre la operación.", CreatedAt: 100,
			},
		},
	}
	exclusions := &fakeHandoffExclusions{}
	refreshes := 0
	service := newHandoffService(fakeMagda, repo, exclusions,
		func(context.Context) { refreshes++ }, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	service.now = func() time.Time { return time.UnixMilli(1_700_000_000_000) }
	return service, fakeMagda, repo, exclusions, &refreshes
}

func TestHandoffCreatePendingIsIdempotentAndExcludesOffer(t *testing.T) {
	service, fakeMagda, repo, exclusions, refreshes := newHandoffTestFixture()
	ctx := context.Background()
	row, err := service.Create(ctx, "offer-1", string(handoff.ReasonFiatInsufficient))
	if err != nil {
		t.Fatal(err)
	}
	if row.Status != "pending" || fakeMagda.createCalls != 1 || *refreshes == 0 {
		t.Fatalf("row=%+v calls=%d refreshes=%d", row, fakeMagda.createCalls, *refreshes)
	}
	sent := fakeMagda.lastCreate
	if sent.OfferUUID != "offer-1" || sent.Coin != "BANK_CUP" ||
		sent.Amount.Compact() != "50" || sent.Receive.Compact() != "57500" ||
		sent.Rate.Compact() != "1150" || sent.Reason != "fiat_insufficient" ||
		sent.RequestedAmount.Compact() != "50" {
		t.Fatalf("handoff enviado = %+v", sent)
	}
	if !exclusions.has("offer-1") || exclusions.excluded["offer-1"] != postgres.OfferHandoffExclusionSource {
		t.Fatalf("exclusión = %+v", exclusions.excluded)
	}
	again, err := service.Create(ctx, "offer-1", string(handoff.ReasonManual))
	if err != nil {
		t.Fatal(err)
	}
	if again.Status != "pending" || fakeMagda.createCalls != 1 {
		t.Fatalf("segundo create reconsideró: row=%+v calls=%d", again, fakeMagda.createCalls)
	}
	if len(repo.rows) != 1 {
		t.Fatalf("filas = %d", len(repo.rows))
	}
}

func TestHandoffFailedDoesNotExcludeAndAllowsReconsider(t *testing.T) {
	service, fakeMagda, repo, exclusions, _ := newHandoffTestFixture()
	fakeMagda.createResp = magda.Handoff{OfferUUID: "offer-1", Status: "failed", Error: "sin saldo"}
	row, err := service.Create(context.Background(), "offer-1", string(handoff.ReasonFiatInsufficient))
	if err != nil {
		t.Fatal(err)
	}
	if row.Status != "failed" || exclusions.has("offer-1") {
		t.Fatalf("row=%+v excluded=%v", row, exclusions.excluded)
	}
	if repo.rows["offer-1"].Status != "failed" {
		t.Fatalf("repo = %+v", repo.rows["offer-1"])
	}
	// Reintentar el traspaso fallido no vuelve a llamar a Magda ni bloquea la oferta.
	again, err := service.Create(context.Background(), "offer-1", string(handoff.ReasonManual))
	if err != nil || again.Status != "failed" || fakeMagda.createCalls != 1 || exclusions.has("offer-1") {
		t.Fatalf("again=%+v err=%v calls=%d excluded=%v", again, err, fakeMagda.createCalls, exclusions.excluded)
	}
}

func TestHandoffCreateNetworkErrorDoesNotExclude(t *testing.T) {
	service, fakeMagda, repo, exclusions, _ := newHandoffTestFixture()
	fakeMagda.createErr = errors.New("magda caída")
	if _, err := service.Create(context.Background(), "offer-1", string(handoff.ReasonFiatInsufficient)); err == nil {
		t.Fatal("se esperaba error de Magda")
	}
	if exclusions.has("offer-1") || len(repo.rows) != 0 {
		t.Fatalf("no debía excluir ni guardar: rows=%v excluded=%v", repo.rows, exclusions.excluded)
	}
}

func TestHandoffPollUpdatesAppliedAndFailed(t *testing.T) {
	service, fakeMagda, _, exclusions, _ := newHandoffTestFixture()
	ctx := context.Background()
	if _, err := service.Create(ctx, "offer-1", string(handoff.ReasonFiatInsufficient)); err != nil {
		t.Fatal(err)
	}
	var notifications []string
	service.notify = func(_ context.Context, text, _ string) { notifications = append(notifications, text) }

	fakeMagda.getResp = magda.Handoff{OfferUUID: "offer-1", Status: "failed", Error: "La oferta ya no está abierta"}
	if err := service.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if exclusions.has("offer-1") {
		t.Fatal("un traspaso failed debe liberar la oferta para reconsiderarla")
	}
	if len(notifications) != 1 || !strings.Contains(notifications[0], "reconsiderarla") {
		t.Fatalf("notificaciones = %v", notifications)
	}
	if stats := service.Stats(); stats.Failed != 1 || stats.PollErrors != 0 {
		t.Fatalf("stats = %+v", stats)
	}
	if err := service.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(notifications) != 1 {
		t.Fatalf("no debía notificar dos veces: %v", notifications)
	}
}

func TestHandoffPollAppliedKeepsExclusion(t *testing.T) {
	service, fakeMagda, _, exclusions, _ := newHandoffTestFixture()
	ctx := context.Background()
	if _, err := service.Create(ctx, "offer-1", string(handoff.ReasonLimitExceeded)); err != nil {
		t.Fatal(err)
	}
	fakeMagda.getResp = magda.Handoff{OfferUUID: "offer-1", Status: "applied"}
	if err := service.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if !exclusions.has("offer-1") {
		t.Fatal("una oferta aplicada por Magda sigue sin poder aplicarse en QvaApply")
	}
	if stats := service.Stats(); stats.Applied != 1 {
		t.Fatalf("stats = %+v", stats)
	}
}

type fakeMenuSender struct {
	mu         sync.Mutex
	calls      int
	keyboard   NotificationKeyboard
	queuedDone chan struct{}
}

func (sender *fakeMenuSender) Send(context.Context, string, string) error { return nil }

func (sender *fakeMenuSender) SendMenu(_ context.Context, _, _ string, keyboard NotificationKeyboard) error {
	sender.mu.Lock()
	sender.calls++
	sender.keyboard = keyboard
	sender.mu.Unlock()
	select {
	case sender.queuedDone <- struct{}{}:
	default:
	}
	return nil
}

func TestNotifyBlockedHandoffSendsInlineButtonOncePerOffer(t *testing.T) {
	sender := &fakeMenuSender{queuedDone: make(chan struct{}, 4)}
	dispatcher := newNotificationDispatcher(sender, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go dispatcher.Run(ctx)
	consumer := &hunterConsumer{
		notifications:   dispatcher,
		handoff:         &handoffService{},
		blockedNotified: map[string]time.Time{},
	}
	payload := hunterPayload{OfferUUID: "offer-1", Coin: "BANK_CUP", Side: "buy"}
	amount, receive, rate := parseTestDecimal("50"), parseTestDecimal("57500"), parseTestDecimal("1150")
	consumer.notifyBlockedHandoff(ctx, payload, amount, receive, rate,
		handoff.ReasonLimitExceeded, "La operación supera el máximo QUSD permitido.")
	select {
	case <-sender.queuedDone:
	case <-time.After(time.Second):
		t.Fatal("no se encoló el aviso con botón")
	}
	consumer.notifyBlockedHandoff(ctx, payload, amount, receive, rate,
		handoff.ReasonLimitExceeded, "La operación supera el máximo QUSD permitido.")
	time.Sleep(10 * time.Millisecond)
	sender.mu.Lock()
	defer sender.mu.Unlock()
	if sender.calls != 1 {
		t.Fatalf("envíos = %d, quiero 1", sender.calls)
	}
	if len(sender.keyboard) != 1 || len(sender.keyboard[0]) != 1 ||
		sender.keyboard[0][0].Text != "Pasar a Magda" ||
		sender.keyboard[0][0].CallbackData != "handoff:offer-1:limit_exceeded" {
		t.Fatalf("keyboard = %#v", sender.keyboard)
	}
}

func TestNotifyBlockedHandoffSkipsCapitalAndNonCupMarkets(t *testing.T) {
	sender := &fakeMenuSender{queuedDone: make(chan struct{}, 4)}
	dispatcher := newNotificationDispatcher(sender, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go dispatcher.Run(ctx)
	consumer := &hunterConsumer{
		notifications:   dispatcher,
		handoff:         &handoffService{},
		blockedNotified: map[string]time.Time{},
	}
	amount, receive, rate := parseTestDecimal("50"), parseTestDecimal("57500"), parseTestDecimal("1150")
	consumer.notifyBlockedHandoff(ctx,
		hunterPayload{OfferUUID: "offer-capital", Coin: "BANK_CUP", Side: "buy"},
		amount, receive, rate, handoff.ReasonFiatInsufficient,
		"El capital fiat disponible no cubre la operación.")
	consumer.notifyBlockedHandoff(ctx,
		hunterPayload{OfferUUID: "offer-clasica", Coin: "CLASICA", Side: "buy"},
		amount, receive, rate, handoff.ReasonLimitExceeded,
		"La operación supera el máximo QUSD permitido.")
	time.Sleep(20 * time.Millisecond)
	sender.mu.Lock()
	defer sender.mu.Unlock()
	if sender.calls != 0 {
		t.Fatalf("no debía notificar capital ni mercado no CUP: calls=%d", sender.calls)
	}
}

func TestHandoffReasonForResultClassifiesCoreChecks(t *testing.T) {
	result := coreBlockedForTest("fiat_capital")
	if reason, ok := handoffReasonForResult(result); !ok || reason != handoff.ReasonFiatInsufficient {
		t.Fatalf("reason=%q ok=%v", reason, ok)
	}
	result = coreBlockedForTest("daily_volume")
	if reason, ok := handoffReasonForResult(result); !ok || reason != handoff.ReasonLimitExceeded {
		t.Fatalf("reason=%q ok=%v", reason, ok)
	}
}

func parseTestDecimal(value string) decimal.Value {
	return decimal.MustParse(value)
}

func coreBlockedForTest(code string) core.Result {
	return core.Result{
		Kind: "blocked", Allowed: false,
		Reasons: []string{"motivo"},
		Checks:  []riskpolicy.Check{{Code: code, Status: riskpolicy.Fail}},
	}
}

func TestOperationNotifierSendMenuIncludesKeyboard(t *testing.T) {
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/notify" || r.Header.Get("X-Notifier-Token") != "secreto" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		writeJSONForTest(w, http.StatusAccepted, map[string]string{"status": "accepted"})
	}))
	defer server.Close()
	notifier := &operationNotifier{url: server.URL, token: "secreto", http: server.Client()}
	if err := notifier.SendMenu(context.Background(), "texto", "clave", NotificationKeyboard{
		{{Text: "Pasar a Magda", CallbackData: "handoff:offer-1:fiat_insufficient"}},
	}); err != nil {
		t.Fatal(err)
	}
	keyboard, ok := body["keyboard"].([]any)
	if !ok || len(keyboard) != 1 {
		t.Fatalf("body = %#v", body)
	}
	row := keyboard[0].([]any)
	button := row[0].(map[string]any)
	if button["text"] != "Pasar a Magda" || button["callback_data"] != "handoff:offer-1:fiat_insufficient" {
		t.Fatalf("button = %#v", button)
	}
}

func TestHandleHandoffInternalAuthAndResponse(t *testing.T) {
	service, fakeMagda, repo, exclusions, _ := newHandoffTestFixture()
	consumer := &hunterConsumer{
		handoff: service, logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	app := &app{cfg: config{InternalToken: "interno"}, consumer: consumer}
	request := httptest.NewRequest(http.MethodPost, "/internal/handoffs",
		strings.NewReader(`{"offerUuid":"offer-1","reason":"manual"}`))
	request.Header.Set("X-Internal-Token", "interno")
	recorder := httptest.NewRecorder()
	app.handleHandoff(recorder, request)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"status":"pending"`) {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if fakeMagda.createCalls != 1 || !exclusions.has("offer-1") || len(repo.rows) != 1 {
		t.Fatalf("calls=%d excluded=%v rows=%d", fakeMagda.createCalls, exclusions.excluded, len(repo.rows))
	}

	unauthorized := httptest.NewRequest(http.MethodPost, "/internal/handoffs",
		strings.NewReader(`{"offerUuid":"offer-1"}`))
	recorder = httptest.NewRecorder()
	app.handleHandoff(recorder, unauthorized)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("sin token = %d", recorder.Code)
	}
	missing := httptest.NewRequest(http.MethodPost, "/internal/handoffs",
		strings.NewReader(`{"offerUuid":"no-existe","reason":"manual"}`))
	missing.Header.Set("X-Internal-Token", "interno")
	recorder = httptest.NewRecorder()
	app.handleHandoff(recorder, missing)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("candidate inexistente = %d: %s", recorder.Code, recorder.Body.String())
	}
}

func TestHandoffRefreshMakesOfferExcludedInConsumerCache(t *testing.T) {
	service, _, _, _, _ := newHandoffTestFixture()
	consumer := &hunterConsumer{
		excluded: map[string]struct{}{}, excludedAt: time.Now(),
	}
	service.refresh = func(context.Context) {
		consumer.excludedMu.Lock()
		consumer.excluded["offer-1"] = struct{}{}
		consumer.excludedAt = time.Now()
		consumer.excludedMu.Unlock()
	}
	if _, err := service.Create(context.Background(), "offer-1", string(handoff.ReasonFiatInsufficient)); err != nil {
		t.Fatal(err)
	}
	if !consumer.isOfferExcluded(context.Background(), "offer-1") {
		t.Fatal("la oferta traspasada debe quedar excluida en la caché del core")
	}
}

func writeJSONForTest(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
