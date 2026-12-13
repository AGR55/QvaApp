package edge

import (
	"context"
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/AGR55/QvaApp/services/trading-core/internal/runtimeconfig"
)

// dashboardPriceAlerts es la vista de desvíos que consume el panel web. Usa
// el mismo umbral que el bot (shadow.runtime_settings) y la mediana del mismo
// lado de las ofertas live, con la mediana histórica como respaldo.
type dashboardPriceAlerts struct {
	Enabled bool                      `json:"enabled"`
	Percent float64                   `json:"percent"`
	Items   []dashboardPriceDeviation `json:"items"`
}

type dashboardPriceDeviation struct {
	Coin      string  `json:"coin"`
	Label     string  `json:"label"`
	Currency  string  `json:"currency"`
	Side      string  `json:"side"`
	Current   float64 `json:"current"`
	Reference float64 `json:"reference"`
	Percent   float64 `json:"percent"`
	Valid     bool    `json:"valid"`
	Status    string  `json:"status"`
	Count     int     `json:"count"`
}

func (api *DashboardAPI) priceAlerts(
	ctx context.Context,
	markets []runtimeconfig.Market,
	market map[string]any,
	averages map[string]any,
) dashboardPriceAlerts {
	summary := dashboardPriceAlerts{
		Enabled: true,
		Percent: 3,
		Items:   []dashboardPriceDeviation{},
	}
	if api.Settings != nil {
		raw, found, err := api.Settings.GetSetting(ctx, "notifier.price_alerts")
		if err == nil && found {
			var settings struct {
				Enabled *bool    `json:"enabled"`
				Percent *float64 `json:"percent"`
			}
			if json.Unmarshal(raw, &settings) == nil {
				if settings.Enabled != nil {
					summary.Enabled = *settings.Enabled
				}
				if settings.Percent != nil && *settings.Percent > 0 && *settings.Percent <= 100 {
					summary.Percent = *settings.Percent
				}
			}
		}
	}
	for _, item := range markets {
		if !item.Active {
			continue
		}
		buyReference, buyCount := priceReference(market, averages, item.Code, "buy")
		sellReference, sellCount := priceReference(market, averages, item.Code, "sell")
		summary.Items = append(summary.Items,
			priceDeviationItem(item, "buy", item.BuyMaxRate, buyReference, buyCount, summary.Percent),
			priceDeviationItem(item, "sell", item.SellMinRate, sellReference, sellCount, summary.Percent),
		)
	}
	return summary
}

func priceDeviationItem(
	market runtimeconfig.Market,
	side string,
	current, reference float64,
	count int,
	threshold float64,
) dashboardPriceDeviation {
	item := dashboardPriceDeviation{
		Coin: market.Code, Label: market.Label, Currency: market.Currency,
		Side: side, Current: current, Reference: reference,
		Status: "neutral", Count: count,
	}
	if current <= 0 || reference <= 0 {
		return item
	}
	item.Valid = true
	item.Percent = (current - reference) / reference * 100
	favorable := (side == "buy" && item.Percent <= 0) || (side == "sell" && item.Percent >= 0)
	if favorable || math.Abs(item.Percent) < threshold {
		item.Status = "green"
	} else {
		item.Status = "red"
	}
	return item
}

func priceReference(
	market map[string]any,
	averages map[string]any,
	coin, side string,
) (float64, int) {
	average := priceMap(averages[coin])
	medianKey, averageKey, countKey := "medianBuy", "averageBuy", "countBuy"
	if side == "sell" {
		medianKey, averageKey, countKey = "medianSell", "averageSell", "countSell"
	}
	// La mediana oficial abarca toda la ventana de QvaPay. La página viva del
	// panel es una muestra corta y sólo debe usarse si falta la oficial.
	if reference := priceFloat(average[medianKey]); reference > 0 {
		return reference, int(priceFloat(average[countKey]))
	}

	entry := priceMap(market[coin])
	offers := priceList(entry["offers"])
	rates := make([]float64, 0, len(offers))
	for _, raw := range offers {
		offer := priceMap(raw)
		status := priceString(offer["status"])
		if status != "" && status != "open" {
			continue
		}
		if priceString(offer["type"]) != side {
			continue
		}
		rate := priceFloat(offer["rate"])
		if rate <= 0 {
			continue
		}
		rates = append(rates, rate)
	}
	if len(rates) > 0 {
		return priceMedian(rates), len(rates)
	}
	reference := priceFloat(average[averageKey])
	return reference, int(priceFloat(average[countKey]))
}

func priceMedian(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sort.Float64s(values)
	middle := len(values) / 2
	if len(values)%2 == 1 {
		return values[middle]
	}
	return (values[middle-1] + values[middle]) / 2
}

func priceMap(value any) map[string]any {
	if mapped, ok := value.(map[string]any); ok {
		return mapped
	}
	return map[string]any{}
}

func priceList(value any) []any {
	if list, ok := value.([]any); ok {
		return list
	}
	return nil
}

func priceString(value any) string {
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text)
	}
	return ""
}

func priceFloat(value any) float64 {
	switch typed := value.(type) {
	case float64:
		return typed
	case float32:
		return float64(typed)
	case int:
		return float64(typed)
	case int64:
		return float64(typed)
	case json.Number:
		parsed, _ := typed.Float64()
		return parsed
	case string:
		parsed, _ := strconv.ParseFloat(strings.TrimSpace(typed), 64)
		return parsed
	}
	return 0
}
