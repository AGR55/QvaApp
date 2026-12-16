// Package magda integra el puente fiat local de Magda con QvaApply.
//
// El cliente HTTP habla por el socket Unix y cae a TCP 127.0.0.1:8095 si el
// socket no está disponible. El poller mantiene una caché en memoria; el
// camino de decisión nunca hace I/O contra Magda.
package magda

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/AGR55/QvaApp/services/shared/decimal"
)

const (
	// DefaultSocket es la ruta recomendada por el contrato.
	DefaultSocket = "/run/magda-bot/fiat.sock"
	// DefaultTCP es el fallback cuando el socket Unix no responde.
	DefaultTCP = "127.0.0.1:8095"
	// DefaultPollMS y DefaultStaleMS son los valores del contrato.
	DefaultPollMS  = 1000
	DefaultStaleMS = 30_000
	// maxBodyBytes acota las respuestas del puente local.
	maxBodyBytes = 2 << 20
)

var (
	// ErrInsufficientFiat indica que Magda rechazó un débito por saldo.
	ErrInsufficientFiat = errors.New("magda: saldo fiat insuficiente")
	// ErrBridgeDisabled indica que no hay cliente Magda configurado.
	ErrBridgeDisabled = errors.New("magda: puente deshabilitado")
	// ErrHandoffNotFound indica que Magda no conoce el traspaso consultado.
	ErrHandoffNotFound = errors.New("magda: traspaso no encontrado")
)

const (
	HandoffReasonFiatInsufficient = "fiat_insufficient"
	HandoffReasonLimitExceeded    = "limit_exceeded"
	HandoffReasonManual           = "manual"
)

// Config agrupa la configuración del puente.
type Config struct {
	Socket       string
	Token        string
	ReadToken    string
	TCPAddress   string
	PollInterval time.Duration
	StaleAfter   time.Duration
}

// Enabled indica si hay token para autenticar el puente.
func (config Config) Enabled() bool {
	return strings.TrimSpace(config.Token) != ""
}

// ConfigFromEnv lee las variables del contrato. Un token vacío deja el puente
// deshabilitado, no rompe trading-core.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	config := Config{
		Socket:       strings.TrimSpace(getenv("MAGDA_BRIDGE_SOCKET")),
		Token:        strings.TrimSpace(getenv("MAGDA_BRIDGE_TOKEN")),
		ReadToken:    strings.TrimSpace(getenv("MAGDA_BRIDGE_READ_TOKEN")),
		TCPAddress:   DefaultTCP,
		PollInterval: DefaultPollMS * time.Millisecond,
		StaleAfter:   DefaultStaleMS * time.Millisecond,
	}
	if config.Socket == "" {
		config.Socket = DefaultSocket
	}
	if raw := strings.TrimSpace(getenv("MAGDA_BRIDGE_POLL_MS")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 50 || value > 60_000 {
			return Config{}, fmt.Errorf("MAGDA_BRIDGE_POLL_MS inválido: %q", raw)
		}
		config.PollInterval = time.Duration(value) * time.Millisecond
	}
	if raw := strings.TrimSpace(getenv("MAGDA_BRIDGE_STALE_MS")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 100 || value > 3_600_000 {
			return Config{}, fmt.Errorf("MAGDA_BRIDGE_STALE_MS inválido: %q", raw)
		}
		config.StaleAfter = time.Duration(value) * time.Millisecond
	}
	return config, nil
}

// Client es el cliente HTTP del puente. Nunca registra ni expone el token.
type Client struct {
	baseURL   string
	token     string
	readToken string
	http      *http.Client
}

// NewClient construye un cliente que intenta el socket Unix y, si no puede
// conectar, usa el TCP local. El host de baseURL es simbólico: DialContext
// decide el transporte real.
func NewClient(config Config) *Client {
	socket := strings.TrimSpace(config.Socket)
	tcpAddress := strings.TrimSpace(config.TCPAddress)
	if tcpAddress == "" {
		tcpAddress = DefaultTCP
	}
	dialer := &net.Dialer{Timeout: 750 * time.Millisecond, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var socketErr error
			if socket != "" {
				connection, err := dialer.DialContext(ctx, "unix", socket)
				if err == nil {
					return connection, nil
				}
				socketErr = err
			}
			connection, err := dialer.DialContext(ctx, "tcp", tcpAddress)
			if err == nil {
				return connection, nil
			}
			if socketErr != nil {
				return nil, fmt.Errorf("socket %s: %v; tcp %s: %w", socket, socketErr, tcpAddress, err)
			}
			return nil, err
		},
		MaxIdleConns:        4,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     30 * time.Second,
		ForceAttemptHTTP2:   false,
	}
	return &Client{
		baseURL:   "http://magda-bridge",
		token:     strings.TrimSpace(config.Token),
		readToken: strings.TrimSpace(config.ReadToken),
		http:      &http.Client{Transport: transport, Timeout: 2 * time.Second},
	}
}

