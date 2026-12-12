// Package hunter evalúa ofertas P2P para el servicio de cacerías. Es puro: no
// hace I/O y no muta nada. El core sigue siendo el único escritor de dinero.
package hunter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/AGR55/QvaApp/services/shared/decimal"
	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/qvapay"
)

// Market son los límites de un mercado.
type Market struct {
	Active          bool
	BuyMaxRate      decimal.Value
	SellMinRate     decimal.Value
	PurchaseMaxQusd decimal.Value
	PurchaseMinQusd decimal.Value
	OutgoingFee     decimal.Value
	HuntBuy         bool
	HuntSell        bool
}

// Config es la configuración del hunter.
type Config struct {
	PriceGuardPercent decimal.Value
	Guard             Guard
	Markets           map[string]Market
}

type rawMarket struct {
	Code            string `json:"code"`
	Active          any    `json:"active"`
	BuyMaxRate      any    `json:"buy_max_rate"`
	SellMinRate     any    `json:"sell_min_rate"`
	PurchaseMaxQusd any    `json:"purchase_max_qusd"`
	PurchaseMinQusd any    `json:"purchase_min_qusd"`
	OutgoingFee     any    `json:"outgoing_transfer_fee"`
	HuntBuyEnabled  any    `json:"hunt_buy_enabled"`
	HuntSellEnabled any    `json:"hunt_sell_enabled"`
}

type rawConfig struct {
	PriceGuardPercent any         `json:"price_guard_percent"`
	Markets           []rawMarket `json:"markets"`
}

// LoadConfig lee el JSON generado desde market_config. Si el archivo no
// existe, devuelve una configuración vacía para que el servicio siga vivo.
func LoadConfig(path string) (Config, error) {
	defaultGuard := decimal.FromInt(15)
	config := Config{
		PriceGuardPercent: defaultGuard,
		Guard:             NewGuard(defaultGuard),
		Markets:           map[string]Market{},
	}
	if strings.TrimSpace(path) == "" {
		return config, nil
	}
	payload, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return config, nil
	}
	if err != nil {
		return Config{}, err
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	var raw rawConfig
	if err := decoder.Decode(&raw); err != nil {
		return Config{}, fmt.Errorf("configuración hunter inválida: %w", err)
	}
	if guard, ok := number(raw.PriceGuardPercent); ok && guard.Sign() > 0 {
		config.PriceGuardPercent = guard
		config.Guard = NewGuard(guard)
	}
	for _, item := range raw.Markets {
		code := strings.TrimSpace(item.Code)
		if code == "" {
			continue
		}
		buyMax, _ := number(item.BuyMaxRate)
		sellMin, _ := number(item.SellMinRate)
		purchaseMax, _ := number(item.PurchaseMaxQusd)
		purchaseMin, _ := number(item.PurchaseMinQusd)
		fee, _ := number(item.OutgoingFee)
		config.Markets[code] = Market{
			Active: boolean(item.Active, false), BuyMaxRate: buyMax, SellMinRate: sellMin,
			PurchaseMaxQusd: purchaseMax, PurchaseMinQusd: purchaseMin, OutgoingFee: fee,
			HuntBuy: boolean(item.HuntBuyEnabled, true), HuntSell: boolean(item.HuntSellEnabled, true),
		}
	}
	return config, nil
}

// Evaluation es la decisión de una oferta.
type Evaluation struct {
	OfferUUID string
	Coin      string
	Side      string
	Amount    decimal.Value
	Receive   decimal.Value
	Rate      decimal.Value
	Median    decimal.Value
	Decision  string
	Reason    string
	// OfferKind y el rango permiten que el core dimensione ofertas flexibles
	// en vez de rechazarlas por superar el máximo del mercado.
	OfferKind        string
	Available        decimal.Value
	OrderMin         decimal.Value
	OrderMax         decimal.Value
	OfferType        string
	CounterpartyID   string
	CounterpartyName string
	ObservedAt       int64
	// Source identifica si la oportunidad llegó por stream, webhook o poll.
	Source string
	// ReceivedAt es cuándo el hunter recibió la oferta (epoch ms).
	ReceivedAt int64
	// EventID es el identificador idempotente del candidato.
	EventID string
}

