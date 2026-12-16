package main

import (
	"context"
	"net/http"
	"strings"

	"github.com/AGR55/QvaApp/services/trading-core/internal/handoff"
	"github.com/AGR55/QvaApp/services/trading-core/internal/notifier"
)

const handoffCallbackPrefix = "handoff:"

func parseHandoffCallback(data string) (string, string, bool) {
	if !strings.HasPrefix(data, handoffCallbackPrefix) {
		return "", "", false
	}
	parts := strings.Split(strings.TrimPrefix(data, handoffCallbackPrefix), ":")
	if len(parts) != 2 {
		return "", "", false
	}
	offerUUID := strings.TrimSpace(parts[0])
	if offerUUID == "" || len(offerUUID) > 100 || strings.Contains(offerUUID, "/") {
		return "", "", false
	}
	reason, ok := handoff.ParseReason(parts[1])
	if !ok {
		return "", "", false
	}
	return offerUUID, string(reason), true
}

// handoffOffer traspasa la oferta a Magda a través del edge. Confirmación y
// error se muestran en el mismo mensaje; un fallo de Magda no rompe el flujo.
func (runtime *telegramRuntime) handoffOffer(
	ctx context.Context,
	offerUUID, reason string,
) (string, notifier.InlineKeyboard) {
	if runtime == nil || runtime.edge == nil {
		return "❌ No se pudo pasar la oferta a Magda: edge no configurado.", nil
	}
	var envelope struct {
		Data struct {
			Status  string `json:"status"`
			Message string `json:"message"`
			Error   string `json:"error"`
			Coin    string `json:"coin"`
			Amount  string `json:"amount"`
		} `json:"data"`
	}
	if err := runtime.edge.do(ctx, http.MethodPost, "/api/handoffs", map[string]any{
		"offerUuid": offerUUID,
		"reason":    reason,
	}, &envelope); err != nil {
		return "❌ No se pudo pasar la oferta a Magda: " + err.Error(), nil
	}
	if strings.ToLower(strings.TrimSpace(envelope.Data.Status)) == "failed" {
		detail := strings.TrimSpace(envelope.Data.Error)
		if detail == "" {
			detail = strings.TrimSpace(envelope.Data.Message)
		}
		if detail == "" {
			detail = "Magda rechazó el traspaso."
		}
		return "⚠️ Magda no pudo aplicar la oferta: " + truncate(detail, 160) +
			". Puedes reconsiderarla en el panel.", nil
	}
	return "✅ Oferta pasada a Magda.", nil
}
