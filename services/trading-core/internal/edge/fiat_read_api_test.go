package edge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/AGR55/QvaApp/services/trading-core/internal/runtimeconfig"
)

type fakeFiatReadStore struct {
	config  runtimeconfig.Config
	version int64
	err     error
}

func (store *fakeFiatReadStore) Load(context.Context) (runtimeconfig.Config, int64, error) {
	if store.err != nil {
		return runtimeconfig.Config{}, 0, store.err
	}
	return store.config, store.version, nil
}

func newFiatReadTestAPI() *FiatReadAPI {
	return &FiatReadAPI{
		Token: "fiat-read-secret-token-1234567890",
		Store: &fakeFiatReadStore{
			version: 42,
			config: runtimeconfig.Config{
				Version: 3,
				Markets: []runtimeconfig.Market{
					{
						Code: "BANK_CUP", Label: "CUP", Currency: "CUP",
						FiatBalance: 84022.4, BuyMaxRate: 1135, SellMinRate: 1160,
						PaymentDetails: []runtimeconfig.PaymentDetail{{Name: "Cuenta", Value: "secreto-pago"}},
					},
					{Code: "ETECSA", Label: "ETECSA", Currency: "CUP", FiatBalance: 8235},
				},
			},
		},
	}
}

func fiatReadTestDo(api *FiatReadAPI, method, target, authorization string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, target, nil)
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	recorder := httptest.NewRecorder()
	api.ServeHTTP(recorder, request)
	return recorder
}

func TestFiatReadAPIExposesOnlyBalancesWithBearer(t *testing.T) {
	api := newFiatReadTestAPI()
	recorder := fiatReadTestDo(api, http.MethodGet, "/api/fiat", "Bearer fiat-read-secret-token-1234567890")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d (cuerpo %q)", recorder.Code, recorder.Body.String())
	}
	if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q", got)
	}
	if len(recorder.Result().Cookies()) != 0 {
		t.Fatal("el endpoint fiat no debe emitir cookies")
	}
	body := recorder.Body.String()
	for _, forbidden := range []string{"secreto-pago", "paymentDetails", "buyMaxRate", "sellMinRate", "label"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("la respuesta expone %q: %s", forbidden, body)
		}
	}
	var payload struct {
		Data struct {
			Version int64 `json:"version"`
			Markets []struct {
				Code        string  `json:"code"`
				Currency    string  `json:"currency"`
				FiatBalance float64 `json:"fiatBalance"`
			} `json:"markets"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("JSON inválido: %v", err)
	}
	if payload.Data.Version != 42 || len(payload.Data.Markets) != 2 {
		t.Fatalf("payload = %+v", payload.Data)
	}
	if payload.Data.Markets[0].Code != "BANK_CUP" ||
		payload.Data.Markets[0].Currency != "CUP" ||
		payload.Data.Markets[0].FiatBalance != 84022.4 {
		t.Fatalf("primer mercado = %+v", payload.Data.Markets[0])
	}
}

func TestFiatReadAPIRejectsMissingOrWrongToken(t *testing.T) {
	api := newFiatReadTestAPI()
	for name, authorization := range map[string]string{
		"sin cabecera": "",
		"sin bearer":   "fiat-read-secret-token-1234567890",
		"token corto":  "Bearer fiat",
		"token ajeno":  "Bearer otro-token-1234567890",
	} {
		t.Run(name, func(t *testing.T) {
			recorder := fiatReadTestDo(api, http.MethodGet, "/api/fiat", authorization)
			if recorder.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d", recorder.Code)
			}
			if recorder.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Fatalf("falta WWW-Authenticate")
			}
		})
	}
}

func TestFiatReadAPIRejectsMutationsUnknownPathsAndDisabledState(t *testing.T) {
	api := newFiatReadTestAPI()
	auth := "Bearer fiat-read-secret-token-1234567890"
	if got := fiatReadTestDo(api, http.MethodPost, "/api/fiat", auth); got.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST = %d", got.Code)
	}
	if got := fiatReadTestDo(api, http.MethodGet, "/api/fiat/extra", auth); got.Code != http.StatusNotFound {
		t.Fatalf("ruta extra = %d", got.Code)
	}
	disabled := &FiatReadAPI{Token: "", Store: api.Store}
	if got := fiatReadTestDo(disabled, http.MethodGet, "/api/fiat", auth); got.Code != http.StatusServiceUnavailable {
		t.Fatalf("sin token configurado = %d", got.Code)
	}
	missingStore := &FiatReadAPI{Token: api.Token}
	if got := fiatReadTestDo(missingStore, http.MethodGet, "/api/fiat", auth); got.Code != http.StatusServiceUnavailable {
		t.Fatalf("sin store = %d", got.Code)
	}
	failing := &FiatReadAPI{Token: api.Token, Store: &fakeFiatReadStore{err: errors.New("db caída")}}
	if got := fiatReadTestDo(failing, http.MethodGet, "/api/fiat", auth); got.Code != http.StatusServiceUnavailable {
		t.Fatalf("store fallando = %d", got.Code)
	}
	empty := &FiatReadAPI{Token: api.Token, Store: &fakeFiatReadStore{config: runtimeconfig.Config{}, version: 1}}
	recorder := fiatReadTestDo(empty, http.MethodGet, "/api/fiat", auth)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"markets":[]`) {
		t.Fatalf("lista vacía = %d %s", recorder.Code, recorder.Body.String())
	}
}
