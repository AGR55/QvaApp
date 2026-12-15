package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/AGR55/QvaApp/services/trading-core/internal/edge"
	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/postgres"
	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/qvapay"
)

type fakeChatStates struct {
	operations []postgres.ChatWatchOperation
	states     map[string]*postgres.OperationChatState
	claims     int
}

func newFakeChatStates() *fakeChatStates {
	return &fakeChatStates{states: make(map[string]*postgres.OperationChatState)}
}

func (fake *fakeChatStates) ListWatchOperations(context.Context, int64, int) ([]postgres.ChatWatchOperation, error) {
	return fake.operations, nil
}

func (fake *fakeChatStates) EnsureChatState(_ context.Context, uuid string, baseline, _ int64) error {
	if fake.states[uuid] == nil {
		fake.states[uuid] = &postgres.OperationChatState{OperationUUID: uuid, LastMessageAt: baseline}
	}
	return nil
}

func (fake *fakeChatStates) ChatState(_ context.Context, uuid string) (postgres.OperationChatState, error) {
	if state := fake.states[uuid]; state != nil {
		return *state, nil
	}
	return postgres.OperationChatState{OperationUUID: uuid}, nil
}

func (fake *fakeChatStates) MarkStartNotice(_ context.Context, uuid string, now int64) error {
	fake.state(uuid).StartNoticeAt = now
	return nil
}

func (fake *fakeChatStates) MarkPaymentNotice(_ context.Context, uuid string, now int64) error {
	fake.state(uuid).PaymentNoticeAt = now
	return nil
}

func (fake *fakeChatStates) MarkRatingNotice(_ context.Context, uuid string, now int64) error {
	fake.state(uuid).RatingNoticeAt = now
	return nil
}

func (fake *fakeChatStates) MarkCancelReply(_ context.Context, uuid string, now int64) error {
	fake.state(uuid).CancelReplyAt = now
	return nil
}

func (fake *fakeChatStates) AdvanceChatMessages(_ context.Context, uuid string, at int64, id string, _ int64) error {
	state := fake.state(uuid)
	if at >= state.LastMessageAt {
		state.LastMessageAt, state.LastMessageID = at, id
	}
	return nil
}

func (fake *fakeChatStates) ClaimChatCancel(_ context.Context, uuid string, now int64, cooldown time.Duration) (bool, error) {
	state := fake.state(uuid)
	if state.CancelConfirmedAt != 0 {
		return false, nil
	}
	if state.CancelRequestedAt != 0 && now-state.CancelRequestedAt <= cooldown.Milliseconds() {
		return false, nil
	}
	state.CancelRequestedAt = now
	fake.claims++
	return true, nil
}

func (fake *fakeChatStates) ConfirmChatCancel(_ context.Context, uuid string, now int64) error {
	state := fake.state(uuid)
	state.CancelConfirmedAt = now
	state.CancelRequestedAt = now
	return nil
}

func (fake *fakeChatStates) ClearChatCancel(_ context.Context, uuid string, _ int64) error {
	state := fake.state(uuid)
	state.CancelRequestedAt = 0
	state.CancelReplyAt = 0
	return nil
}

func (fake *fakeChatStates) state(uuid string) *postgres.OperationChatState {
	if fake.states[uuid] == nil {
		fake.states[uuid] = &postgres.OperationChatState{OperationUUID: uuid}
	}
	return fake.states[uuid]
}

type fakeChatReader struct {
	offer    qvapay.Offer
	offerErr error
	user     qvapay.User
	userErr  error
}

func (fake *fakeChatReader) Offer(context.Context, string) (qvapay.Offer, error) {
	return fake.offer, fake.offerErr
}

func (fake *fakeChatReader) User(context.Context) (qvapay.User, error) {
	return fake.user, fake.userErr
}

type fakeLiveChat struct {
	messages  []qvapay.ChatMessage
	sent      []string
	sendErr   error
	chatErr   error
	chatCalls int
}