func offerObservedAt(value string) int64 {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return 0
	}
	return parsed.UnixMilli()
}

// MarshalJSON expone tasas como texto decimal estable, sin serializar big.Rat.
func (e Evaluation) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		OfferUUID        string `json:"offerUuid"`
		Coin             string `json:"coin"`
		Side             string `json:"side"`
		Amount           string `json:"amount"`
		Receive          string `json:"receive"`
		Rate             string `json:"rate"`
		Median           string `json:"median"`
		Decision         string `json:"decision"`
		Reason           string `json:"reason"`
		OfferKind        string `json:"offerKind,omitempty"`
		Available        string `json:"available,omitempty"`
		OrderMin         string `json:"orderMin,omitempty"`
		OrderMax         string `json:"orderMax,omitempty"`
		OfferType        string `json:"offerType,omitempty"`
		CounterpartyID   string `json:"counterpartyId,omitempty"`
		CounterpartyName string `json:"counterpartyName,omitempty"`
		ObservedAt       int64  `json:"observedAt"`
		Source           string `json:"source,omitempty"`
		ReceivedAt       int64  `json:"receivedAt,omitempty"`
		EventID          string `json:"eventId,omitempty"`
	}{
		OfferUUID: e.OfferUUID, Coin: e.Coin, Side: e.Side,
		Amount: e.Amount.Format(8), Receive: e.Receive.Format(8),
		Rate: e.Rate.Format(8), Median: e.Median.Format(8),
		Decision: e.Decision, Reason: e.Reason,
		OfferKind: e.OfferKind, Available: e.Available.Format(8),
		OrderMin: e.OrderMin.Format(8), OrderMax: e.OrderMax.Format(8),
		OfferType: e.OfferType, CounterpartyID: e.CounterpartyID,
		CounterpartyName: e.CounterpartyName,
		ObservedAt:       e.ObservedAt,
		Source:           e.Source,
		ReceivedAt:       e.ReceivedAt,
		EventID:          e.EventID,
	})
}

// Guard precalcula los factores del guardián de precio para no repetir
// divisiones y restas en cada oferta.
type Guard struct {
	Percent       decimal.Value
	Fraction      decimal.Value
	FloorFactor   decimal.Value
	CeilingFactor decimal.Value
}

// NewGuard construye los factores una sola vez por configuración.
func NewGuard(percent decimal.Value) Guard {
	fraction, err := percent.Div(decimal.FromInt(100))
	if err != nil {
		fraction = decimal.Zero()
	}
	one := decimal.FromInt(1)
	return Guard{
		Percent:       percent,
		Fraction:      fraction,
		FloorFactor:   one.Sub(fraction),
		CeilingFactor: one.Add(fraction),
	}
}

// Evaluate conserva la firma histórica para tests y llamadores puntuales.
// El servicio hunter usa EvaluateWithGuard con los factores precargados.
func Evaluate(offer qvapay.Offer, average qvapay.Average, market Market, guard decimal.Value) Evaluation {
	return EvaluateWithGuard(offer, average, market, NewGuard(guard))
}

