package hunter

import (
	"strings"
	"testing"

	"github.com/AGR55/QvaApp/services/shared/decimal"
	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/qvapay"
)

func market() Market {
	return Market{
		Active: true, BuyMaxRate: decimal.MustParse("2000"),
		SellMinRate: decimal.MustParse("500"), PurchaseMaxQusd: decimal.MustParse("50"),
		HuntBuy: true, HuntSell: true,
	}
}

func offer(offerType, amount, receive string) qvapay.Offer {
	notVIP := false
	return qvapay.Offer{
		UUID: "offer-1", Coin: "BANK_CUP", Type: offerType, Status: "open",
		Amount: decimal.MustParse(amount), Receive: decimal.MustParse(receive),
		OnlyVIP: &notVIP,
	}
}

func TestEvaluateBuyEligible(t *testing.T) {
	result := Evaluate(offer("sell", "10", "18000"), qvapay.Average{MedianSell: decimal.MustParse("2000")}, market(), decimal.FromInt(15))
	if result.Decision != "auto_buy" || result.Side != "buy" || result.Rate.Format(8) != "1800.00000000" {
		t.Fatalf("resultado inesperado: %+v", result)
	}
}

func TestEvaluateBuyBelowFloorBlocked(t *testing.T) {
	result := Evaluate(offer("sell", "10", "10000"), qvapay.Average{MedianSell: decimal.MustParse("2000")}, market(), decimal.FromInt(15))
	if result.Decision != "blocked" {
		t.Fatalf("decisión = %s, quiero blocked", result.Decision)
	}
}

func TestEvaluateBuyAboveMaxIgnored(t *testing.T) {
	result := Evaluate(offer("sell", "10", "30000"), qvapay.Average{MedianSell: decimal.MustParse("2000")}, market(), decimal.FromInt(15))
	if result.Decision != "ignored" {
		t.Fatalf("decisión = %s, quiero ignored", result.Decision)
	}
}

func TestEvaluateSellEligible(t *testing.T) {
	result := Evaluate(offer("buy", "10", "11000"), qvapay.Average{MedianBuy: decimal.MustParse("1000")}, market(), decimal.FromInt(15))
	if result.Decision != "manual_sell" || result.Side != "sell" {
		t.Fatalf("resultado inesperado: %+v", result)
	}
}

func TestEvaluateSellAboveCeilingBlocked(t *testing.T) {
	result := Evaluate(offer("buy", "10", "20000"), qvapay.Average{MedianBuy: decimal.MustParse("1000")}, market(), decimal.FromInt(15))
	if result.Decision != "blocked" {
		t.Fatalf("decisión = %s, quiero blocked", result.Decision)
	}
}

func TestEvaluateMissingMedian(t *testing.T) {
	result := Evaluate(offer("sell", "10", "18000"), qvapay.Average{}, market(), decimal.FromInt(15))
	if result.Decision != "blocked" {
		t.Fatalf("decisión = %s, quiero blocked", result.Decision)
	}
}

func TestLoadConfig(t *testing.T) {
	path := t.TempDir() + "/config.json"
	if err := writeFile(path, `{"price_guard_percent":12,"markets":[{"code":"BANK_CUP","active":true,"buy_max_rate":2000,"sell_min_rate":500,"purchase_max_qusd":50,"outgoing_transfer_fee":5,"hunt_buy_enabled":true,"hunt_sell_enabled":false}]}`); err != nil {
		t.Fatal(err)
	}
	config, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if config.PriceGuardPercent.Format(0) != "12" {
		t.Fatalf("guard = %s", config.PriceGuardPercent.Format(0))
	}
	wantGuard := NewGuard(decimal.MustParse("12"))
	if config.Guard.Fraction.Cmp(wantGuard.Fraction) != 0 ||
		config.Guard.FloorFactor.Cmp(wantGuard.FloorFactor) != 0 ||
		config.Guard.CeilingFactor.Cmp(wantGuard.CeilingFactor) != 0 {
		t.Fatalf("guard precalculado = %+v", config.Guard)
	}
	item := config.Markets["BANK_CUP"]
	if !item.Active || !item.HuntBuy || item.HuntSell || item.BuyMaxRate.Format(0) != "2000" {
		t.Fatalf("mercado inesperado: %+v", item)
	}
}

func BenchmarkEvaluate(b *testing.B) {
	offers := make([]qvapay.Offer, 0, 20)
	for index := 0; index < 20; index++ {
		item := offer("sell", "10", "18000")
		item.UUID = string(rune('a' + index))
		offers = append(offers, item)
	}
	average := qvapay.Average{MedianSell: decimal.MustParse("2000")}
	configMarket := market()
	b.ResetTimer()
	for index := 0; index < b.N; index++ {
		for _, item := range offers {
			_ = Evaluate(item, average, configMarket, decimal.FromInt(15))
		}
	}
}

func TestEvaluateBuyBelowMarketMinimumIgnored(t *testing.T) {
	market := market()
	market.PurchaseMinQusd = decimal.MustParse("1")
	result := Evaluate(offer("sell", "0.5", "900"), qvapay.Average{MedianSell: decimal.MustParse("2000")}, market, decimal.FromInt(15))
	if result.Decision != "ignored" {
		t.Fatalf("decisión = %s, quiero ignored", result.Decision)
	}
	if !strings.Contains(result.Reason, "mínimo") {
		t.Fatalf("reason = %q, se esperaba mención al mínimo", result.Reason)
	}
}

func TestEvaluateBuyAtMarketMinimumEligible(t *testing.T) {
	market := market()
	market.PurchaseMinQusd = decimal.MustParse("1")
	result := Evaluate(offer("sell", "1", "1800"), qvapay.Average{MedianSell: decimal.MustParse("2000")}, market, decimal.FromInt(15))
	if result.Decision != "auto_buy" {
		t.Fatalf("decisión = %s, quiero auto_buy (%s)", result.Decision, result.Reason)
	}
}

func TestEvaluateFlexibleBuyBelowAvailableMinimumIgnored(t *testing.T) {
	market := market()
	market.PurchaseMinQusd = decimal.MustParse("1")
	item := offer("sell", "10", "18000")
	item.OfferKind = "flexible"
	item.AvailableAmount = decimal.MustParse("0.5")
	result := Evaluate(item, qvapay.Average{MedianSell: decimal.MustParse("2000")}, market, decimal.FromInt(15))
	if result.Decision != "ignored" {
		t.Fatalf("decisión = %s, quiero ignored", result.Decision)
	}
	if !strings.Contains(result.Reason, "mínimo") {
		t.Fatalf("reason = %q, se esperaba mención al mínimo", result.Reason)
	}
}

func TestLoadConfigParsesPurchaseMinQusd(t *testing.T) {
	path := t.TempDir() + "/config.json"
	if err := writeFile(path, `{"markets":[{"code":"BANK_CUP","active":true,"buy_max_rate":2000,"sell_min_rate":500,"purchase_max_qusd":50,"purchase_min_qusd":1.5,"hunt_buy_enabled":true,"hunt_sell_enabled":true}]}`); err != nil {
		t.Fatal(err)
	}
	config, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := config.Markets["BANK_CUP"].PurchaseMinQusd.Compact(); got != "1.5" {
		t.Fatalf("PurchaseMinQusd = %q, quiero 1.5", got)
	}
}