func (fake *fakeLiveChat) Chat(context.Context, string, string) ([]qvapay.ChatMessage, error) {
	fake.chatCalls++
	if fake.chatErr != nil {
		return nil, fake.chatErr
	}
	return fake.messages, nil
}

func (fake *fakeLiveChat) SendChat(_ context.Context, _, _, text string) (qvapay.ChatMessage, error) {
	if fake.sendErr != nil {
		return qvapay.ChatMessage{}, fake.sendErr
	}
	fake.sent = append(fake.sent, text)
	return qvapay.ChatMessage{ID: fmt.Sprintf("sent-%d", len(fake.sent))}, nil
}

func (fake *fakeLiveChat) count(text string) int {
	count := 0
	for _, sent := range fake.sent {
		if sent == text {
			count++
		}
	}
	return count
}

func (fake *fakeLiveChat) has(text string) bool {
	for _, sent := range fake.sent {
		if strings.Contains(sent, text) {
			return true
		}
	}
	return false
}

type fakeChatMutator struct {
	calls int
	err   error
}

func (fake *fakeChatMutator) Cancel(context.Context, string, string) (qvapay.MutationResult, error) {
	fake.calls++
	return qvapay.MutationResult{StatusCode: 200}, fake.err
}

type fakeChatLocalOps struct {
	state string
	calls int
}

func (fake *fakeChatLocalOps) SetState(_ context.Context, _, state string, _ int64) error {
	fake.state, fake.calls = state, fake.calls+1
	return nil
}

type fakeChatExclusions struct{ calls int }

func (fake *fakeChatExclusions) ExcludeOffer(context.Context, string, string, int64) error {
	fake.calls++
	return nil
}

type fakeChatRecorder struct{ actions []string }

func (fake *fakeChatRecorder) Record(_ context.Context, action, _ string, _ []byte, _ string, _ int64) error {
	fake.actions = append(fake.actions, action)
	return nil
}

func (fake *fakeChatRecorder) has(action string) bool {
	for _, item := range fake.actions {
		if item == action {
			return true
		}
	}
	return false
}

type fakeChatMessageStore struct{ saved int }

func (fake *fakeChatMessageStore) SaveMessage(context.Context, edge.ChatMessage) error {
	fake.saved++
	return nil
}

type fakeChatNotifier struct{ sent []string }

func (fake *fakeChatNotifier) Send(_ context.Context, text, _ string) error {
	fake.sent = append(fake.sent, text)
	return nil
}

func (fake *fakeChatNotifier) has(text string) bool {
	for _, sent := range fake.sent {
		if strings.Contains(sent, text) {
			return true
		}
	}
	return false
}

type chatWatcherFixture struct {
	watcher    *operationChatWatcher
	states     *fakeChatStates
	reader     *fakeChatReader
	chat       *fakeLiveChat
	mutations  *fakeChatMutator
	localOps   *fakeChatLocalOps
	exclusions *fakeChatExclusions
	recorder   *fakeChatRecorder
	messages   *fakeChatMessageStore
	now        time.Time
}