// EvaluateWithGuard clasifica una oferta P2P. decision puede ser auto_buy,
// manual_sell, blocked o ignored.
func EvaluateWithGuard(offer qvapay.Offer, average qvapay.Average, market Market, guard Guard) Evaluation {
	available := offer.AvailableAmount
	if available.Sign() <= 0 {
		available = offer.Amount
	}
	counterpartyID, counterpartyName := offerCounterpartyIdentity(offer)
	evaluation := Evaluation{
		OfferUUID:        offer.UUID,
		Coin:             offer.Coin,
		Amount:           offer.Amount,
		Receive:          offer.Receive,
		Rate:             decimal.Zero(),
		Median:           decimal.Zero(),
		Decision:         "ignored",
		OfferKind:        offer.OfferKind,
		Available:        available,
		OrderMin:         offer.OrderMin,
		OrderMax:         offer.OrderMax,
		OfferType:        offer.Type,
		CounterpartyID:   counterpartyID,
		CounterpartyName: counterpartyName,
		ObservedAt:       offer.ObservedAt,
	}
	if evaluation.ObservedAt == 0 {
		evaluation.ObservedAt = offerObservedAt(offer.UpdatedAt)
	}
	if offer.Status != "open" || offer.Amount.Sign() <= 0 || offer.Receive.Sign() <= 0 {
		evaluation.Reason = "Oferta no abierta o importes no positivos"
		return evaluation
	}
	if offer.OnlyVIP == nil || *offer.OnlyVIP {
		evaluation.Reason = "Restricción VIP o indicador no disponible"
		return evaluation
	}
	if offer.Paused() || offer.RequirementsMet != nil && !*offer.RequirementsMet {
		evaluation.Reason = "Oferta pausada o no cumple los requisitos del anunciante"
		return evaluation
	}
	rate := offer.Rate
	if !offer.RateFromAmounts || rate.Sign() <= 0 {
		var err error
		rate, err = offer.Receive.Div(offer.Amount)
		if err != nil {
			evaluation.Reason = "No se pudo calcular la tasa"
			return evaluation
		}
	}
	evaluation.Rate = rate
	if !market.Active {
		evaluation.Reason = "Mercado inactivo"
		return evaluation
	}

	switch offer.Type {
	case "sell":
		evaluation.Side = "buy"
		if !market.HuntBuy {
			evaluation.Reason = "Cacería de compra detenida"
			return evaluation
		}
		// El mínimo se comprueba sobre lo disponible: para fijas es el importe
		// tomable y para flexibles el saldo que aún admite la oferta.
		if market.PurchaseMinQusd.Sign() > 0 && available.Cmp(market.PurchaseMinQusd) < 0 {
			evaluation.Reason = fmt.Sprintf(
				"Por debajo del mínimo de %s QUSD por compra",
				market.PurchaseMinQusd.Compact(),
			)
			return evaluation
		}
		// Una oferta flexible puede publicar más QUSD de los que el mercado
		// permite por operación: el core la dimensiona en vez de descartarla.
		if offer.OfferKind != "flexible" && market.PurchaseMaxQusd.Sign() > 0 &&
			offer.Amount.Cmp(market.PurchaseMaxQusd) > 0 {
			evaluation.Reason = fmt.Sprintf("Supera límite de %s QUSD por compra", market.PurchaseMaxQusd.Compact())
			return evaluation
		}
		if market.BuyMaxRate.Sign() > 0 && rate.Cmp(market.BuyMaxRate) > 0 {
			evaluation.Reason = fmt.Sprintf("Supera máximo de compra (%s)", market.BuyMaxRate.Compact())
			return evaluation
		}
		if market.OutgoingFee.Sign() > 0 {
			effectiveRate, err := offer.Receive.Add(market.OutgoingFee).Div(offer.Amount)
			if err != nil || market.BuyMaxRate.Sign() > 0 && effectiveRate.Cmp(market.BuyMaxRate) > 0 {
				evaluation.Decision = "blocked"
				evaluation.Reason = fmt.Sprintf("La tasa efectiva %s supera el máximo de compra (%s)", effectiveRate.Compact(), market.BuyMaxRate.Compact())
				return evaluation
			}
		}
		median := average.MedianSell
		if median.Sign() <= 0 {
			evaluation.Decision = "blocked"
			evaluation.Reason = "Mediana P2P no disponible; compra automática bloqueada"
			return evaluation
		}
		evaluation.Median = median
		floor := median.Mul(guard.FloorFactor)
		if rate.Cmp(floor) < 0 {
			evaluation.Decision = "blocked"
			evaluation.Reason = fmt.Sprintf("%s%% por debajo de la mediana de venta (%s)", guard.Percent.Compact(), median.Compact())
			return evaluation
		}
		evaluation.Decision = "auto_buy"
		evaluation.Reason = "Compra automática elegible"
		return evaluation

	case "buy":
		evaluation.Side = "sell"
		if !market.HuntSell {
			evaluation.Reason = "Cacería de venta detenida"
			return evaluation
		}
		if market.SellMinRate.Sign() > 0 && rate.Cmp(market.SellMinRate) < 0 {
			evaluation.Reason = fmt.Sprintf("No alcanza mínimo de venta (%s)", market.SellMinRate.Compact())
			return evaluation
		}
		median := average.MedianBuy
		if median.Sign() <= 0 {
			evaluation.Decision = "blocked"
			evaluation.Reason = "Mediana P2P no disponible; venta bloqueada"
			return evaluation
		}
		evaluation.Median = median
		ceiling := median.Mul(guard.CeilingFactor)
		if rate.Cmp(ceiling) > 0 {
			evaluation.Decision = "blocked"
			evaluation.Reason = fmt.Sprintf("%s%% por encima de la mediana de compra (%s)", guard.Percent.Compact(), median.Compact())
			return evaluation
		}
		evaluation.Decision = "manual_sell"
		evaluation.Reason = "Venta elegible con aplicación manual"
		return evaluation
	default:
		evaluation.Reason = "Tipo de oferta desconocido"
		return evaluation
	}
}

