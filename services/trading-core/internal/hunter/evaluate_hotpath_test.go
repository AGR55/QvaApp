package hunter

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/AGR55/QvaApp/services/shared/decimal"
	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/qvapay"
)

// TestEvaluateBehaviorSnapshot fija el contrato observable de Evaluate antes de
// tocar el camino caliente. Cualquier optimización debe conservar estas
// decisiones, motivos, tasas y datos de contraparte.
func TestEvaluateBehaviorSnapshot(t *testing.T) {
	baseMarket := market()
	baseMarket.PurchaseMinQusd = decimal.Zero()
	averages := qvapay.Average{
		MedianBuy:  decimal.MustParse("1000"),
		MedianSell: decimal.MustParse("2000"),
	}
	notVIP := false
	vip := true

	type testCase struct {
		name       string
		offer      qvapay.Offer
		average    qvapay.Average
		market     Market
		decision   string
		side       string
		rate       string
		reasonPart string
		uuid       string
		counter    string
		observedAt int64
	}

	tests := []testCase{
		{
			name: "compra elegible con contraparte en User",
			offer: qvapay.Offer{
				UUID: "sell-1", Coin: "BANK_CUP", Type: "sell", Status: "open",
				Amount: decimal.MustParse("10"), Receive: decimal.MustParse("18000"),
				OnlyVIP: &notVIP, UpdatedAt: "2026-12-11T10:00:00.000Z",
				User: json.RawMessage(`{"uuid":"user-1","username":"@alice","name":"Alice"}`),
			},
			average: averages, market: baseMarket,
			decision: "auto_buy", side: "buy", rate: "1800.00000000",
			uuid: "user-1", counter: "alice",
			observedAt: time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC).UnixMilli(),
		},
		{
			name:    "compra bloqueada por suelo",
			offer:   offerWith("sell", "10", "10000", notVIP),
			average: averages, market: baseMarket,
			decision: "blocked", side: "", rate: "1000.00000000",
			reasonPart: "por debajo de la mediana",
		},
		{
			name:    "compra ignorada por máximo",
			offer:   offerWith("sell", "10", "30000", notVIP),
			average: averages, market: baseMarket,
			decision: "ignored", reasonPart: "Supera máximo de compra",
		},
		{
			name:    "compra con fee de salida elegible",
			offer:   offerWith("sell", "10", "18000", notVIP),
			average: averages, market: func() Market {
				m := baseMarket
				m.OutgoingFee = decimal.MustParse("500")
				return m
			}(),
			decision: "auto_buy", side: "buy", rate: "1800.00000000",
		},
		{
			name:    "compra con fee de salida bloqueada",
			offer:   offerWith("sell", "10", "18000", notVIP),
			average: averages, market: func() Market {
				m := baseMarket
				m.OutgoingFee = decimal.MustParse("3000")
				return m
			}(),
			decision: "blocked", reasonPart: "tasa efectiva",
		},
		{
			name:    "compra sin mediana",
			offer:   offerWith("sell", "10", "18000", notVIP),
			average: qvapay.Average{}, market: baseMarket,
			decision: "blocked", reasonPart: "Mediana P2P no disponible",
		},
		{
			name:    "compra por debajo del mínimo del mercado",
			offer:   offerWith("sell", "0.5", "900", notVIP),
			average: averages, market: func() Market {
				m := baseMarket
				m.PurchaseMinQusd = decimal.MustParse("1")
				return m
			}(),
			decision: "ignored", reasonPart: "mínimo",
		},
		{
			name: "compra flexible por debajo del disponible mínimo",
			offer: func() qvapay.Offer {
				o := offerWith("sell", "10", "18000", notVIP)
				o.OfferKind = "flexible"
				o.AvailableAmount = decimal.MustParse("0.5")
				return o
			}(),
			average: averages, market: func() Market {
				m := baseMarket
				m.PurchaseMinQusd = decimal.MustParse("1")
				return m
			}(),
			decision: "ignored", reasonPart: "mínimo",
		},
		{
			name: "venta elegible usa User como contraparte",
			offer: func() qvapay.Offer {
				o := offerWith("buy", "10", "11000", notVIP)
				o.User = json.RawMessage(`{"uuid":"owner-1","username":"owner"}`)
				o.Peer = json.RawMessage(`{"uuid":"peer-1","username":"bob","name":"Bob"}`)
				return o
			}(),
			average: averages, market: baseMarket,
			decision: "manual_sell", side: "sell", rate: "1100.00000000",
			uuid: "owner-1", counter: "owner",
		},
		{
			name: "venta usa Peer si falta User",
			offer: func() qvapay.Offer {
				o := offerWith("buy", "10", "11000", notVIP)
				o.Peer = json.RawMessage(`{"uuid":"peer-1","username":"bob","name":"Bob"}`)
				return o
			}(),
			average: averages, market: baseMarket,
			decision: "manual_sell", side: "sell", rate: "1100.00000000",
			uuid: "peer-1", counter: "bob",
		},
		{
			name:    "venta bloqueada por techo",
			offer:   offerWith("buy", "10", "20000", notVIP),
			average: averages, market: baseMarket,
			decision: "blocked", reasonPart: "por encima de la mediana",
		},
		{
			name:    "venta ignorada por mínimo de venta",
			offer:   offerWith("buy", "10", "400", notVIP),
			average: averages, market: baseMarket,
			decision: "ignored", reasonPart: "No alcanza mínimo de venta",
		},
		{
			name:    "venta sin mediana",
			offer:   offerWith("buy", "10", "11000", notVIP),
			average: qvapay.Average{}, market: baseMarket,
			decision: "blocked", reasonPart: "Mediana P2P no disponible",
		},
		{
			name: "VIP nulo se ignora",
			offer: func() qvapay.Offer {
				o := offerWith("sell", "10", "18000", notVIP)
				o.OnlyVIP = nil
				return o
			}(),
			average: averages, market: baseMarket,
			decision: "ignored", reasonPart: "VIP",
		},
		{
			name:    "VIP verdadero se ignora",
			offer:   offerWith("sell", "10", "18000", vip),
			average: averages, market: baseMarket,
			decision: "ignored", reasonPart: "VIP",
		},
		{
			name: "oferta pausada se ignora",
			offer: func() qvapay.Offer {
				o := offerWith("sell", "10", "18000", notVIP)
				o.Pause = map[string]any{"reason": "manual"}
				return o
			}(),
			average: averages, market: baseMarket,
			decision: "ignored", reasonPart: "pausada",
		},
		{
			name: "requisitos no cumplidos se ignoran",
			offer: func() qvapay.Offer {
				o := offerWith("sell", "10", "18000", notVIP)
				no := false
				o.RequirementsMet = &no
				return o
			}(),
			average: averages, market: baseMarket,
			decision: "ignored", reasonPart: "requisitos",
		},
		{
			name: "estado no abierto se ignora",
			offer: func() qvapay.Offer {
				o := offerWith("sell", "10", "18000", notVIP)
				o.Status = "cancelled"
				return o
			}(),
			average: averages, market: baseMarket,
			decision: "ignored", reasonPart: "no abierta",
		},
		{
			name: "tipo desconocido se ignora",
			offer: func() qvapay.Offer {
				o := offerWith("hold", "10", "18000", notVIP)
				return o
			}(),
			average: averages, market: baseMarket,
			decision: "ignored", reasonPart: "Tipo de oferta desconocido",
		},
		{
			name: "tasa explícita distinta de receive/amount conserva receive/amount",
			offer: func() qvapay.Offer {
				o := offerWith("sell", "10", "18000", notVIP)
				o.Rate = decimal.MustParse("2500")
				return o
			}(),
			average: averages, market: baseMarket,
			decision: "auto_buy", side: "buy", rate: "1800.00000000",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			result := Evaluate(testCase.offer, testCase.average, testCase.market, decimal.FromInt(15))
			if result.Decision != testCase.decision {
				t.Fatalf("decision = %q, quiero %q (reason=%q)", result.Decision, testCase.decision, result.Reason)
			}
			if testCase.side != "" && result.Side != testCase.side {
				t.Fatalf("side = %q, quiero %q", result.Side, testCase.side)
			}
			if testCase.rate != "" && result.Rate.Format(8) != testCase.rate {
				t.Fatalf("rate = %s, quiero %s", result.Rate.Format(8), testCase.rate)
			}
			if testCase.reasonPart != "" && !strings.Contains(result.Reason, testCase.reasonPart) {
				t.Fatalf("reason = %q, se esperaba %q", result.Reason, testCase.reasonPart)
			}
			if testCase.uuid != "" && result.CounterpartyID != testCase.uuid {
				t.Fatalf("counterpartyID = %q, quiero %q", result.CounterpartyID, testCase.uuid)
			}
			if testCase.counter != "" && result.CounterpartyName != testCase.counter {
				t.Fatalf("counterpartyName = %q, quiero %q", result.CounterpartyName, testCase.counter)
			}
			if testCase.observedAt != 0 && result.ObservedAt != testCase.observedAt {
				t.Fatalf("observedAt = %d, quiero %d", result.ObservedAt, testCase.observedAt)
			}
		})
	}
}