func newChatWatcherFixture(t *testing.T) *chatWatcherFixture {
	t.Helper()
	now := time.Date(2026, 12, 12, 16, 0, 0, 0, time.UTC)
	fixture := &chatWatcherFixture{
		states:     newFakeChatStates(),
		reader:     &fakeChatReader{user: qvapay.User{UUID: "me"}},
		chat:       &fakeLiveChat{},
		mutations:  &fakeChatMutator{},
		localOps:   &fakeChatLocalOps{},
		exclusions: &fakeChatExclusions{},
		recorder:   &fakeChatRecorder{},
		messages:   &fakeChatMessageStore{},
		now:        now,
	}
	fixture.watcher = newOperationChatWatcher(
		fixture.reader, fixture.chat, fixture.mutations, fixture.states,
		fixture.localOps, fixture.exclusions, fixture.recorder, fixture.messages,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	fixture.watcher.now = func() time.Time { return fixture.now }
	fixture.watcher.autoCancel = true
	return fixture
}

func (fixture *chatWatcherFixture) operation(state string) postgres.ChatWatchOperation {
	return postgres.ChatWatchOperation{
		UUID: "offer-1", OfferType: "sell", Coin: "BANK_CUP", State: state,
		CounterpartyID: "peer", CreatedAt: fixture.now.Add(-5 * time.Minute).UnixMilli(),
		UpdatedAt: fixture.now.Add(-time.Minute).UnixMilli(),
	}
}

func TestCancelIntent(t *testing.T) {
	cases := []struct {
		text string
		want bool
	}{
		{"cancelar", true},
		{"Quiero cancelar la operación", true},
		{"CÁNCELALA por favor", true},
		{"no canceles", false},
		{"no quiero cancelar", false},
		{"sin cancelar", false},
		{"no voy a pagar", true},
		{"no puedo pagar", true},
		{"ya pagué", false},
		{"anular", true},
		{"me arrepiento", true},
		{"¿cómo funciona la cancelación?", true},
		{"", false},
	}
	for _, testCase := range cases {
		if got := cancelIntent(testCase.text); got != testCase.want {
			t.Errorf("cancelIntent(%q) = %v, quiero %v", testCase.text, got, testCase.want)
		}
	}
}

func TestResolveChatOrderParaCreadorFlexible(t *testing.T) {
	offer := qvapay.Offer{
		User: json.RawMessage(`{"uuid":"me"}`),
		Orders: []qvapay.OfferOrder{{
			UUID: "order-a", Taker: json.RawMessage(`{"uuid":"peer"}`),
		}},
	}
	if got := resolveChatOrder(offer, "me"); got != "order-a" {
		t.Fatalf("orden = %q, quiero order-a", got)
	}
	if got := resolveChatCounterparty(offer, "order-a", "me"); got != "peer" {
		t.Fatalf("contraparte = %q, quiero peer", got)
	}
}

func TestWatcherNoTocaOfertaFlexibleSinOrden(t *testing.T) {
	fixture := newChatWatcherFixture(t)
	fixture.reader.offer = qvapay.Offer{
		Status: "processing", User: json.RawMessage(`{"uuid":"peer"}`),
		Orders: []qvapay.OfferOrder{
			{UUID: "order-a", Taker: json.RawMessage(`{"uuid":"otro-1"}`)},
			{UUID: "order-b", Taker: json.RawMessage(`{"uuid":"otro-2"}`)},
		},
	}
	operation := fixture.operation("applied")
	operation.OrderUUID = ""
	fixture.chat.messages = []qvapay.ChatMessage{{
		ID: "m-1", PeerID: "peer", CreatedAt: fixture.now.Add(-time.Minute).UnixMilli(),
		Message: "cancelar",
	}}

	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if fixture.mutations.calls != 0 {
		t.Fatalf("no debe cancelar el padre flexible: calls=%d", fixture.mutations.calls)
	}
	if len(fixture.chat.sent) != 0 {
		t.Fatalf("no debe escribir en el chat padre: %v", fixture.chat.sent)
	}
}

func TestWatcherReflejaCancelacionRemota(t *testing.T) {
	fixture := newChatWatcherFixture(t)
	fixture.reader.offer = qvapay.Offer{Status: "cancelled", User: json.RawMessage(`{"uuid":"peer"}`)}
	operation := fixture.operation("applied")

	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if fixture.mutations.calls != 0 {
		t.Fatalf("no debe repetir la mutación: calls=%d", fixture.mutations.calls)
	}
	if fixture.localOps.state != "cancelled" {
		t.Fatalf("estado local = %q, quiero cancelled", fixture.localOps.state)
	}
	if fixture.exclusions.calls != 1 {
		t.Fatalf("exclusiones = %d, quiero 1", fixture.exclusions.calls)
	}
	if got := fixture.chat.count(chatRemoteCancelled); got != 1 {
		t.Fatalf("aviso de cancelación remota = %d", got)
	}
	if !fixture.recorder.has("chat_remote_cancelled") {
		t.Fatalf("faltó auditoría: %v", fixture.recorder.actions)
	}
}

func TestWatcherReintentaCancelacionCuandoQvaPayPasaAProcessing(t *testing.T) {
	fixture := newChatWatcherFixture(t)
	fixture.reader.offer = qvapay.Offer{Status: "revision", User: json.RawMessage(`{"uuid":"peer"}`)}
	operation := fixture.operation("applied")
	fixture.chat.messages = []qvapay.ChatMessage{{
		ID: "m-1", PeerID: "peer", CreatedAt: fixture.now.Add(-time.Minute).UnixMilli(),
		Message: "cancelar",
	}}

	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if fixture.mutations.calls != 0 {
		t.Fatalf("revisión no debe cancelar: calls=%d", fixture.mutations.calls)
	}
	if got := fixture.chat.count(chatCancelRefused); got != 1 {
		t.Fatalf("rechazo = %d, quiero 1", got)
	}

	fixture.reader.offer.Status = "processing"
	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if fixture.mutations.calls != 0 {
		t.Fatalf("processing debe abrir la gracia, no cancelar: calls=%d", fixture.mutations.calls)
	}
	if !fixture.chat.has("Solicitud de cancelación") {
		t.Fatal("faltó el aviso de cancelación pendiente")
	}
	fixture.now = fixture.now.Add(fixture.watcher.grace + time.Second)
	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if fixture.mutations.calls != 1 {
		t.Fatalf("debe cancelar al vencer la gracia: calls=%d", fixture.mutations.calls)
	}
	if got := fixture.chat.count(chatCancelRefused); got != 1 {
		t.Fatalf("no debe repetir el rechazo: %d", got)
	}
}

func TestWatcherMarcaCanceladaSiLaOfertaYaNoExiste(t *testing.T) {
	fixture := newChatWatcherFixture(t)
	fixture.reader.offerErr = &qvapay.APIError{Status: 404}
	operation := fixture.operation("applied")

	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if fixture.mutations.calls != 0 {
		t.Fatalf("no debe mutar una oferta inexistente: calls=%d", fixture.mutations.calls)
	}
	if fixture.localOps.state != "cancelled" {
		t.Fatalf("estado local = %q, quiero cancelled", fixture.localOps.state)
	}
	if fixture.exclusions.calls != 1 {
		t.Fatalf("exclusiones = %d, quiero 1", fixture.exclusions.calls)
	}
	if got := fixture.chat.count(chatRemoteCancelled); got != 1 {
		t.Fatalf("aviso de cierre = %d, quiero 1", got)
	}
}

func TestWatcherReintentaSolicitudAunqueElCursorHayaAvanzado(t *testing.T) {
	fixture := newChatWatcherFixture(t)
	fixture.reader.offer = qvapay.Offer{Status: "revision", User: json.RawMessage(`{"uuid":"peer"}`)}
	operation := fixture.operation("applied")
	messageAt := fixture.now.Add(-time.Minute).UnixMilli()
	fixture.chat.messages = []qvapay.ChatMessage{{
		ID: "m-1", PeerID: "peer", CreatedAt: messageAt, Message: "cancelar",
	}}
	fixture.states.states[operation.UUID] = &postgres.OperationChatState{
		OperationUUID: operation.UUID, LastMessageAt: messageAt + 1,
		CancelReplyAt: fixture.now.UnixMilli(),
	}

	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if fixture.mutations.calls != 0 {
		t.Fatalf("revisión no debe cancelar: calls=%d", fixture.mutations.calls)
	}
	if got := fixture.chat.count(chatCancelRefused); got != 0 {
		t.Fatalf("no debe repetir el rechazo: %d", got)
	}

	fixture.reader.offer.Status = "processing"
	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if fixture.mutations.calls != 0 {
		t.Fatalf("processing debe abrir la gracia: calls=%d", fixture.mutations.calls)
	}
	fixture.now = fixture.now.Add(fixture.watcher.grace + time.Second)
	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if fixture.mutations.calls != 1 {
		t.Fatalf("debe reintentar con el cursor avanzado al vencer la gracia: calls=%d", fixture.mutations.calls)
	}
}

func TestWatcherStartNoticeIsSentOnce(t *testing.T) {
	fixture := newChatWatcherFixture(t)
	fixture.reader.offer = qvapay.Offer{Status: "processing", User: json.RawMessage(`{"uuid":"peer"}`)}
	operation := fixture.operation("applied")

	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if got := fixture.chat.count(chatStartBuyNotice); got != 1 {
		t.Fatalf("aviso inicial = %d, quiero 1", got)
	}
	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if got := fixture.chat.count(chatStartBuyNotice); got != 1 {
		t.Fatalf("aviso inicial duplicado = %d", got)
	}
}

func TestWatcherEsperaLaBienvenidaAntesDelAvisoInicial(t *testing.T) {
	fixture := newChatWatcherFixture(t)
	fixture.reader.offer = qvapay.Offer{Status: "processing", User: json.RawMessage(`{"uuid":"peer"}`)}
	operation := fixture.operation("applied")
	operation.CreatedAt = fixture.now.Add(-10 * time.Second).UnixMilli()

	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if got := fixture.chat.count(chatStartBuyNotice); got != 0 {
		t.Fatalf("no debe competir con la bienvenida: %d", got)
	}
	fixture.now = fixture.now.Add(40 * time.Second)
	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if got := fixture.chat.count(chatStartBuyNotice); got != 1 {
		t.Fatalf("aviso tras la gracia = %d, quiero 1", got)
	}
}

func TestWatcherNoEnviaAvisoDePagoSiYaCompleto(t *testing.T) {
	fixture := newChatWatcherFixture(t)
	fixture.reader.offer = qvapay.Offer{Status: "completed", User: json.RawMessage(`{"uuid":"peer"}`)}
	operation := fixture.operation("completed")
	operation.OfferType = "buy"

	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if got := fixture.chat.count(chatPaymentSellerText); got != 0 {
		t.Fatalf("un aviso de pago tardío no debe enviarse: %d", got)
	}
	if got := fixture.chat.count(chatRatingText); got != 1 {
		t.Fatalf("valoración = %d, quiero 1", got)
	}
}

func TestWatcherAdoptsExistingStartInstruction(t *testing.T) {
	fixture := newChatWatcherFixture(t)
	fixture.reader.offer = qvapay.Offer{Status: "processing", User: json.RawMessage(`{"uuid":"peer"}`)}
	operation := fixture.operation("applied")
	fixture.chat.messages = []qvapay.ChatMessage{{
		ID: "m-1", PeerID: "me", CreatedAt: fixture.now.Add(-4 * time.Minute).UnixMilli(),
		Message: "Oferta tomada. Si deseas cancelar, escribe cancelar.",
	}}

	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if got := fixture.chat.count(chatStartBuyNotice); got != 0 {
		t.Fatalf("no debe duplicar el aviso existente: %d", got)
	}
	if fixture.states.state(operation.UUID).StartNoticeAt == 0 {
		t.Fatal("el aviso existente debe marcarse como enviado")
	}
}

func TestWatcherCancelsBuyOperationOnCounterpartyRequest(t *testing.T) {
	fixture := newChatWatcherFixture(t)
	fixture.reader.offer = qvapay.Offer{
		Status: "processing", User: json.RawMessage(`{"uuid":"peer"}`),
	}
	operation := fixture.operation("applied")
	fixture.chat.messages = []qvapay.ChatMessage{{
		ID: "m-1", PeerID: "peer", CreatedAt: fixture.now.Add(-time.Minute).UnixMilli(),
		Message: "Quiero cancelar, no voy a pagar",
	}}

	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if fixture.mutations.calls != 0 {
		t.Fatalf("la primera petición debe abrir la gracia: calls=%d", fixture.mutations.calls)
	}
	if fixture.states.state(operation.UUID).CancelRequestedAt == 0 {
		t.Fatal("la solicitud debe quedar pendiente")
	}
	if !fixture.chat.has("Solicitud de cancelación") {
		t.Fatal("faltó el aviso de cancelación pendiente")
	}
	fixture.now = fixture.now.Add(fixture.watcher.grace + time.Second)
	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if fixture.mutations.calls != 1 {
		t.Fatalf("cancelaciones = %d, quiero 1", fixture.mutations.calls)
	}
	if fixture.localOps.state != "cancelled" {
		t.Fatalf("estado local = %q, quiero cancelled", fixture.localOps.state)
	}
	if fixture.exclusions.calls != 1 {
		t.Fatalf("exclusiones = %d, quiero 1", fixture.exclusions.calls)
	}
	if !fixture.recorder.has("chat_cancel_confirmed") {
		t.Fatalf("faltó la auditoría de cancelación: %v", fixture.recorder.actions)
	}
	if fixture.chat.count(chatCancelConfirmed) != 1 {
		t.Fatalf("respuesta de cancelación = %d", fixture.chat.count(chatCancelConfirmed))
	}
}

func TestWatcherPagoDuranteGraciaAnulaSolicitud(t *testing.T) {
	fixture := newChatWatcherFixture(t)
	fixture.reader.offer = qvapay.Offer{Status: "processing", User: json.RawMessage(`{"uuid":"peer"}`)}
	operation := fixture.operation("applied")
	fixture.chat.messages = []qvapay.ChatMessage{{
		ID: "m-1", PeerID: "peer", CreatedAt: fixture.now.Add(-time.Minute).UnixMilli(),
		Message: "cancelar",
	}}

	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if fixture.states.state(operation.UUID).CancelRequestedAt == 0 {
		t.Fatal("la solicitud debe quedar pendiente")
	}

	operation.State = "paid"
	fixture.reader.offer.Status = "paid"
	fixture.now = fixture.now.Add(time.Minute)
	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if fixture.mutations.calls != 0 {
		t.Fatalf("el pago debe impedir la cancelación: calls=%d", fixture.mutations.calls)
	}
	if got := fixture.chat.count(chatCancelCleared); got != 1 {
		t.Fatalf("aviso de cancelación anulada = %d, quiero 1", got)
	}
	if fixture.states.state(operation.UUID).CancelRequestedAt != 0 {
		t.Fatal("la solicitud pendiente debe limpiarse")
	}
	if !fixture.recorder.has("chat_cancel_cleared") {
		t.Fatalf("faltó auditoría de anulación: %v", fixture.recorder.actions)
	}
}

func TestWatcherModoSeguroAvisaSinCancelar(t *testing.T) {
	fixture := newChatWatcherFixture(t)
	fixture.watcher.autoCancel = false
	notifier := &fakeChatNotifier{}
	fixture.watcher.notifier = notifier
	fixture.reader.offer = qvapay.Offer{Status: "processing", User: json.RawMessage(`{"uuid":"peer"}`)}
	operation := fixture.operation("applied")
	fixture.chat.messages = []qvapay.ChatMessage{{
		ID: "m-1", PeerID: "peer", CreatedAt: fixture.now.Add(-time.Minute).UnixMilli(),
		Message: "cancelar",
	}}

	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if fixture.mutations.calls != 0 {
		t.Fatalf("el modo seguro no debe cancelar: calls=%d", fixture.mutations.calls)
	}
	if got := fixture.chat.count(chatCancelRequested); got != 1 {
		t.Fatalf("aviso a la contraparte = %d, quiero 1", got)
	}
	if !notifier.has("pidió cancelar") {
		t.Fatalf("faltó el aviso al operador: %v", notifier.sent)
	}
	if !fixture.recorder.has("chat_cancel_requested") {
		t.Fatalf("faltó auditoría: %v", fixture.recorder.actions)
	}
	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if got := fixture.chat.count(chatCancelRequested); got != 1 {
		t.Fatalf("aviso duplicado = %d", got)
	}
}

func TestWatcherChat403BackoffNoRepiteLectura(t *testing.T) {
	fixture := newChatWatcherFixture(t)
	fixture.reader.offer = qvapay.Offer{Status: "processing", User: json.RawMessage(`{"uuid":"peer"}`)}
	fixture.chat.chatErr = &qvapay.APIError{Status: 403}
	operation := fixture.operation("applied")

	if err := fixture.watcher.watchOperation(context.Background(), operation); err == nil {
		t.Fatal("se esperaba el error 403 de chat")
	}
	if fixture.chat.chatCalls != 1 {
		t.Fatalf("llamadas = %d, quiero 1", fixture.chat.chatCalls)
	}
	fixture.now = fixture.now.Add(time.Minute)
	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatalf("durante el backoff no debe fallar: %v", err)
	}
	if fixture.chat.chatCalls != 1 {
		t.Fatalf("durante el backoff volvió a leer: %d", fixture.chat.chatCalls)
	}
	fixture.now = fixture.now.Add(11 * time.Minute)
	if err := fixture.watcher.watchOperation(context.Background(), operation); err == nil {
		t.Fatal("tras el backoff debe volver a intentar y fallar")
	}
	if fixture.chat.chatCalls != 2 {
		t.Fatalf("tras el backoff llamadas = %d, quiero 2", fixture.chat.chatCalls)
	}
}

