package edge

import (
	"testing"

	"github.com/AGR55/QvaApp/services/shared/decimal"
	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/qvapay"
)

func TestLiveOfferMapExposesFlexibleRange(t *testing.T) {
	offer := qvapay.Offer{
		UUID:            "range-1",
		Type:            "buy",
		Coin:            "BANK_CUP",
		Amount:          decimal.MustParse("100"),
		Receive:         decimal.MustParse("110000"),
		Rate:            decimal.MustParse("1100"),
		Status:          "open",
		AvailableAmount: decimal.MustParse("40"),
		ReservedAmount:  decimal.MustParse("0"),
		OrderMin:        decimal.MustParse("5"),
		OrderMax:        decimal.MustParse("20"),
		OfferKind:       "flexible",
		UpdatedAt:       "2026-12-10T16:00:00Z",
	}
	mapped := liveOfferMap(offer, 1)
	if mapped["offerKind"] != "flexible" {
		t.Fatalf("offerKind = %v", mapped["offerKind"])
	}
	if mapped["orderMin"] != 5.0 || mapped["orderMax"] != 20.0 {
		t.Fatalf("rango = %v–%v", mapped["orderMin"], mapped["orderMax"])
	}
	if mapped["availableAmount"] != 40.0 {
		t.Fatalf("availableAmount = %v", mapped["availableAmount"])
	}
}

func TestLiveOfferMapDefaultsFixedKind(t *testing.T) {
	offer := qvapay.Offer{
		UUID:    "fixed-1",
		Type:    "sell",
		Coin:    "CLASICA",
		Amount:  decimal.MustParse("10"),
		Receive: decimal.MustParse("11"),
		Status:  "open",
	}
	mapped := liveOfferMap(offer, 123)
	if mapped["offerKind"] != "fixed" {
		t.Fatalf("offerKind = %v", mapped["offerKind"])
	}
	if mapped["rate"] != 1.1 {
		t.Fatalf("rate = %v", mapped["rate"])
	}
	if mapped["updatedAt"] != int64(123) {
		t.Fatalf("updatedAt = %v", mapped["updatedAt"])
	}
}
