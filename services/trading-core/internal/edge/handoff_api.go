package edge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/AGR55/QvaApp/services/trading-core/internal/handoff"
	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/postgres"
)

const (
	handoffPath           = "/api/handoffs"
	handoffCandidatesPath = "/api/handoffs/candidates"
	handoffMaxBodyBytes   = 4 << 10
	handoffDefaultLimit   = 20
	handoffMaxLimit       = 50
	handoffCoreTimeout    = 12 * time.Second
)

// HandoffResult es la respuesta normalizada del core para un traspaso.
type HandoffResult struct {
	OfferUUID       string `json:"offerUuid"`
	Coin            string `json:"coin"`
	Amount          string `json:"amount"`
	Receive         string `json:"receive"`
	Rate            string `json:"rate"`
	Reason          string `json:"reason"`
	RequestedAmount string `json:"requestedAmount"`
	Status          string `json:"status"`
	OrderUUID       string `json:"orderUuid"`
	Error           string `json:"error"`
	Message         string `json:"message"`
}

// HandoffCandidateView es una candidata bloqueada lista para el panel.
type HandoffCandidateView struct {
	OfferUUID        string `json:"offerUuid"`
	EventID          string `json:"eventId"`
	Coin             string `json:"coin"`
	Side             string `json:"side"`
	Amount           string `json:"amount"`
	Receive          string `json:"receive"`
	Rate             string `json:"rate"`
	Reason           string `json:"reason"`
	SuggestedReason  string `json:"suggestedReason"`
	CreatedAt        int64  `json:"createdAt"`
	HandoffStatus    string `json:"handoffStatus"`
	HandoffReason    string `json:"handoffReason"`
	HandoffError     string `json:"handoffError"`
	HandoffUpdatedAt int64  `json:"handoffUpdatedAt"`
	HandoffEligible  bool   `json:"handoffEligible"`
}

// HandoffCoreClient crea el traspaso en trading-core (que habla con Magda).
type HandoffCoreClient interface {
	Create(ctx context.Context, offerUUID, reason string) (HandoffResult, error)
}

// HandoffCandidateStore lista las candidatas bloqueadas desde Postgres.
type HandoffCandidateStore interface {
	ListCandidates(ctx context.Context, limit int) ([]postgres.OfferHandoffCandidate, error)
}

// HandoffRequestError conserva el estado HTTP del core sin exponer detalles
// internos al navegador.
type HandoffRequestError struct {
	Status  int
	Message string
}

func (err *HandoffRequestError) Error() string {
	return fmt.Sprintf("edge: traspaso HTTP %d: %s", err.Status, err.Message)
}

// CoreHandoffClient llama al endpoint interno de trading-core.
type CoreHandoffClient struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