func TestWatcherIgnoresCancelFromOwnOrOther(t *testing.T) {
	fixture := newChatWatcherFixture(t)
	fixture.reader.offer = qvapay.Offer{Status: "processing", User: json.RawMessage(`{"uuid":"peer"}`)}
	operation := fixture.operation("applied")
	fixture.chat.messages = []qvapay.ChatMessage{
		{ID: "m-1", PeerID: "me", CreatedAt: fixture.now.Add(-2 * time.Minute).UnixMilli(), Message: "cancelar"},
		{ID: "m-2", PeerID: "otro", CreatedAt: fixture.now.Add(-time.Minute).UnixMilli(), Message: "cancelar"},
	}

	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if fixture.mutations.calls != 0 {
		t.Fatalf("cancelaciones = %d, quiero 0", fixture.mutations.calls)
	}
}

func TestWatcherRefusesCancelAfterPayment(t *testing.T) {
	fixture := newChatWatcherFixture(t)
	fixture.reader.offer = qvapay.Offer{Status: "paid", User: json.RawMessage(`{"uuid":"peer"}`)}
	operation := fixture.operation("paid")
	fixture.chat.messages = []qvapay.ChatMessage{{
		ID: "m-1", PeerID: "peer", CreatedAt: fixture.now.Add(-time.Minute).UnixMilli(),
		Message: "cancelar",
	}}

	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if fixture.mutations.calls != 0 {
		t.Fatalf("no debe cancelar tras el pago: calls=%d", fixture.mutations.calls)
	}
	if got := fixture.chat.count(chatCancelRefused); got != 1 {
		t.Fatalf("respuesta de rechazo = %d, quiero 1", got)
	}
	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if got := fixture.chat.count(chatCancelRefused); got != 1 {
		t.Fatalf("respuesta de rechazo duplicada = %d", got)
	}
}