// Balance es una entrada de /api/bridge/v1/fiat.
type Balance struct {
	Partner           decimal.Value
	QvaApply          decimal.Value
	Combined          decimal.Value
	PartnerUpdatedAt  time.Time
	QvaApplyUpdatedAt time.Time
	Sequence          int64
}

// Snapshot es la foto publicada por Magda.
type Snapshot struct {
	Version     int
	GeneratedAt time.Time
	Balances    map[string]Balance
}

type fiatResponse struct {
	Version     int                        `json:"version"`
	GeneratedAt string                     `json:"generatedAt"`
	Balances    map[string]fiatBalanceJSON `json:"balances"`
}

type fiatBalanceJSON struct {
	Partner           string `json:"partner"`
	QvaApply          string `json:"qvaapply"`
	Combined          string `json:"combined"`
	PartnerUpdatedAt  string `json:"partnerUpdatedAt"`
	QvaApplyUpdatedAt string `json:"qvaapplyUpdatedAt"`
	Sequence          int64  `json:"sequence"`
}

// Fiat lee la foto actual. No se usa en el camino caliente.
func (client *Client) Fiat(ctx context.Context) (Snapshot, error) {
	var response fiatResponse
	if err := client.doJSONWithToken(ctx, http.MethodGet, "/api/bridge/v1/fiat", nil, &response, client.readTokenOrWrite()); err != nil {
		return Snapshot{}, err
	}
	snapshot := Snapshot{
		Version:  response.Version,
		Balances: make(map[string]Balance, len(response.Balances)),
	}
	snapshot.GeneratedAt = parseTime(response.GeneratedAt)
	for coin, item := range response.Balances {
		partner, err := parseOptionalDecimal(item.Partner)
		if err != nil {
			return Snapshot{}, fmt.Errorf("magda: partner inválido para %s: %w", coin, err)
		}
		qvaapply, err := parseOptionalDecimal(item.QvaApply)
		if err != nil {
			return Snapshot{}, fmt.Errorf("magda: qvaapply inválido para %s: %w", coin, err)
		}
		combined, err := parseOptionalDecimal(item.Combined)
		if err != nil {
			return Snapshot{}, fmt.Errorf("magda: combined inválido para %s: %w", coin, err)
		}
		snapshot.Balances[strings.ToUpper(strings.TrimSpace(coin))] = Balance{
			Partner: partner, QvaApply: qvaapply, Combined: combined,
			PartnerUpdatedAt:  parseTime(item.PartnerUpdatedAt),
			QvaApplyUpdatedAt: parseTime(item.QvaApplyUpdatedAt),
			Sequence:          item.Sequence,
		}
	}
	return snapshot, nil
}

// DebitResult es la respuesta de /fiat/debit.
type DebitResult struct {
	Applied      bool
	Insufficient bool
	Coin         string
	Before       decimal.Value
	After        decimal.Value
	Sequence     int64
}

type debitResponse struct {
	Data struct {
		Applied      bool   `json:"applied"`
		Insufficient bool   `json:"insufficient"`
		Coin         string `json:"coin"`
		Before       string `json:"before"`
		After        string `json:"after"`
		Sequence     int64  `json:"sequence"`
	} `json:"data"`
}

