package edge

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/AGR55/QvaApp/services/trading-core/internal/runtimeconfig"
)

const fiatReadPath = "/api/fiat"

// FiatReadStore es la fuente mínima de solo lectura para el endpoint de fiat.
type FiatReadStore interface {
	Load(ctx context.Context) (runtimeconfig.Config, int64, error)
}

// FiatReadAPI expone únicamente los saldos fiat para integraciones de solo
// lectura como Magda. Usa un Bearer dedicado (EDGE_FIAT_READ_TOKEN), no la
// contraseña del panel ni cookies, y nunca devuelve configuración sensible,
// tasas, datos de cobro ni permite mutaciones.
type FiatReadAPI struct {
	Token string
	Store FiatReadStore
	Now   func() time.Time
}

type fiatReadEnvelope struct {
	Data fiatReadData `json:"data"`
}

type fiatReadData struct {
	Version int64            `json:"version"`
	Markets []fiatReadMarket `json:"markets"`
}

type fiatReadMarket struct {
	Code        string  `json:"code"`
	Currency    string  `json:"currency"`
	FiatBalance float64 `json:"fiatBalance"`
}

func (api *FiatReadAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	if r.URL.Path != fiatReadPath {
		writeJSON(w, http.StatusNotFound, map[string]string{"status": "not_found"})
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"status": "method_not_allowed"})
		return
	}
	if api == nil || strings.TrimSpace(api.Token) == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "fiat_read_disabled"})
		return
	}
	if !api.authorized(r) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeJSON(w, http.StatusUnauthorized, map[string]string{"status": "unauthenticated"})
		return
	}
	if api.Store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	config, version, err := api.Store.Load(ctx)
	if errors.Is(err, runtimeconfig.ErrNotFound) || err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
		return
	}

	markets := make([]fiatReadMarket, 0, len(config.Markets))
	for _, market := range config.Markets {
		markets = append(markets, fiatReadMarket{
			Code: market.Code, Currency: market.Currency, FiatBalance: market.FiatBalance,
		})
	}
	writeJSON(w, http.StatusOK, fiatReadEnvelope{Data: fiatReadData{
		Version: version,
		Markets: markets,
	}})
}

func (api *FiatReadAPI) authorized(r *http.Request) bool {
	const prefix = "Bearer "
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return false
	}
	provided := strings.TrimSpace(header[len(prefix):])
	if provided == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(strings.TrimSpace(api.Token))) == 1
}