func TestWatcherIgnoresCancelOnSellOperation(t *testing.T) {
	fixture := newChatWatcherFixture(t)
	fixture.reader.offer = qvapay.Offer{Status: "processing", User: json.RawMessage(`{"uuid":"peer"}`)}
	operation := fixture.operation("applied")
	operation.OfferType = "buy"
	fixture.chat.messages = []qvapay.ChatMessage{{
		ID: "m-1", PeerID: "peer", CreatedAt: fixture.now.Add(-time.Minute).UnixMilli(),
		Message: "cancelar",
	}}

	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if fixture.mutations.calls != 0 {
		t.Fatalf("no debe cancelar una venta: calls=%d", fixture.mutations.calls)
	}
}

func TestWatcherSendsPaymentNoticeForSellerSideOnce(t *testing.T) {
	fixture := newChatWatcherFixture(t)
	fixture.reader.offer = qvapay.Offer{Status: "paid", User: json.RawMessage(`{"uuid":"peer"}`)}
	operation := fixture.operation("applied")
	operation.OfferType = "buy"

	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if got := fixture.chat.count(chatPaymentSellerText); got != 1 {
		t.Fatalf("aviso de pago = %d, quiero 1", got)
	}
	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if got := fixture.chat.count(chatPaymentSellerText); got != 1 {
		t.Fatalf("aviso de pago duplicado = %d", got)
	}
}