func (client *CoreHandoffClient) Create(ctx context.Context, offerUUID, reason string) (HandoffResult, error) {
	if client == nil || strings.TrimSpace(client.BaseURL) == "" {
		return HandoffResult{}, errors.New("edge: core de traspasos no configurado")
	}
	payload, _ := json.Marshal(map[string]string{
		"offerUuid": strings.TrimSpace(offerUUID),
		"reason":    strings.TrimSpace(reason),
	})
	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(client.BaseURL, "/")+"/internal/handoffs", bytes.NewReader(payload))
	if err != nil {
		return HandoffResult{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	if client.Token != "" {
		request.Header.Set("X-Internal-Token", client.Token)
	}
	httpClient := client.HTTP
	if httpClient == nil {
		httpClient = &http.Client{Timeout: handoffCoreTimeout}
	}
	response, err := httpClient.Do(request)
	if err != nil {
		return HandoffResult{}, err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return HandoffResult{}, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		message := strings.TrimSpace(string(raw))
		var body struct {
			Error  string `json:"error"`
			Status string `json:"status"`
		}
		if json.Unmarshal(raw, &body) == nil {
			if body.Error != "" {
				message = body.Error
			} else if body.Status != "" {
				message = body.Status
			}
		}
		if len(message) > 300 {
			message = message[:300]
		}
		return HandoffResult{}, &HandoffRequestError{Status: response.StatusCode, Message: message}
	}
	var envelope struct {
		Data HandoffResult `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return HandoffResult{}, errors.New("edge: respuesta de traspaso inválida")
	}
	return envelope.Data, nil
}

// HandoffAPI expone el traspaso manual desde el panel/Telegram.
//
//	GET  /api/handoffs/candidates?limit=20
//	POST /api/handoffs
//
// Ambas rutas exigen cookie de sesión; POST exige además Origin permitido y
// CSRF de doble envío. La llamada a Magda se delega en trading-core.
type HandoffAPI struct {
	Sessions      *SessionManager
	Core          HandoffCoreClient
	Store         HandoffCandidateStore
	TrustedOrigin string
	Now           func() time.Time
}

type handoffEnvelope struct {
	Data any `json:"data"`
}

func (api *HandoffAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	switch r.URL.Path {
	case handoffPath:
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"status": "method_not_allowed"})
			return
		}
		cookie, ok := api.authenticated(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Autenticación requerida."})
			return
		}
		if !api.mutationAllowed(w, r, cookie) {
			return
		}
		api.create(w, r)
	case handoffCandidatesPath:
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"status": "method_not_allowed"})
			return
		}
		if _, ok := api.authenticated(r); !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Autenticación requerida."})
			return
		}
		api.candidates(w, r)
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"status": "not_found"})
	}
}

func (api *HandoffAPI) authenticated(r *http.Request) (string, bool) {
	if api == nil || api.Sessions == nil {
		return "", false
	}
	cookie, err := r.Cookie(CookieName)
	if err != nil || cookie.Value == "" {
		return "", false
	}
	if _, err := api.Sessions.Verify(cookie.Value, api.now()); err != nil {
		return "", false
	}
	return cookie.Value, true
}

func (api *HandoffAPI) mutationAllowed(w http.ResponseWriter, r *http.Request, cookie string) bool {
	if !edgeOriginAllowed(r, api.TrustedOrigin) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Origen de solicitud no autorizado."})
		return false
	}
	csrf := requestCSRFToken(r)
	if csrf == "" || api.Sessions == nil || !api.Sessions.ValidateCSRF(cookie, csrf, api.now()) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "CSRF inválido."})
		return false
	}
	return true
}

func (api *HandoffAPI) create(w http.ResponseWriter, r *http.Request) {
	if api.Core == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "handoff_unavailable"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, handoffMaxBodyBytes+1))
	if err != nil || len(body) > handoffMaxBodyBytes {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Solicitud inválida."})
		return
	}
	var request struct {
		OfferUUID string `json:"offerUuid"`
		Reason    string `json:"reason"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Solicitud inválida."})
		return
	}
	request.OfferUUID = strings.TrimSpace(request.OfferUUID)
	if request.OfferUUID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Falta offerUuid."})
		return
	}
	if request.Reason != "" {
		if _, ok := handoff.ParseReason(request.Reason); !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Motivo de traspaso inválido."})
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), handoffCoreTimeout)
	defer cancel()
	result, err := api.Core.Create(ctx, request.OfferUUID, request.Reason)
	if err != nil {
		var requestErr *HandoffRequestError
		if errors.As(err, &requestErr) {
			switch requestErr.Status {
			case http.StatusBadRequest:
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": requestErr.Message})
				return
			case http.StatusNotFound:
				writeJSON(w, http.StatusNotFound, map[string]string{"error": requestErr.Message})
				return
			}
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "No se pudo crear el traspaso en Magda."})
		return
	}
	if strings.TrimSpace(result.Message) == "" {
		if result.Status == "failed" {
			result.Message = "Magda no pudo aplicar la oferta."
		} else {
			result.Message = "Oferta pasada a Magda"
		}
	}
	writeJSON(w, http.StatusOK, handoffEnvelope{Data: result})
}

func (api *HandoffAPI) candidates(w http.ResponseWriter, r *http.Request) {
	if api.Store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
		return
	}
	limit := handoffDefaultLimit
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			if parsed < 1 {
				parsed = 1
			}
			if parsed > handoffMaxLimit {
				parsed = handoffMaxLimit
			}
			limit = parsed
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), statsTimeout)
	defer cancel()
	rows, err := api.Store.ListCandidates(ctx, limit)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
		return
	}
	views := make([]HandoffCandidateView, 0, len(rows))
	for _, row := range rows {
		if !handoff.SupportedMarket(row.Coin) {
			continue
		}
		suggested, ok := handoff.ClassifyText(row.Reason)
		if row.HandoffStatus == "" && (!ok || !handoff.NotifyEligible(row.Coin, suggested)) {
			continue
		}
		if !ok && row.HandoffStatus == "" {
			continue
		}
		eligible := ok && row.HandoffStatus == "" && handoff.NotifyEligible(row.Coin, suggested)
		views = append(views, HandoffCandidateView{
			OfferUUID: row.OfferUUID, EventID: row.EventID, Coin: row.Coin, Side: row.Side,
			Amount: row.Amount, Receive: row.Receive, Rate: row.Rate, Reason: row.Reason,
			SuggestedReason: string(suggested), CreatedAt: row.CreatedAt,
			HandoffStatus: row.HandoffStatus, HandoffReason: row.HandoffReason,
			HandoffError: row.HandoffError, HandoffUpdatedAt: row.HandoffUpdatedAt,
			HandoffEligible: eligible,
		})
	}
	writeJSON(w, http.StatusOK, handoffEnvelope{Data: views})
}

func (api *HandoffAPI) now() time.Time {
	if api != nil && api.Now != nil {
		return api.Now()
	}
	return time.Now()
}
