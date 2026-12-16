package edge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/postgres"
)

type fakeHandoffCore struct {
	calls      int
	lastUUID   string
	lastReason string
	result     HandoffResult
	err        error
}

func (core *fakeHandoffCore) Create(_ context.Context, offerUUID, reason string) (HandoffResult, error) {
	core.calls++
	core.lastUUID = offerUUID
	core.lastReason = reason
	if core.err != nil {
		return HandoffResult{}, core.err
	}
	result := core.result
	if result.OfferUUID == "" {
		result.OfferUUID = offerUUID
	}
	if result.Reason == "" {
		result.Reason = reason
	}
	return result, nil
}

type fakeHandoffCandidateStore struct {
	items []postgres.OfferHandoffCandidate
	err   error
	limit int
}

func (store *fakeHandoffCandidateStore) ListCandidates(_ context.Context, limit int) ([]postgres.OfferHandoffCandidate, error) {
	store.limit = limit
	if store.err != nil {
		return nil, store.err
	}
	return store.items, nil
}

func newHandoffTestAPI(t *testing.T) (*HandoffAPI, *fakeHandoffCore, *fakeHandoffCandidateStore, *http.Cookie, string, time.Time) {
	t.Helper()
	now := time.UnixMilli(1_700_000_000_000)
	manager := newSessionTestManager(t, time.Hour)
	token, csrf, err := manager.Issue(now)
	if err != nil {
		t.Fatal(err)
	}
	core := &fakeHandoffCore{result: HandoffResult{Status: "pending"}}
	store := &fakeHandoffCandidateStore{}
	api := &HandoffAPI{
		Sessions: manager, Core: core, Store: store,
		TrustedOrigin: "https://panel.example", Now: func() time.Time { return now },
	}
	return api, core, store, &http.Cookie{Name: CookieName, Value: token}, csrf, now
}

func handoffDo(api *HandoffAPI, method, target, body string, cookie *http.Cookie, csrf, origin string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, target, strings.NewReader(body))
	if cookie != nil {
		request.AddCookie(cookie)
	}
	if csrf != "" {
		request.Header.Set("X-CSRF-Token", csrf)
	}
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	recorder := httptest.NewRecorder()
	api.ServeHTTP(recorder, request)
	return recorder
}