func TestWatcherSendsBuyerPaymentNotice(t *testing.T) {
	fixture := newChatWatcherFixture(t)
	fixture.reader.offer = qvapay.Offer{Status: "paid", User: json.RawMessage(`{"uuid":"peer"}`)}
	operation := fixture.operation("paid")

	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if got := fixture.chat.count(chatPaymentBuyerText); got != 1 {
		t.Fatalf("aviso de pago de compra = %d, quiero 1", got)
	}
}

func TestWatcherSendsRatingOnceOnCompleted(t *testing.T) {
	fixture := newChatWatcherFixture(t)
	fixture.reader.offer = qvapay.Offer{Status: "completed", User: json.RawMessage(`{"uuid":"peer"}`)}
	operation := fixture.operation("completed")

	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if got := fixture.chat.count(chatRatingText); got != 1 {
		t.Fatalf("valoración = %d, quiero 1", got)
	}
	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if got := fixture.chat.count(chatRatingText); got != 1 {
		t.Fatalf("valoración duplicada = %d", got)
	}
}

func TestWatcherIgnoraMensajeAnteriorALaOperacion(t *testing.T) {
	fixture := newChatWatcherFixture(t)
	fixture.reader.offer = qvapay.Offer{Status: "processing", User: json.RawMessage(`{"uuid":"peer"}`)}
	operation := fixture.operation("applied")
	fixture.chat.messages = []qvapay.ChatMessage{{
		ID: "m-1", PeerID: "peer", CreatedAt: operation.CreatedAt - 60_000,
		Message: "cancelar",
	}}

	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if fixture.mutations.calls != 0 {
		t.Fatalf("un mensaje previo no debe cancelar: calls=%d", fixture.mutations.calls)
	}
}