// Debit debita fiat de Magda con una clave idempotente. Un 409 o
// insufficient=true se devuelve como ErrInsufficientFiat.
func (client *Client) Debit(
	ctx context.Context,
	coin string,
	amount decimal.Value,
	idempotencyKey, reason string,
) (DebitResult, error) {
	body := map[string]string{
		"coin":           strings.ToUpper(strings.TrimSpace(coin)),
		"amount":         amount.Format(8),
		"idempotencyKey": strings.TrimSpace(idempotencyKey),
		"reason":         strings.TrimSpace(reason),
	}
	var response debitResponse
	err := client.doJSON(ctx, http.MethodPost, "/api/bridge/v1/fiat/debit", body, &response)
	result := DebitResult{
		Applied: response.Data.Applied, Insufficient: response.Data.Insufficient,
		Coin:     strings.ToUpper(strings.TrimSpace(response.Data.Coin)),
		Before:   parseDecimalOrZero(response.Data.Before),
		After:    parseDecimalOrZero(response.Data.After),
		Sequence: response.Data.Sequence,
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) && httpErr.Status == http.StatusConflict {
		result.Insufficient = true
		return result, ErrInsufficientFiat
	}
	if err != nil {
		return result, err
	}
	if result.Insufficient {
		return result, ErrInsufficientFiat
	}
	return result, nil
}