func boolean(value any, fallback bool) bool {
	switch typed := value.(type) {
	case nil:
		return fallback
	case bool:
		return typed
	case string:
		switch strings.ToLower(strings.TrimSpace(typed)) {
		case "1", "true":
			return true
		case "0", "false":
			return false
		}
	case json.Number:
		return typed.String() == "1"
	case float64:
		return typed == 1
	}
	return fallback
}

func number(value any) (decimal.Value, bool) {
	switch typed := value.(type) {
	case nil:
		return decimal.Zero(), false
	case json.Number:
		parsed, err := decimal.Parse(typed.String())
		return parsed, err == nil
	case float64:
		parsed, err := decimal.Parse(fmt.Sprintf("%v", typed))
		return parsed, err == nil
	case string:
		parsed, err := decimal.Parse(strings.TrimSpace(typed))
		return parsed, err == nil
	default:
		return decimal.Zero(), false
	}
}

type offerParty struct {
	UUID     string `json:"uuid"`
	Username string `json:"username"`
	Name     string `json:"name"`
}

func parseOfferParty(raw json.RawMessage) (offerParty, bool) {
	if len(raw) == 0 {
		return offerParty{}, false
	}
	var party offerParty
	if json.Unmarshal(raw, &party) != nil {
		return offerParty{}, false
	}
	return party, true
}

func offerPartyName(party offerParty) string {
	for _, candidate := range []string{party.Username, party.Name} {
		if name := strings.TrimSpace(candidate); name != "" {
			return strings.TrimPrefix(name, "@")
		}
	}
	return ""
}

// offerCounterpartyIdentity extrae UUID y nombre en una sola pasada. Antes
// Evaluate deserializaba User/Peer dos veces (una por cada helper).
func offerCounterpartyIdentity(offer qvapay.Offer) (string, string) {
	var id, name string
	for _, raw := range []json.RawMessage{offer.User, offer.Peer} {
		party, ok := parseOfferParty(raw)
		if !ok {
			continue
		}
		if id == "" {
			id = strings.TrimSpace(party.UUID)
		}
		if name == "" {
			name = offerPartyName(party)
		}
	}
	return id, name
}

// offerCounterparty devuelve el creador de la oferta, que es la contraparte de
// la operación. Si no viene en User, usa Peer.
func offerCounterpartyName(offer qvapay.Offer) string {
	for _, raw := range []json.RawMessage{offer.User, offer.Peer} {
		if party, ok := parseOfferParty(raw); ok {
			if name := offerPartyName(party); name != "" {
				return name
			}
		}
	}
	return ""
}

func offerCounterparty(offer qvapay.Offer) string {
	for _, raw := range []json.RawMessage{offer.User, offer.Peer} {
		if party, ok := parseOfferParty(raw); ok {
			if uuid := strings.TrimSpace(party.UUID); uuid != "" {
				return uuid
			}
		}
	}
	return ""
}
