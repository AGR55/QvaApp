package main

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/AGR55/QvaApp/services/trading-core/internal/notifier"
)

// adjustFiatCommand mantiene el formato histórico /fiat MERCADO IMPORTE para
// declarar un saldo absoluto y añade /fiat MERCADO +IMPORTE o -IMPORTE para
// sumar/restar sobre el saldo vigente. El ajuste relativo se aplica en el edge
// dentro de la misma transacción que el libro fiat, sin leer y reescribir la
// configuración desde el bot.
func (runtime *telegramRuntime) adjustFiatCommand(ctx context.Context, args []string) (string, notifier.InlineKeyboard) {
	if len(args) < 2 {
		return "Uso: /fiat MERCADO|NOMBRE IMPORTE|+IMPORTE|-IMPORTE", mainMenu()
	}
	reference := strings.Join(args[:len(args)-1], " ")
	raw := strings.TrimSpace(args[len(args)-1])
	value, err := strconv.ParseFloat(strings.ReplaceAll(raw, ",", "."), 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return "❌ Importe inválido.", mainMenu()
	}
	relative := strings.HasPrefix(raw, "+") || strings.HasPrefix(raw, "-")
	if !relative {
		if value < 0 {
			return "❌ Importe inválido.", mainMenu()
		}
		return runtime.setMarketNumber(ctx, args, "fiatBalance", "saldo fiat")
	}
	if value == 0 {
		return "❌ El ajuste debe ser distinto de cero.", mainMenu()
	}
	config, err := runtime.edge.config(ctx)
	if err != nil {
		return "❌ " + err.Error(), mainMenu()
	}
	market, err := resolveMarketReference(config, reference)
	if err != nil {
		return "❌ " + err.Error(), mainMenu()
	}
	code := asString(market["code"])
	label := asString(market["label"])
	if strings.TrimSpace(label) == "" {
		label = code
	}

	data, err := runtime.edge.adjustFiat(ctx, map[string]any{
		"coin":           code,
		"delta":          value,
		"idempotencyKey": "tg-" + newRateToken(),
		"reason":         fmt.Sprintf("Ajuste manual desde Telegram: /fiat %s %s", label, raw),
	})
	if err != nil {
		return "❌ " + err.Error(), mainMenu()
	}
	currency := asString(data["currency"])
	before := asFloat(data["before"])
	after := asFloat(data["after"])
	if !asBool(data["applied"]) {
		return "ℹ️ Ese ajuste ya estaba registrado; no se volvió a aplicar.", mainMenu()
	}
	sign := "+"
	if value < 0 {
		sign = "-"
	}
	return fmt.Sprintf("✅ Saldo fiat ajustado · %s\n\nMovimiento: %s%s %s\nAntes: %s %s\nAhora: %s %s",
		label, sign, money(math.Abs(value)), currency,
		money(before), currency, money(after), currency), mainMenu()
}