// Handoff es un traspaso de oferta de QvaApply a Magda. Las cantidades usan
// decimal.Value para conservar la precisión del contrato.
type Handoff struct {
	OfferUUID       string
	Coin            string
	Amount          decimal.Value
	Receive         decimal.Value
	Rate            decimal.Value
	Reason          string
	RequestedAmount decimal.Value
	Status          string
	OrderUUID       string
	Error           string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type handoffJSON struct {
	OfferUUID       string  `json:"offerUuid"`
	Coin            string  `json:"coin"`
	Amount          string  `json:"amount"`
	Receive         *string `json:"receive"`
	Rate            *string `json:"rate"`
	Reason          string  `json:"reason"`
	RequestedAmount *string `json:"requestedAmount"`
	Status          string  `json:"status"`
	OrderUUID       *string `json:"orderUuid"`
	Error           *string `json:"error"`
	CreatedAt       string  `json:"createdAt"`
	UpdatedAt       string  `json:"updatedAt"`
}

type handoffResponse struct {
	Data handoffJSON `json:"data"`
}

func (client *Client) readTokenOrWrite() string {
	if client != nil && client.readToken != "" {
		return client.readToken
	}
	if client == nil {
		return ""
	}
	return client.token
}

// CreateHandoff registra una oferta para que la aplique Magda. Usa el token de
// escritura y es idempotente por offerUuid en el lado de Magda.
func (client *Client) CreateHandoff(ctx context.Context, handoff Handoff) (Handoff, error) {
	offerUUID := strings.TrimSpace(handoff.OfferUUID)
	coin := strings.ToUpper(strings.TrimSpace(handoff.Coin))
	reason := strings.TrimSpace(handoff.Reason)
	if reason == "" {
		reason = HandoffReasonManual
	}
	if offerUUID == "" || coin == "" || handoff.Amount.Sign() <= 0 {
		return Handoff{}, errors.New("magda: traspaso sin oferta, moneda o importe")
	}
	requested := handoff.RequestedAmount
	if requested.Sign() <= 0 {
		requested = handoff.Amount
	}
	body := map[string]any{
		"offerUuid":       offerUUID,
		"coin":            coin,
		"amount":          handoff.Amount.Format(8),
		"reason":          reason,
		"requestedAmount": requested.Format(8),
	}
	if handoff.Receive.Sign() > 0 {
		body["receive"] = handoff.Receive.Format(8)
	}
	if handoff.Rate.Sign() > 0 {
		body["rate"] = handoff.Rate.Format(8)
	}
	var response handoffResponse
	if err := client.doJSON(ctx, http.MethodPost, "/api/bridge/v1/handoffs", body, &response); err != nil {
		return Handoff{}, err
	}
	return handoffFromJSON(response.Data), nil
}

// GetHandoff consulta el estado actual de un traspaso por UUID de oferta.
func (client *Client) GetHandoff(ctx context.Context, offerUUID string) (Handoff, error) {
	offerUUID = strings.TrimSpace(offerUUID)
	if offerUUID == "" {
		return Handoff{}, errors.New("magda: consulta de traspaso sin oferta")
	}
	var response handoffResponse
	path := "/api/bridge/v1/handoffs/" + url.PathEscape(offerUUID)
	// El contrato de handoffs usa el token de escritura del puente.
	if err := client.doJSON(ctx, http.MethodGet, path, nil, &response); err != nil {
		var httpErr *HTTPError
		if errors.As(err, &httpErr) && httpErr.Status == http.StatusNotFound {
			return Handoff{}, ErrHandoffNotFound
		}
		return Handoff{}, err
	}
	return handoffFromJSON(response.Data), nil
}

func handoffFromJSON(item handoffJSON) Handoff {
	handoff := Handoff{
		OfferUUID: strings.TrimSpace(item.OfferUUID),
		Coin:      strings.ToUpper(strings.TrimSpace(item.Coin)),
		Amount:    parseDecimalOrZero(item.Amount),
		Reason:    strings.TrimSpace(item.Reason),
		Status:    strings.ToLower(strings.TrimSpace(item.Status)),
		CreatedAt: parseTime(item.CreatedAt),
		UpdatedAt: parseTime(item.UpdatedAt),
	}
	if item.Receive != nil {
		handoff.Receive = parseDecimalOrZero(*item.Receive)
	}
	if item.Rate != nil {
		handoff.Rate = parseDecimalOrZero(*item.Rate)
	}
	if item.RequestedAmount != nil {
		handoff.RequestedAmount = parseDecimalOrZero(*item.RequestedAmount)
	}
	if item.OrderUUID != nil {
		handoff.OrderUUID = strings.TrimSpace(*item.OrderUUID)
	}
	if item.Error != nil {
		handoff.Error = strings.TrimSpace(*item.Error)
	}
	return handoff
}

// PublishOwnFiat publica la foto del fiat propio para el panel de Magda.
func (client *Client) PublishOwnFiat(
	ctx context.Context,
	balances map[string]decimal.Value,
	sequence int64,
	observedAt time.Time,
) error {
	encoded := make(map[string]string, len(balances))
	for coin, value := range balances {
		encoded[strings.ToUpper(strings.TrimSpace(coin))] = value.Compact()
	}
	return client.doJSON(ctx, http.MethodPost, "/api/bridge/v1/qvaapply/fiat", map[string]any{
		"balances":   encoded,
		"sequence":   sequence,
		"observedAt": observedAt.UTC().Format(time.RFC3339Nano),
	}, nil)
}

// HTTPError conserva el estado y el mensaje del puente sin incluir cabeceras.
type HTTPError struct {
	Status  int
	Message string
}

func (err *HTTPError) Error() string {
	if strings.TrimSpace(err.Message) == "" {
		return fmt.Sprintf("magda: HTTP %d", err.Status)
	}
	return fmt.Sprintf("magda: HTTP %d: %s", err.Status, err.Message)
}

func (client *Client) doJSON(
	ctx context.Context,
	method, path string,
	body any,
	out any,
) error {
	if client == nil {
		return errors.New("magda: cliente no configurado")
	}
	return client.doJSONWithToken(ctx, method, path, body, out, client.token)
}

func (client *Client) doJSONWithToken(
	ctx context.Context,
	method, path string,
	body any,
	out any,
	token string,
) error {
	if client == nil || client.http == nil {
		return errors.New("magda: cliente no configurado")
	}
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, client.baseURL+path, reader)
	if err != nil {
		return err
	}
	request.Header.Set("Accept", "application/json")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := client.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxBodyBytes+1))
	if err != nil {
		return err
	}
	if len(raw) > maxBodyBytes {
		return errors.New("magda: respuesta demasiado grande")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		message := ""
		var payload struct {
			Error string `json:"error"`
			Code  string `json:"code"`
		}
		if json.Unmarshal(raw, &payload) == nil {
			message = strings.TrimSpace(payload.Error)
			if message == "" {
				message = strings.TrimSpace(payload.Code)
			}
		}
		if message == "" {
			message = strings.TrimSpace(string(raw))
		}
		if len(message) > 300 {
			message = message[:300]
		}
		return &HTTPError{Status: response.StatusCode, Message: message}
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("magda: respuesta inválida: %w", err)
		}
	}
	return nil
}

func parseOptionalDecimal(value string) (decimal.Value, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return decimal.Zero(), nil
	}
	return decimal.Parse(value)
}

func parseDecimalOrZero(value string) decimal.Value {
	parsed, err := parseOptionalDecimal(value)
	if err != nil {
		return decimal.Zero()
	}
	return parsed
}

func parseTime(value string) time.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed
		}
	}
	return time.Time{}
}