func offerWith(offerType, amount, receive string, onlyVIP bool) qvapay.Offer {
	return qvapay.Offer{
		UUID: "offer-" + offerType, Coin: "BANK_CUP", Type: offerType, Status: "open",
		Amount: decimal.MustParse(amount), Receive: decimal.MustParse(receive),
		OnlyVIP: &onlyVIP,
	}
}

func TestEvaluateJSONRateSemantics(t *testing.T) {
	average := qvapay.Average{MedianSell: decimal.MustParse("2000")}
	var computed, explicit qvapay.Offer
	if err := json.Unmarshal([]byte(`{
		"uuid":"computed","type":"sell","coin":"BANK_CUP","status":"open",
		"amount":"10","receive":"18000","only_vip":false
	}`), &computed); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{
		"uuid":"explicit","type":"sell","coin":"BANK_CUP","status":"open",
		"amount":"10","receive":"18000","rate":"2500","only_vip":false
	}`), &explicit); err != nil {
		t.Fatal(err)
	}
	if !computed.RateFromAmounts || explicit.RateFromAmounts {
		t.Fatalf("RateFromAmounts computed=%v explicit=%v", computed.RateFromAmounts, explicit.RateFromAmounts)
	}
	for _, item := range []qvapay.Offer{computed, explicit} {
		result := Evaluate(item, average, market(), decimal.FromInt(15))
		if result.Rate.Format(8) != "1800.00000000" {
			t.Fatalf("%s: rate = %s, quiero 1800 (receive/amount)", item.UUID, result.Rate.Format(8))
		}
		if result.Decision != "auto_buy" {
			t.Fatalf("%s: decision = %s", item.UUID, result.Decision)
		}
	}
}

// BenchmarkEvaluateRealistic mide el camino completo con User/Peer y
// UpdatedAt, como llegan del listado/stream, no solo con el mínimo struct.
func BenchmarkEvaluateRealistic(b *testing.B) {
	offers := make([]qvapay.Offer, 0, 20)
	for index := 0; index < 20; index++ {
		payload := `{
			"uuid":"offer-` + string(rune('a'+index)) + `",
			"type":"sell","coin":"BANK_CUP","status":"open",
			"amount":"10","receive":"18000",
			"available_amount":"10","order_min":"1","order_max":"50",
			"offer_kind":"fixed","only_vip":false,
			"updated_at":"2026-12-11T10:00:00.000Z",
			"User":{"uuid":"user-` + string(rune('a'+index)) + `","username":"user` + string(rune('a'+index)) + `","name":"User","kyc":true,"_count":{"P2P":10,"P2P_Peer":20}}
		}`
		var item qvapay.Offer
		if err := json.Unmarshal([]byte(payload), &item); err != nil {
			b.Fatal(err)
		}
		offers = append(offers, item)
	}
	average := qvapay.Average{
		MedianBuy: decimal.MustParse("1000"), MedianSell: decimal.MustParse("2000"),
	}
	configMarket := market()
	guard := NewGuard(decimal.FromInt(15))
	b.ReportAllocs()
	b.ResetTimer()
	for index := 0; index < b.N; index++ {
		for _, item := range offers {
			_ = EvaluateWithGuard(item, average, configMarket, guard)
		}
	}
}
