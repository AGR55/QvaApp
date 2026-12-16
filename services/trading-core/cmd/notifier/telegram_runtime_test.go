package main

import "testing"

func TestTelegramHelpers(t *testing.T) {
	config := map[string]any{"markets": []any{
		map[string]any{"code": "CLASICA", "label": "Clásica", "buyMaxRate": 1.071},
	}}
	market := findMarket(config, "clasica")
	if market == nil || asFloat(market["buyMaxRate"]) != 1.071 {
		t.Fatalf("market = %+v", market)
	}
	if findMarket(config, "NOPE") != nil {
		t.Fatal("no debía encontrar el mercado")
	}
	if money(1.5) != "1.50" || truncate("abcdef", 3) != "abc…" {
		t.Fatal("formato inesperado")
	}
	if helpText() == "" {
		t.Fatal("ayuda vacía")
	}
}

func TestOfferStatsSeparaCompraVentaYCalculaMediana(t *testing.T) {
	dashboard := map[string]any{"market": map[string]any{"CLASICA": map[string]any{
		"offers": []any{
			map[string]any{"type": "buy", "rate": 1.10, "status": "open"},
			map[string]any{"type": "buy", "rate": 1.20, "status": "open"},
			map[string]any{"type": "sell", "rate": 1.30, "status": "open"},
			map[string]any{"type": "sell", "rate": 1.40, "status": "open"},
			map[string]any{"type": "sell", "rate": 1.50, "status": "paused"},
		},
	}}}
	buyCount, sellCount, buyMedian, sellMedian := offerStats(dashboard, "CLASICA")
	if buyCount != 2 || sellCount != 2 {
		t.Fatalf("counts buy=%d sell=%d", buyCount, sellCount)
	}
	if buyMedian != 1.15 || sellMedian != 1.35 {
		t.Fatalf("medians buy=%v sell=%v", buyMedian, sellMedian)
	}
}

func TestOfferSideStatsUsaConteoPorLadoCuandoNoHayOfertas(t *testing.T) {
	average := map[string]any{"countBuy": 79.0, "countSell": 363.0, "medianBuy": 1.06, "medianSell": 1.07}
	buyMedian, buyLabel := offerSideStats(average, "buy", 0, 0)
	sellMedian, sellLabel := offerSideStats(average, "sell", 0, 0)
	if buyMedian != 1.06 || buyLabel != "79 ofertas" || sellMedian != 1.07 || sellLabel != "363 ofertas" {
		t.Fatalf("buy=%v/%s sell=%v/%s", buyMedian, buyLabel, sellMedian, sellLabel)
	}
}

func TestOfferSideStatsPrefiereLaMedianaOficialCompleta(t *testing.T) {
	average := map[string]any{"countSell": 413.0, "medianSell": 1140.0, "averageSell": 1138.0}
	median, label := offerSideStats(average, "sell", 9, 1180)
	if median != 1140 || label != "413 ofertas" {
		t.Fatalf("median=%v label=%s, quiero 1140/413 ofertas", median, label)
	}

	liveMedian, liveLabel := offerSideStats(map[string]any{}, "sell", 9, 1180)
	if liveMedian != 1180 || liveLabel != "9 ofertas" {
		t.Fatalf("fallback live = %v/%s", liveMedian, liveLabel)
	}
}

func TestResolveMarketReferenceByCodeLabelAndAccent(t *testing.T) {
	config := map[string]any{"markets": []any{
		map[string]any{"code": "CLASICA", "label": "Clásica"},
		map[string]any{"code": "BANDECPREPAGO", "label": "Tropical"},
		map[string]any{"code": "BANK_CUP", "label": "CUP"},
		map[string]any{"code": "BANCO_METRO", "label": "Banco Metropolitano"},
	}}
	cases := map[string]string{
		"clasica":             "CLASICA",
		"Clásica":             "CLASICA",
		"CLASICA":             "CLASICA",
		"tropical":            "BANDECPREPAGO",
		"cup":                 "BANK_CUP",
		"banco metropolitano": "BANCO_METRO",
	}
	for reference, want := range cases {
		market, err := resolveMarketReference(config, reference)
		if err != nil || asString(market["code"]) != want {
			t.Fatalf("%q => %+v err=%v, quiero %s", reference, market, err, want)
		}
	}
	if _, err := resolveMarketReference(config, "noexiste"); err == nil {
		t.Fatal("se esperaba error para un mercado inexistente")
	}
	ambiguous := map[string]any{"markets": []any{
		map[string]any{"code": "A", "label": "Mismo"},
		map[string]any{"code": "B", "label": "Mismo"},
	}}
	if _, err := resolveMarketReference(ambiguous, "mismo"); err == nil {
		t.Fatal("se esperaba error para un nombre ambiguo")
	}
}
