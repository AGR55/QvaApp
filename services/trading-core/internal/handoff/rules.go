// Package handoff contiene las reglas puras para decidir cuándo una oferta
// bloqueada puede traspasarse a Magda. No hace I/O ni toca el camino caliente.
package handoff

import "strings"

// Reason es el motivo enviado al puente de Magda.
type Reason string

const (
	ReasonFiatInsufficient Reason = "fiat_insufficient"
	ReasonLimitExceeded    Reason = "limit_exceeded"
	ReasonManual           Reason = "manual"
)

// ParseReason acepta únicamente los motivos del contrato del puente.
func ParseReason(raw string) (Reason, bool) {
	switch Reason(strings.ToLower(strings.TrimSpace(raw))) {
	case ReasonFiatInsufficient:
		return ReasonFiatInsufficient, true
	case ReasonLimitExceeded:
		return ReasonLimitExceeded, true
	case ReasonManual:
		return ReasonManual, true
	default:
		return "", false
	}
}

// ClassifyChecks decide a partir de los códigos de comprobaciones fallidas del
// core. Devuelve ok=false para bloqueos que no son de capital ni de una regla
// operativa que Magda pueda asumir. NotifyEligible filtra además los avisos
// para que solo se notifiquen límites en mercados operados por Magda.
func ClassifyChecks(codes []string) (Reason, bool) {
	fiat := false
	limit := false
	for _, code := range codes {
		switch strings.TrimSpace(code) {
		case "fiat_capital", "qusd_capital":
			fiat = true
		case "operation_amount", "concurrent_exposure", "daily_volume",
			"concurrent_operations", "expected_margin", "price_policy",
			"market_cooldown", "counterparty_cooldown":
			limit = true
		}
	}
	if fiat {
		return ReasonFiatInsufficient, true
	}
	if limit {
		return ReasonLimitExceeded, true
	}
	return "", false
}

// ClassifyText interpreta el motivo textual de un bloqueo de dimensionado o
// de una decisión ya persistida. Es deliberadamente conservador; los avisos
// finales aplican NotifyEligible para excluir capital y mercados no soportados.
func ClassifyText(text string) (Reason, bool) {
	normalized := strings.ToLower(strings.Join(strings.Fields(text), " "))
	if normalized == "" {
		return "", false
	}
	for _, fragment := range []string{
		"capital fiat", "fondos fiat", "saldo fiat", "fiat insuficiente",
		"capital qusd", "saldo qusd", "qusd insuficiente",
		"capital disponible no cubre", "saldo disponible", "sin fondos",
	} {
		if strings.Contains(normalized, fragment) {
			return ReasonFiatInsufficient, true
		}
	}
	for _, fragment := range []string{
		"supera el máximo", "supera el maximo", "máximo por operación",
		"maximo por operacion", "máximo permitido", "maximo permitido",
		"máximo de la oferta", "maximo de la oferta", "máximo del mercado",
		"maximo del mercado", "mínimo del mercado", "minimo del mercado",
		"mínimo de la oferta", "minimo de la oferta", "queda por debajo del mínimo",
		"queda por debajo del minimo", "límite", "limite", "exposición",
		"exposicion", "volumen diario", "operaciones simultáneas",
		"operaciones simultaneas", "margen esperado", "tasa efectiva",
		"política de precio", "politica de precio",
	} {
		if strings.Contains(normalized, fragment) {
			return ReasonLimitExceeded, true
		}
	}
	return "", false
}

// SupportedMarket indica si Magda opera actualmente el mercado. Por ahora
// solo mueve CUP (market BANK_CUP); el resto se mantiene fuera de avisos y
// candidatas de traspaso para no generar ruido.
func SupportedMarket(coin string) bool {
	return strings.EqualFold(strings.TrimSpace(coin), "BANK_CUP")
}

// NotifyEligible decide si un bloqueo amerita aviso con botón de traspaso.
// Los bloqueos por capital (propio o de Magda) son esperados y no se
// notifican; solo las reglas/límites operativos de un mercado soportado.
func NotifyEligible(coin string, reason Reason) bool {
	return SupportedMarket(coin) && reason == ReasonLimitExceeded
}

// Label devuelve la etiqueta visible del motivo para avisos y panel.
func Label(reason Reason) string {
	switch reason {
	case ReasonFiatInsufficient:
		return "Fiat insuficiente"
	case ReasonLimitExceeded:
		return "Límite operativo"
	case ReasonManual:
		return "Traspaso manual"
	default:
		return strings.TrimSpace(string(reason))
	}
}