func TestHandoffAPICreatesWithSessionCSRFAndReturnsPending(t *testing.T) {
	api, core, _, cookie, csrf, _ := newHandoffTestAPI(t)
	recorder := handoffDo(api, http.MethodPost, handoffPath,
		`{"offerUuid":"offer-1","reason":"fiat_insufficient"}`,
		cookie, csrf, "https://panel.example")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body.String())
	}
	if core.calls != 1 || core.lastUUID != "offer-1" || core.lastReason != "fiat_insufficient" {
		t.Fatalf("core calls=%d uuid=%q reason=%q", core.calls, core.lastUUID, core.lastReason)
	}
	var payload struct {
		Data HandoffResult `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Data.Status != "pending" || payload.Data.Message != "Oferta pasada a Magda" {
		t.Fatalf("data = %+v", payload.Data)
	}
}

func TestHandoffAPIReportsFailedWithoutBreakingFlow(t *testing.T) {
	api, core, _, cookie, csrf, _ := newHandoffTestAPI(t)
	core.result = HandoffResult{Status: "failed", Error: "La oferta ya no está abierta", Message: "Magda no pudo aplicar la oferta."}
	recorder := handoffDo(api, http.MethodPost, handoffPath,
		`{"offerUuid":"offer-2","reason":"limit_exceeded"}`,
		cookie, csrf, "https://panel.example")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), `"status":"failed"`) ||
		!strings.Contains(recorder.Body.String(), "La oferta ya no está abierta") {
		t.Fatalf("cuerpo = %s", recorder.Body.String())
	}
}

func TestHandoffAPIRejectsMissingAuthCSRFBadReasonAndMapsErrors(t *testing.T) {
	api, core, _, cookie, csrf, _ := newHandoffTestAPI(t)
	body := `{"offerUuid":"offer-3","reason":"manual"}`
	if got := handoffDo(api, http.MethodPost, handoffPath, body, nil, "", "https://panel.example"); got.Code != http.StatusUnauthorized {
		t.Fatalf("sin sesión = %d", got.Code)
	}
	if got := handoffDo(api, http.MethodPost, handoffPath, body, cookie, "", "https://panel.example"); got.Code != http.StatusForbidden {
		t.Fatalf("sin CSRF = %d", got.Code)
	}
	if got := handoffDo(api, http.MethodPost, handoffPath, `{"offerUuid":"offer-3","reason":"otro"}`, cookie, csrf, "https://panel.example"); got.Code != http.StatusBadRequest {
		t.Fatalf("motivo inválido = %d", got.Code)
	}
	if core.calls != 0 {
		t.Fatalf("no debía llamar al core: %d", core.calls)
	}
	core.err = &HandoffRequestError{Status: http.StatusNotFound, Message: "No hay candidata"}
	if got := handoffDo(api, http.MethodPost, handoffPath, body, cookie, csrf, "https://panel.example"); got.Code != http.StatusNotFound {
		t.Fatalf("core 404 = %d", got.Code)
	}
	core.err = errors.New("red")
	if got := handoffDo(api, http.MethodPost, handoffPath, body, cookie, csrf, "https://panel.example"); got.Code != http.StatusBadGateway {
		t.Fatalf("core error = %d", got.Code)
	}
	if got := handoffDo(api, http.MethodGet, handoffPath, "", cookie, "", ""); got.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/handoffs = %d", got.Code)
	}
}

func TestHandoffAPIListsOnlyEligibleCandidates(t *testing.T) {
	api, _, store, cookie, _, _ := newHandoffTestAPI(t)
	store.items = []postgres.OfferHandoffCandidate{
		{OfferUUID: "offer-a", Coin: "BANK_CUP", Amount: "10", Receive: "11000", Rate: "1100",
			Reason: "La operación supera el máximo QUSD permitido.", CreatedAt: 2},
		{OfferUUID: "offer-b", Coin: "BANK_CUP", Amount: "5", Receive: "5750", Rate: "1150",
			Reason: "Oferta bloqueada: requisitos de la contraparte no cumplidos", CreatedAt: 1},
		{OfferUUID: "offer-c", Coin: "BANK_CUP", Amount: "2", Receive: "2300", Rate: "1150",
			Reason: "El capital fiat disponible no cubre la operación.", CreatedAt: 3,
			HandoffStatus: "pending", HandoffReason: "fiat_insufficient"},
		{OfferUUID: "offer-d", Coin: "BANK_CUP", Amount: "1", Receive: "1.1", Rate: "1.1",
			Reason: "La operación supera el máximo QUSD permitido.", CreatedAt: 4,
			HandoffStatus: "failed", HandoffReason: "limit_exceeded", HandoffError: "cerrada"},
		{OfferUUID: "offer-clasica", Coin: "CLASICA", Amount: "5", Receive: "5", Rate: "1",
			Reason: "La operación supera el máximo QUSD permitido.", CreatedAt: 5},
	}
	recorder := handoffDo(api, http.MethodGet, handoffCandidatesPath+"?limit=10", "", cookie, "", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body.String())
	}
	if store.limit != 10 {
		t.Fatalf("limit = %d", store.limit)
	}
	var payload struct {
		Data []HandoffCandidateView `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Data) != 3 {
		t.Fatalf("candidatas = %+v", payload.Data)
	}
	for _, item := range payload.Data {
		if item.OfferUUID == "offer-b" {
			t.Fatalf("no debía incluir bloqueo no traspasable: %+v", item)
		}
		if item.OfferUUID == "offer-clasica" {
			t.Fatalf("no debía incluir mercado no CUP: %+v", item)
		}
		if item.OfferUUID == "offer-a" && (!item.HandoffEligible || item.SuggestedReason != "limit_exceeded") {
			t.Fatalf("offer-a = %+v", item)
		}
		if item.OfferUUID == "offer-c" && (item.HandoffEligible || item.HandoffStatus != "pending") {
			t.Fatalf("offer-c = %+v", item)
		}
		if item.OfferUUID == "offer-d" && (item.HandoffEligible || item.HandoffStatus != "failed") {
			t.Fatalf("offer-d = %+v", item)
		}
	}
}

func TestCoreHandoffClientSendsInternalTokenAndParsesResponse(t *testing.T) {
	var sawToken, sawPath string
	var sawBody map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawToken = r.Header.Get("X-Internal-Token")
		sawPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&sawBody)
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{
			"offerUuid": "offer-1", "status": "pending", "message": "Oferta pasada a Magda",
		}})
	}))
	defer server.Close()
	client := &CoreHandoffClient{BaseURL: server.URL, Token: "interno-secreto"}
	result, err := client.Create(context.Background(), "offer-1", "manual")
	if err != nil {
		t.Fatal(err)
	}
	if sawToken != "interno-secreto" || sawPath != "/internal/handoffs" ||
		sawBody["offerUuid"] != "offer-1" || sawBody["reason"] != "manual" {
		t.Fatalf("request token=%q path=%q body=%v", sawToken, sawPath, sawBody)
	}
	if result.Status != "pending" || result.Message != "Oferta pasada a Magda" {
		t.Fatalf("result = %+v", result)
	}
}