func TestWatcherResuelveContraparteDesdeLaOferta(t *testing.T) {
	fixture := newChatWatcherFixture(t)
	fixture.reader.offer = qvapay.Offer{
		Status: "processing", User: json.RawMessage(`{"uuid":"peer"}`),
	}
	operation := fixture.operation("applied")
	operation.CounterpartyID = ""
	fixture.chat.messages = []qvapay.ChatMessage{{
		ID: "m-1", PeerID: "peer", CreatedAt: fixture.now.Add(-time.Minute).UnixMilli(),
		Message: "cancelar",
	}}

	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if fixture.mutations.calls != 0 {
		t.Fatalf("la primera petición debe abrir la gracia: calls=%d", fixture.mutations.calls)
	}
	fixture.now = fixture.now.Add(fixture.watcher.grace + time.Second)
	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if fixture.mutations.calls != 1 {
		t.Fatalf("cancelaciones = %d, quiero 1", fixture.mutations.calls)
	}
}

func TestWatcherNoCancelaSiQvaPayNoEstaEnProcessing(t *testing.T) {
	fixture := newChatWatcherFixture(t)
	fixture.reader.offer = qvapay.Offer{Status: "revision", User: json.RawMessage(`{"uuid":"peer"}`)}
	operation := fixture.operation("applied")
	fixture.chat.messages = []qvapay.ChatMessage{{
		ID: "m-1", PeerID: "peer", CreatedAt: fixture.now.Add(-time.Minute).UnixMilli(),
		Message: "cancelar",
	}}

	if err := fixture.watcher.watchOperation(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if fixture.mutations.calls != 0 {
		t.Fatalf("no debe cancelar fuera de processing: calls=%d", fixture.mutations.calls)
	}
	if got := fixture.chat.count(chatCancelRefused); got != 1 {
		t.Fatalf("respuesta de rechazo = %d, quiero 1", got)
	}
}
