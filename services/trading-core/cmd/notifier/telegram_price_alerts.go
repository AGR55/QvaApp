package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/AGR55/QvaApp/services/trading-core/internal/notifier"
)

const (
	priceAlertSettingsKey = "notifier.price_alerts"

	defaultPriceAlertPercent  = 3.0
	defaultPriceAlertInterval = 3 * time.Minute
	defaultPriceAlertCooldown = 60 * time.Minute
	priceAlertSessionTTL      = 10 * time.Minute
)

// priceAlertSettings es la configuración efectiva de los avisos. Se persiste
// en shadow.runtime_settings para que un reinicio no pierda el umbral ni la
// hora del último aviso consolidado.
type priceAlertSettings struct {
	Enabled     bool
	Percent     float64
	Cooldown    time.Duration
	Interval    time.Duration
	LastAlertAt time.Time
	MutedUntil  time.Time
}

type priceAlertSettingsDTO struct {
	Enabled         *bool    `json:"enabled"`
	Percent         *float64 `json:"percent"`
	CooldownMinutes *float64 `json:"cooldownMinutes"`
	IntervalSeconds *float64 `json:"intervalSeconds"`
	LastAlertAt     *int64   `json:"lastAlertAt,omitempty"`
	MutedUntil      *int64   `json:"mutedUntil,omitempty"`
}

// priceAlertSession captura el siguiente mensaje de texto como la tasa o el
// umbral que el operador quiere aplicar.
type priceAlertSession struct {
	Kind      string
	OfferUUID string
	Coin      string
	MessageID int64
	At        time.Time
}

// priceAlertCandidate es un precio que se alejó de la mediana y merece aviso.
type priceAlertCandidate struct {
	Kind       string
	Coin       string
	Side       string
	OfferUUID  string
	Label      string
	Currency   string
	Current    float64
	Reference  float64
	CountLabel string
	Deviation  float64
	Amount     float64
	Available  float64
	OfferKind  string
	OrderMin   float64
	OrderMax   float64
}

func (runtime *telegramRuntime) configuredPriceAlertDefaults() priceAlertSettings {
	settings := runtime.alertDefaults
	if settings.Percent <= 0 || settings.Percent > 100 || math.IsNaN(settings.Percent) {
		settings.Percent = defaultPriceAlertPercent
	}
	if settings.Cooldown < time.Hour || settings.Cooldown > 7*24*time.Hour {
		settings.Cooldown = defaultPriceAlertCooldown
	}
	if settings.Interval < 30*time.Second || settings.Interval > time.Hour {
		settings.Interval = defaultPriceAlertInterval
	}
	return settings
}

func normalizePriceAlertSettings(settings *priceAlertSettings) {
	if settings == nil {
		return
	}
	if settings.Percent <= 0 || settings.Percent > 100 || math.IsNaN(settings.Percent) {
		settings.Percent = defaultPriceAlertPercent
	}
	if settings.Cooldown < time.Hour || settings.Cooldown > 7*24*time.Hour {
		settings.Cooldown = defaultPriceAlertCooldown
	}
	if settings.Interval < 30*time.Second || settings.Interval > time.Hour {
		settings.Interval = defaultPriceAlertInterval
	}
}

func (settings priceAlertSettings) dto() priceAlertSettingsDTO {
	dto := priceAlertSettingsDTO{
		Enabled:         boolPointer(settings.Enabled),
		Percent:         floatPointer(settings.Percent),
		CooldownMinutes: floatPointer(settings.Cooldown.Minutes()),
		IntervalSeconds: floatPointer(settings.Interval.Seconds()),
	}
	if !settings.LastAlertAt.IsZero() {
		dto.LastAlertAt = int64Pointer(settings.LastAlertAt.UnixMilli())
	}
	if !settings.MutedUntil.IsZero() {
		dto.MutedUntil = int64Pointer(settings.MutedUntil.UnixMilli())
	}
	return dto
}

func (runtime *telegramRuntime) applyPriceAlertDTO(
	settings priceAlertSettings,
	dto priceAlertSettingsDTO,
) priceAlertSettings {
	if dto.Enabled != nil {
		settings.Enabled = *dto.Enabled
	}
	if dto.Percent != nil {
		settings.Percent = *dto.Percent
	}
	if dto.CooldownMinutes != nil {
		settings.Cooldown = time.Duration(*dto.CooldownMinutes * float64(time.Minute))
	}
	if dto.IntervalSeconds != nil {
		settings.Interval = time.Duration(*dto.IntervalSeconds * float64(time.Second))
	}
	if dto.LastAlertAt != nil {
		settings.LastAlertAt = time.UnixMilli(*dto.LastAlertAt)
	}
	if dto.MutedUntil != nil {
		settings.MutedUntil = time.UnixMilli(*dto.MutedUntil)
	}
	normalizePriceAlertSettings(&settings)
	return settings
}

func boolPointer(value bool) *bool        { return &value }
func floatPointer(value float64) *float64 { return &value }
func int64Pointer(value int64) *int64     { return &value }

// loadPriceAlertSettings lee la configuración persistida. Si no existe usa los
// valores por defecto del proceso.
func (runtime *telegramRuntime) loadPriceAlertSettings(ctx context.Context) {
	settings := runtime.configuredPriceAlertDefaults()
	if runtime.inbox == nil || runtime.inbox.pool == nil {
		runtime.priceAlertMu.Lock()
		runtime.priceAlertConfig = settings
		runtime.priceAlertReady = true
		runtime.priceAlertMu.Unlock()
		return
	}
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var raw []byte
	err := runtime.inbox.pool.QueryRow(readCtx, `
		SELECT value FROM shadow.runtime_settings WHERE key = $1`,
		priceAlertSettingsKey,
	).Scan(&raw)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		runtime.logger.Warn("no se pudo leer la configuración de avisos de precio", "error", err)
	} else if err == nil {
		var dto priceAlertSettingsDTO
		if json.Unmarshal(raw, &dto) == nil {
			settings = runtime.applyPriceAlertDTO(settings, dto)
		} else {
			runtime.logger.Warn("configuración de avisos de precio inválida; se usan los valores por defecto")
		}
	}
	runtime.priceAlertMu.Lock()
	runtime.priceAlertConfig = settings
	runtime.priceAlertReady = true
	runtime.priceAlertMu.Unlock()
}

func (runtime *telegramRuntime) persistPriceAlertSettings(
	ctx context.Context,
	settings priceAlertSettings,
) error {
	if runtime.inbox == nil || runtime.inbox.pool == nil {
		return nil
	}
	payload, err := json.Marshal(settings.dto())
	if err != nil {
		return err
	}
	writeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err = runtime.inbox.pool.Exec(writeCtx, `
		INSERT INTO shadow.runtime_settings (key, value, updated_at)
		VALUES ($1, $2::jsonb, $3)
		ON CONFLICT (key) DO UPDATE
		SET value = EXCLUDED.value, updated_at = EXCLUDED.updated_at`,
		priceAlertSettingsKey, string(payload), time.Now().UnixMilli())
	return err
}

func (runtime *telegramRuntime) priceAlertSettingsSnapshot() priceAlertSettings {
	runtime.priceAlertMu.Lock()
	defer runtime.priceAlertMu.Unlock()
	if !runtime.priceAlertReady {
		runtime.priceAlertConfig = runtime.configuredPriceAlertDefaults()
		runtime.priceAlertReady = true
	}
	return runtime.priceAlertConfig
}

func (runtime *telegramRuntime) updatePriceAlertSettings(
	ctx context.Context,
	mutate func(*priceAlertSettings),
) (priceAlertSettings, error) {
	runtime.priceAlertMu.Lock()
	if !runtime.priceAlertReady {
		runtime.priceAlertConfig = runtime.configuredPriceAlertDefaults()
		runtime.priceAlertReady = true
	}
	settings := runtime.priceAlertConfig
	mutate(&settings)
	normalizePriceAlertSettings(&settings)
	runtime.priceAlertConfig = settings
	runtime.priceAlertMu.Unlock()
	if err := runtime.persistPriceAlertSettings(ctx, settings); err != nil {
		runtime.logger.Warn("no se pudo guardar la configuración de avisos de precio", "error", err)
		return settings, err
	}
	return settings, nil
}

// RunPriceAlerts revisa periódicamente los precios configurados y las ofertas
// propias. Corre en su propia goroutine para no añadir latencia al hunter ni
// al procesamiento de comandos.
func (runtime *telegramRuntime) RunPriceAlerts(ctx context.Context) {
	runtime.loadPriceAlertSettings(ctx)
	select {
	case <-ctx.Done():
		return
	case <-time.After(30 * time.Second):
	}
	runtime.checkPriceAlerts(ctx, false)
	for {
		interval := runtime.priceAlertSettingsSnapshot().Interval
		if interval < 30*time.Second {
			interval = 30 * time.Second
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		runtime.checkPriceAlerts(ctx, false)
	}
}

func (runtime *telegramRuntime) checkPriceAlerts(ctx context.Context, force bool) (int, int) {
	runtime.priceAlertRunMu.Lock()
	defer runtime.priceAlertRunMu.Unlock()
	runtime.priceAlertChecks.Add(1)

	settings := runtime.priceAlertSettingsSnapshot()
	if !settings.Enabled || runtime.client == nil || runtime.adminChatID == 0 {
		return 0, 0
	}
	config, err := runtime.edge.config(ctx)
	if err != nil {
		runtime.logger.Warn("aviso de precio: no se pudo leer la configuración", "error", err)
		return 0, 0
	}
	dashboard, err := runtime.edge.dashboard(ctx)
	if err != nil {
		runtime.logger.Warn("aviso de precio: no se pudo leer el panel", "error", err)
		return 0, 0
	}
	candidates := runtime.priceAlertCandidates(config, dashboard, settings.Percent)
	if len(candidates) == 0 {
		return 0, 0
	}
	now := time.Now()
	if !force && !consolidatedAlertDue(settings, now) {
		return 0, len(candidates)
	}
	text, keyboard := runtime.priceAlertMessage(candidates, settings)
	chat := strconv.FormatInt(runtime.adminChatID, 10)
	if err := runtime.client.SendMenu(ctx, chat, text, keyboard); err != nil {
		runtime.logger.Warn("no se pudo enviar el aviso consolidado de precio", "error", err)
		return 0, len(candidates)
	}
	_, _ = runtime.updatePriceAlertSettings(ctx, func(current *priceAlertSettings) {
		current.LastAlertAt = now
		current.MutedUntil = time.Time{}
	})
	runtime.priceAlertsSent.Add(1)
	runtime.priceAlertItems.Add(uint64(len(candidates)))
	runtime.logger.Info("aviso consolidado de precio enviado",
		"affected", len(candidates), "force", force)
	return 1, len(candidates)
}

// consolidatedAlertDue limita los avisos a uno por intervalo de espera. El
// chequeo sigue corriendo cada pocos minutos para detectar cambios, pero el
// mensaje al operador no se repite antes de tiempo.
func consolidatedAlertDue(settings priceAlertSettings, now time.Time) bool {
	if now.Before(settings.MutedUntil) {
		return false
	}
	if settings.LastAlertAt.IsZero() {
		return true
	}
	return now.Sub(settings.LastAlertAt) >= settings.Cooldown
}

func (runtime *telegramRuntime) priceAlertCandidates(
	config, dashboard map[string]any,
	threshold float64,
) []priceAlertCandidate {
	markets := asList(config["markets"])
	averages := asMap(dashboard["averages"])
	globalHunting := asMap(config["hunting"])
	candidates := make([]priceAlertCandidate, 0, len(markets)*2)

	for _, item := range markets {
		market := asMap(item)
		if !asBool(market["active"]) {
			continue
		}
		code := asString(market["code"])
		if code == "" {
			continue
		}
		label := asString(market["label"])
		if label == "" {
			label = code
		}
		currency := asString(market["currency"])
		buyCount, sellCount, liveBuy, liveSell := offerStats(dashboard, code)
		average := asMap(averages[code])
		for _, side := range []string{"buy", "sell"} {
			if !huntingSideEnabled(market, globalHunting, side) {
				continue
			}
			field := "buyMaxRate"
			if side == "sell" {
				field = "sellMinRate"
			}
			current := asFloat(market[field])
			reference, countLabel := marketReferenceMedian(
				average, side, buyCount, sellCount, liveBuy, liveSell)
			deviation, valid := priceDeviation(current, reference)
			if !valid || math.Abs(deviation) < threshold ||
				!priceDeviationAgainst(side, deviation) {
				continue
			}
			candidates = append(candidates, priceAlertCandidate{
				Kind: "hunt", Coin: code, Side: side,
				Label: label, Currency: currency,
				Current: current, Reference: reference, CountLabel: countLabel,
				Deviation: deviation,
			})
		}
	}

	for _, item := range asList(dashboard["ownOffers"]) {
		offer := asMap(item)
		uuid := asString(offer["uuid"])
		if uuid == "" {
			continue
		}
		status := asString(offer["status"])
		if status != "" && status != "open" {
			continue
		}
		offerType := asString(offer["type"])
		if offerType != "buy" && offerType != "sell" {
			continue
		}
		coin := asString(offer["coin"])
		market := findMarket(config, coin)
		if market == nil || !asBool(market["active"]) {
			continue
		}
		current := asFloat(offer["rate"])
		offerKind := asString(offer["offerKind"])
		if offerKind == "" {
			offerKind = "fixed"
		}
		available := asFloat(offer["availableAmount"])
		reserved := asFloat(offer["reservedAmount"])
		if offerKind == "flexible" {
			if available <= 0 {
				continue
			}
		} else if asFloat(offer["amount"]) <= 0 || reserved > 0 {
			// Editar una fija con una orden en curso podría alterar el saldo
			// comprometido; se espera a que quede libre.
			continue
		}
		buyCount, sellCount, liveBuy, liveSell := offerStats(dashboard, coin)
		average := asMap(averages[coin])
		reference, countLabel := marketReferenceMedian(
			average, offerType, buyCount, sellCount, liveBuy, liveSell)
		deviation, valid := priceDeviation(current, reference)
		if !valid || math.Abs(deviation) < threshold ||
			!priceDeviationAgainst(offerType, deviation) {
			continue
		}
		label := asString(market["label"])
		if label == "" {
			label = coin
		}
		candidates = append(candidates, priceAlertCandidate{
			Kind: "offer", Coin: coin, Side: offerType,
			OfferUUID: uuid, Label: label, Currency: asString(market["currency"]),
			Current: current, Reference: reference, CountLabel: countLabel,
			Deviation: deviation, Amount: asFloat(offer["amount"]),
			Available: available, OfferKind: offerKind,
			OrderMin: asFloat(offer["orderMin"]), OrderMax: asFloat(offer["orderMax"]),
		})
	}
	return candidates
}

func huntingSideEnabled(market, global map[string]any, side string) bool {
	key := "huntBuyEnabled"
	running := "buyRunning"
	if side == "sell" {
		key = "huntSellEnabled"
		running = "sellRunning"
	}
	if !asBool(market[key]) {
		return false
	}
	if value, ok := global[running]; ok {
		return asBool(value)
	}
	return true
}

func priceDeviation(current, reference float64) (float64, bool) {
	if current <= 0 || reference <= 0 {
		return 0, false
	}
	return (current - reference) / reference * 100, true
}

func percentText(deviation float64) string {
	return fmt.Sprintf("%+.1f%%", deviation)
}

// priceDeviationAgainst indica si el desvío juega en contra del operador:
// comprar por encima de la mediana de compra o vender por debajo de la mediana
// de venta. Solo esos casos generan aviso; el panel sigue mostrando también
// los verdes a favor.
func priceDeviationAgainst(side string, deviation float64) bool {
	if side == "sell" {
		return deviation < 0
	}
	return deviation > 0
}

// deviationIcon pinta en verde lo que va dentro del umbral o a favor, y en
// rojo lo que se alejó en contra del operador.
func deviationIcon(side string, deviation float64, valid bool, threshold float64) string {
	if !valid {
		return "⚪"
	}
	if threshold <= 0 {
		threshold = defaultPriceAlertPercent
	}
	favorable := (side == "buy" && deviation <= 0) || (side == "sell" && deviation >= 0)
	if favorable || math.Abs(deviation) < threshold {
		return "🟢"
	}
	return "🔴"
}

func (runtime *telegramRuntime) priceAlertMessage(
	candidates []priceAlertCandidate,
	settings priceAlertSettings,
) (string, notifier.InlineKeyboard) {
	var builder strings.Builder
	fmt.Fprintf(&builder, "⚠️ Desvíos de precio · %d en contra\n\n", len(candidates))

	hunting := make([]priceAlertCandidate, 0, len(candidates))
	offers := make([]priceAlertCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.Kind == "hunt" {
			hunting = append(hunting, candidate)
		} else {
			offers = append(offers, candidate)
		}
	}
	if len(hunting) > 0 {
		builder.WriteString("🎯 Cacerías\n")
		for _, candidate := range hunting {
			fmt.Fprintf(&builder, "• %s %s: %s vs %s (%s) · %s %s\n",
				candidate.Label, strings.ToLower(sideLabel(candidate.Side)),
				rateText(candidate.Current), rateText(candidate.Reference),
				candidate.CountLabel, percentText(candidate.Deviation),
				deviationIcon(candidate.Side, candidate.Deviation, true, settings.Percent))
		}
		builder.WriteString("\n")
	}
	if len(offers) > 0 {
		builder.WriteString("💼 Ofertas propias\n")
		for _, candidate := range offers {
			extra := " · " + shortRef(candidate.OfferUUID)
			if candidate.OfferKind == "flexible" {
				extra += " · disp. " + money(candidate.Available)
			}
			fmt.Fprintf(&builder, "• %s %s%s: %s vs %s (%s) · %s %s\n",
				candidate.Label, strings.ToLower(sideLabel(candidate.Side)), extra,
				rateText(candidate.Current), rateText(candidate.Reference),
				candidate.CountLabel, percentText(candidate.Deviation),
				deviationIcon(candidate.Side, candidate.Deviation, true, settings.Percent))
		}
		builder.WriteString("\n")
	}
	builder.WriteString("Toca solo los mercados afectados para corregirlos a su mediana, o silencia este aviso.")

	keyboard := notifier.InlineKeyboard{}
	marketOrder := make([]string, 0, len(hunting))
	marketSides := map[string]map[string]priceAlertCandidate{}
	for _, candidate := range hunting {
		if _, ok := marketSides[candidate.Coin]; !ok {
			marketSides[candidate.Coin] = map[string]priceAlertCandidate{}
			marketOrder = append(marketOrder, candidate.Coin)
		}
		marketSides[candidate.Coin][candidate.Side] = candidate
	}
	for _, coin := range marketOrder {
		for _, side := range []string{"buy", "sell"} {
			candidate, ok := marketSides[coin][side]
			if !ok {
				continue
			}
			label := candidate.Label + " " + strings.ToLower(sideLabel(side))
			keyboard = append(keyboard, []notifier.InlineButton{
				{Text: "🎯 " + label, CallbackData: "price:auto:hunt:" + candidate.Coin + ":" + side},
				{Text: "✏️ " + label, CallbackData: "price:ask:hunt:" + candidate.Coin + ":" + side},
			})
		}
	}
	for index, candidate := range offers {
		if index >= 4 {
			break
		}
		keyboard = append(keyboard, []notifier.InlineButton{{
			Text:         "🎯 " + candidate.Label + " " + strings.ToLower(sideLabel(candidate.Side)) + " · " + shortRef(candidate.OfferUUID),
			CallbackData: "price:auto:offer:" + candidate.OfferUUID,
		}})
	}
	if len(offers) > 0 {
		keyboard = append(keyboard, []notifier.InlineButton{
			{Text: "✏️ Tasa de ofertas", CallbackData: "nav:offers"},
		})
	}
	keyboard = append(keyboard, []notifier.InlineButton{
		{Text: "🔕 Silenciar " + durationMinutesText(settings.Cooldown), CallbackData: "price:mute:all"},
		{Text: "‹ Panel", CallbackData: "nav:main"},
	})
	return builder.String(), keyboard
}

func shortRef(uuid string) string {
	if index := strings.IndexByte(uuid, '-'); index > 0 {
		return uuid[:index]
	}
	if len(uuid) > 8 {
		return uuid[:8]
	}
	return uuid
}

func medianSideLabel(side string) string {
	if side == "sell" {
		return "venta"
	}
	return "compra"
}

func (runtime *telegramRuntime) handlePriceAlertCallback(
	ctx context.Context,
	chat, data string,
	messageID int64,
) (string, notifier.InlineKeyboard) {
	parts := strings.Split(data, ":")
	if len(parts) < 3 {
		return "❌ Acción de precio inválida.", mainMenu()
	}
	if parts[1] != "ask" {
		runtime.cancelPriceAlertSession(chat)
	}
	switch parts[1] {
	case "settings":
		return runtime.handlePriceAlertSettingsCallback(ctx, chat, parts, messageID)
	case "mute":
		return runtime.mutePriceAlerts(ctx)
	case "auto", "ask":
	default:
		return "❌ Acción de precio inválida.", mainMenu()
	}
	if len(parts) < 4 {
		return "❌ Acción de precio inválida.", mainMenu()
	}
	switch parts[2] {
	case "hunt":
		if len(parts) != 5 {
			return "❌ Acción de precio inválida.", mainMenu()
		}
		coin := strings.ToUpper(strings.TrimSpace(parts[3]))
		side := strings.ToLower(strings.TrimSpace(parts[4]))
		switch parts[1] {
		case "auto":
			return runtime.autoCorrectHunting(ctx, coin, side)
		case "ask":
			return runtime.beginRateEdit(ctx, chat, messageID, coin, side)
		}
	case "offer":
		if len(parts) != 4 {
			return "❌ Acción de precio inválida.", mainMenu()
		}
		uuid := strings.TrimSpace(parts[3])
		switch parts[1] {
		case "auto":
			return runtime.autoCorrectOwnOffer(ctx, uuid)
		case "ask":
			return runtime.beginOwnOfferRateEdit(ctx, chat, messageID, uuid)
		}
	}
	return "❌ Acción de precio inválida.", mainMenu()
}

func (runtime *telegramRuntime) autoCorrectHunting(
	ctx context.Context,
	coin, side string,
) (string, notifier.InlineKeyboard) {
	side, ok := normalizeSide(side)
	if !ok {
		return "❌ Lado inválido.", mainMenu()
	}
	config, err := runtime.edge.config(ctx)
	if err != nil {
		return "❌ " + err.Error(), mainMenu()
	}
	market := findMarket(config, coin)
	if market == nil {
		return "❌ Mercado no configurado: " + coin, mainMenu()
	}
	dashboard, err := runtime.edge.dashboard(ctx)
	if err != nil {
		return "❌ " + err.Error(), mainMenu()
	}
	average := asMap(asMap(dashboard["averages"])[coin])
	buyCount, sellCount, liveBuy, liveSell := offerStats(dashboard, coin)
	median, countLabel := marketReferenceMedian(
		average, side, buyCount, sellCount, liveBuy, liveSell)
	if median <= 0 {
		return fmt.Sprintf("❌ %s no tiene mediana de %s disponible.",
			asString(market["label"]), medianSideLabel(side)), mainMenu()
	}
	field := "buyMaxRate"
	if side == "sell" {
		field = "sellMinRate"
	}
	if err := runtime.edge.send(ctx, http.MethodPut, "/api/hunting", map[string]any{
		"market": map[string]any{"code": coin, field: median},
	}); err != nil {
		return "❌ " + err.Error(), mainMenu()
	}
	return runtime.marketPanelWith(ctx, coin, fmt.Sprintf(
		"✅ %s ajustado a la mediana %s %s (%s).",
		sideRateLabel(side), rateText(median), asString(market["currency"]), countLabel))
}

func (runtime *telegramRuntime) autoCorrectOwnOffer(
	ctx context.Context,
	uuid string,
) (string, notifier.InlineKeyboard) {
	offer, err := runtime.ownOffer(ctx, uuid)
	if err != nil {
		return "❌ " + err.Error(), offersShortcut()
	}
	config, err := runtime.edge.config(ctx)
	if err != nil {
		return "❌ " + err.Error(), offersShortcut()
	}
	market := findMarket(config, asString(offer["coin"]))
	side := asString(offer["type"])
	if market == nil || (side != "buy" && side != "sell") {
		return "❌ La oferta ya no está disponible.", offersShortcut()
	}
	dashboard, err := runtime.edge.dashboard(ctx)
	if err != nil {
		return "❌ " + err.Error(), offersShortcut()
	}
	average := asMap(asMap(dashboard["averages"])[asString(offer["coin"])])
	buyCount, sellCount, liveBuy, liveSell := offerStats(dashboard, asString(offer["coin"]))
	median, countLabel := marketReferenceMedian(
		average, side, buyCount, sellCount, liveBuy, liveSell)
	if median <= 0 {
		return "❌ Sin mediana de " + medianSideLabel(side) + " para esta oferta.", offersShortcut()
	}
	previous := asFloat(offer["rate"])
	effective, err := runtime.applyOwnOfferRate(ctx, offer, median)
	if err != nil {
		return "❌ No se pudo corregir: " + err.Error(), offersShortcut()
	}
	return fmt.Sprintf(
		"✅ Oferta %s corregida\n\nAntes: %s %s/QUSD\nAhora: %s %s/QUSD (efectiva %s)\nMediana de %s: %s (%s)",
		asString(market["label"]), rateText(previous), asString(market["currency"]),
		rateText(median), asString(market["currency"]), rateText(effective),
		medianSideLabel(side), rateText(median), countLabel,
	), offersShortcut()
}

func offersShortcut() notifier.InlineKeyboard {
	return notifier.InlineKeyboard{
		{{Text: "💼 Ver ofertas", CallbackData: "nav:offers"}},
		{{Text: "‹ Volver al panel", CallbackData: "nav:main"}},
	}
}

func (runtime *telegramRuntime) beginOwnOfferRateEdit(
	ctx context.Context,
	chat string,
	messageID int64,
	uuid string,
) (string, notifier.InlineKeyboard) {
	offer, err := runtime.ownOffer(ctx, uuid)
	if err != nil {
		return "❌ " + err.Error(), offersShortcut()
	}
	config, _ := runtime.edge.config(ctx)
	market := findMarket(config, asString(offer["coin"]))
	currency, label := "", asString(offer["coin"])
	if market != nil {
		currency, label = asString(market["currency"]), asString(market["label"])
	}
	runtime.priceAlertMu.Lock()
	if runtime.priceAlertSession == nil {
		runtime.priceAlertSession = map[string]priceAlertSession{}
	}
	runtime.priceAlertSession[chat] = priceAlertSession{
		Kind: "offer", OfferUUID: uuid, Coin: asString(offer["coin"]),
		MessageID: messageID, At: time.Now(),
	}
	runtime.priceAlertMu.Unlock()
	detail := "importe " + money(asFloat(offer["amount"])) + " QUSD"
	if asString(offer["offerKind"]) == "flexible" {
		detail = "disponible " + money(asFloat(offer["availableAmount"])) + " QUSD"
	}
	return fmt.Sprintf(
		"✏️ Oferta %s · %s\n\n%s · tasa actual %s %s/QUSD\n\nEscribe la nueva tasa exacta o usa /cancel.",
		label, sideLabel(asString(offer["type"])), detail,
		rateText(asFloat(offer["rate"])), currency), nil
}

func (runtime *telegramRuntime) mutePriceAlerts(
	ctx context.Context,
) (string, notifier.InlineKeyboard) {
	settings, _ := runtime.updatePriceAlertSettings(ctx, func(current *priceAlertSettings) {
		current.MutedUntil = time.Now().Add(current.Cooldown)
	})
	return fmt.Sprintf("🔕 Avisos de precio silenciados durante %s.", durationMinutesText(settings.Cooldown)),
		notifier.InlineKeyboard{
			{{Text: "‹ Volver al panel", CallbackData: "nav:main"}},
		}
}

func (runtime *telegramRuntime) handlePriceAlertText(
	ctx context.Context,
	chat, text string,
) (bool, string) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false, ""
	}
	runtime.priceAlertMu.Lock()
	session, ok := runtime.priceAlertSession[chat]
	runtime.priceAlertMu.Unlock()
	if !ok {
		return false, ""
	}
	if strings.HasPrefix(trimmed, "/") {
		runtime.cancelPriceAlertSession(chat)
		if !strings.EqualFold(trimmed, "/cancel") {
			return false, ""
		}
		reply, keyboard := runtime.priceAlertSessionCancel(ctx, session)
		_ = runtime.deliverMenu(ctx, chat, session.MessageID, reply, keyboard)
		return true, reply
	}
	if time.Since(session.At) > priceAlertSessionTTL {
		runtime.cancelPriceAlertSession(chat)
		reply := "⌛ La edición caducó. Vuelve a tocar la oferta o el aviso."
		_ = runtime.deliverMenu(ctx, chat, session.MessageID, reply, mainMenu())
		return true, reply
	}
	value, err := parseRateValue(trimmed)
	if err != nil {
		reply := "❌ " + err.Error() + "\n\nEscribe una tasa positiva o usa /cancel."
		_ = runtime.deliverMenu(ctx, chat, session.MessageID, reply, nil)
		return true, reply
	}
	if session.Kind == "settings" && (value <= 0 || value > 100) {
		reply := "❌ El umbral debe estar entre 0.1 y 100."
		_ = runtime.deliverMenu(ctx, chat, session.MessageID, reply, nil)
		return true, reply
	}
	runtime.cancelPriceAlertSession(chat)

	var (
		reply    string
		keyboard notifier.InlineKeyboard
	)
	switch session.Kind {
	case "settings":
		_, _ = runtime.updatePriceAlertSettings(ctx, func(settings *priceAlertSettings) {
			settings.Percent = value
		})
		reply, keyboard = runtime.alertsText(ctx, fmt.Sprintf("Umbral actualizado a %.1f%%.", value))
	case "offer":
		offer, err := runtime.ownOffer(ctx, session.OfferUUID)
		if err != nil {
			reply, keyboard = "❌ "+err.Error(), offersShortcut()
			break
		}
		effective, err := runtime.applyOwnOfferRate(ctx, offer, value)
		if err != nil {
			reply, keyboard = "❌ No se pudo corregir: "+err.Error(), offersShortcut()
			break
		}
		reply = fmt.Sprintf("✅ Oferta %s actualizada a tasa %s (efectiva %s).",
			asString(offer["coin"]), rateText(value), rateText(effective))
		keyboard = offersShortcut()
	default:
		reply, keyboard = "❌ Edición no reconocida.", mainMenu()
	}
	_ = runtime.deliverMenu(ctx, chat, session.MessageID, reply, keyboard)
	return true, reply
}

func (runtime *telegramRuntime) priceAlertSessionCancel(
	ctx context.Context,
	session priceAlertSession,
) (string, notifier.InlineKeyboard) {
	switch session.Kind {
	case "settings":
		return runtime.alertsText(ctx, "Edición cancelada.")
	case "offer":
		return runtime.offersTextWith(ctx, "Edición cancelada.")
	default:
		return "Edición cancelada.", mainMenu()
	}
}

func (runtime *telegramRuntime) cancelPriceAlertSession(chat string) {
	runtime.priceAlertMu.Lock()
	defer runtime.priceAlertMu.Unlock()
	if runtime.priceAlertSession != nil {
		delete(runtime.priceAlertSession, chat)
	}
}

func (runtime *telegramRuntime) ownOffer(ctx context.Context, uuid string) (map[string]any, error) {
	dashboard, err := runtime.edge.dashboard(ctx)
	if err != nil {
		return nil, err
	}
	for _, item := range asList(dashboard["ownOffers"]) {
		offer := asMap(item)
		if asString(offer["uuid"]) == uuid {
			return offer, nil
		}
	}
	return nil, fmt.Errorf("la oferta ya no está abierta")
}

// applyOwnOfferRate edita una oferta propia respetando las reglas de QvaPay:
// las fijas cambian importe total y las de rango solo lo que queda disponible.
func (runtime *telegramRuntime) applyOwnOfferRate(
	ctx context.Context,
	offer map[string]any,
	rate float64,
) (float64, error) {
	uuid := asString(offer["uuid"])
	if uuid == "" {
		return 0, fmt.Errorf("oferta sin uuid")
	}
	if !finitePositive(rate) {
		return 0, fmt.Errorf("tasa inválida")
	}
	kind := asString(offer["offerKind"])
	if kind == "" {
		kind = "fixed"
	}
	offerType := asString(offer["type"])
	if offerType != "buy" && offerType != "sell" {
		return 0, fmt.Errorf("tipo de oferta inválido")
	}
	currency := ""
	if config, err := runtime.edge.config(ctx); err == nil {
		if market := findMarket(config, asString(offer["coin"])); market != nil {
			currency = asString(market["currency"])
		}
	}

	payload := map[string]any{}
	var (
		amount float64
		total  float64
		err    error
	)
	if kind == "flexible" {
		amount = asFloat(offer["availableAmount"])
		if amount <= 0 {
			return 0, fmt.Errorf("la oferta no tiene disponible")
		}
		total, err = fiatTotalForRate(amount, rate, offerType, currency)
		if err != nil {
			return 0, err
		}
		payload["available_amount"] = amount
		payload["receive"] = total
	} else {
		amount = asFloat(offer["amount"])
		if amount <= 0 {
			return 0, fmt.Errorf("importe inválido")
		}
		if asFloat(offer["reservedAmount"]) > 0 {
			return 0, fmt.Errorf("la oferta tiene una orden en curso")
		}
		total, err = fiatTotalForRate(amount, rate, offerType, currency)
		if err != nil {
			return 0, err
		}
		payload["amount"] = amount
		payload["receive"] = total
	}
	if err := runtime.edge.send(ctx, http.MethodPut, "/api/offers/"+uuid, payload); err != nil {
		return 0, err
	}
	return total / amount, nil
}

// fiatTotalForRate reproduce el redondeo que usa el panel para CUP: el total
// fiat debe terminar en cero. En el resto de monedas se conserva la precisión
// de 8 decimales del resto del sistema.
func fiatTotalForRate(amount, rate float64, offerType, currency string) (float64, error) {
	if !finitePositive(amount) || !finitePositive(rate) {
		return 0, fmt.Errorf("importe o tasa inválidos")
	}
	total := amount * rate
	if !finitePositive(total) {
		return 0, fmt.Errorf("el total fiat calculado está fuera de rango")
	}
	if !strings.EqualFold(strings.TrimSpace(currency), "CUP") {
		return roundTo(total, 8), nil
	}
	scaled := total / 10
	nearest := math.Round(scaled)
	value := scaled
	if math.Abs(scaled-nearest) <= 1e-9 {
		value = nearest
	}
	units := math.Floor(value)
	if offerType == "sell" {
		units = math.Ceil(value)
	}
	total = units * 10
	if total < 0.1 || !finitePositive(total) {
		return 0, fmt.Errorf("la tasa no permite un total fiat válido terminado en cero")
	}
	return roundTo(total, 8), nil
}

func roundTo(value float64, places int) float64 {
	factor := math.Pow10(places)
	return math.Round(value*factor) / factor
}

func finitePositive(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value > 0 && value < 1e12
}

func parseRateValue(text string) (float64, error) {
	value, err := strconv.ParseFloat(strings.ReplaceAll(strings.TrimSpace(text), ",", "."), 64)
	if err != nil || !finitePositive(value) {
		return 0, fmt.Errorf("Tasa inválida.")
	}
	return value, nil
}

func durationMinutesText(duration time.Duration) string {
	minutes := duration.Minutes()
	if math.Abs(minutes-math.Round(minutes)) < 1e-9 {
		return fmt.Sprintf("%.0f min", minutes)
	}
	return fmt.Sprintf("%.1f min", minutes)
}

func durationSecondsText(duration time.Duration) string {
	seconds := duration.Seconds()
	if math.Abs(seconds-math.Round(seconds)) < 1e-9 {
		return fmt.Sprintf("%.0f s", seconds)
	}
	return fmt.Sprintf("%.1f s", seconds)
}

func clockText(value time.Time) string {
	if value.IsZero() {
		return "—"
	}
	return value.UTC().Format("15:04")
}

func (runtime *telegramRuntime) alertsCommand(
	ctx context.Context,
	args []string,
) (string, notifier.InlineKeyboard) {
	runtime.ensurePriceAlertSettingsLoaded(ctx)
	if len(args) == 0 {
		return runtime.alertsText(ctx, "")
	}
	name := strings.ToLower(strings.TrimSpace(args[0]))
	switch name {
	case "on", "off":
		enabled, ok := parseOnOff(name)
		if !ok {
			return "Uso: /alerts on|off", mainMenu()
		}
		_, _ = runtime.updatePriceAlertSettings(ctx, func(settings *priceAlertSettings) {
			settings.Enabled = enabled
			if enabled {
				settings.MutedUntil = time.Time{}
			}
		})
		return runtime.alertsText(ctx, "Avisos "+statusWord(enabled)+".")
	case "cooldown":
		if len(args) != 2 {
			return "Uso: /alerts cooldown MINUTOS", mainMenu()
		}
		minutes, err := strconv.ParseFloat(strings.ReplaceAll(args[1], ",", "."), 64)
		if err != nil || minutes < 60 || minutes > 7*24*60 {
			return "❌ La espera debe estar entre 60 y 10080 minutos.", mainMenu()
		}
		_, _ = runtime.updatePriceAlertSettings(ctx, func(settings *priceAlertSettings) {
			settings.Cooldown = time.Duration(minutes * float64(time.Minute))
		})
		return runtime.alertsText(ctx, fmt.Sprintf("Espera entre avisos actualizada a %s.", durationMinutesText(time.Duration(minutes*float64(time.Minute)))))
	case "interval":
		if len(args) != 2 {
			return "Uso: /alerts interval SEGUNDOS", mainMenu()
		}
		seconds, err := strconv.ParseFloat(strings.ReplaceAll(args[1], ",", "."), 64)
		if err != nil || seconds < 30 || seconds > 3600 {
			return "❌ El intervalo debe estar entre 30 y 3600 segundos.", mainMenu()
		}
		_, _ = runtime.updatePriceAlertSettings(ctx, func(settings *priceAlertSettings) {
			settings.Interval = time.Duration(seconds * float64(time.Second))
		})
		return runtime.alertsText(ctx, fmt.Sprintf("Intervalo actualizado a %s.", durationSecondsText(time.Duration(seconds*float64(time.Second)))))
	case "reset":
		_, _ = runtime.updatePriceAlertSettings(ctx, func(settings *priceAlertSettings) {
			lastAlertAt := settings.LastAlertAt
			*settings = runtime.configuredPriceAlertDefaults()
			settings.LastAlertAt = lastAlertAt
		})
		return runtime.alertsText(ctx, "Configuración de avisos restablecida.")
	default:
		percent, err := strconv.ParseFloat(strings.ReplaceAll(args[0], ",", "."), 64)
		if err != nil || percent <= 0 || percent > 100 {
			return "Uso: /alerts [on|off | PORCENTAJE | cooldown MINUTOS | interval SEGUNDOS | reset]", mainMenu()
		}
		_, _ = runtime.updatePriceAlertSettings(ctx, func(settings *priceAlertSettings) {
			settings.Percent = percent
		})
		return runtime.alertsText(ctx, fmt.Sprintf("Umbral actualizado a %.1f%%.", percent))
	}
}

func (runtime *telegramRuntime) ensurePriceAlertSettingsLoaded(ctx context.Context) {
	runtime.priceAlertMu.Lock()
	ready := runtime.priceAlertReady
	runtime.priceAlertMu.Unlock()
	if ready {
		return
	}
	runtime.loadPriceAlertSettings(ctx)
}

func (runtime *telegramRuntime) alertsText(
	ctx context.Context,
	notice string,
) (string, notifier.InlineKeyboard) {
	runtime.ensurePriceAlertSettingsLoaded(ctx)
	settings := runtime.priceAlertSettingsSnapshot()
	state := "activos"
	toggle := "⏸ Pausar avisos"
	if !settings.Enabled {
		state = "pausados"
		toggle = "▶️ Activar avisos"
	}
	var builder strings.Builder
	builder.WriteString("🔔 Avisos de precio\n\n")
	fmt.Fprintf(&builder, "Estado: %s\n", state)
	fmt.Fprintf(&builder, "Umbral: %.1f %%\n", settings.Percent)
	fmt.Fprintf(&builder, "Revisión: cada %s\n", durationSecondsText(settings.Interval))
	fmt.Fprintf(&builder, "Aviso consolidado: máximo 1 cada %s\n", durationMinutesText(settings.Cooldown))
	if !settings.LastAlertAt.IsZero() {
		fmt.Fprintf(&builder, "Último aviso: %s\n", clockText(settings.LastAlertAt))
	}
	if time.Now().Before(settings.MutedUntil) {
		fmt.Fprintf(&builder, "Silenciado hasta: %s\n", clockText(settings.MutedUntil))
	}
	builder.WriteString("\nSe envía un solo mensaje con los mercados y ofertas que se alejaron de su propia mediana. Los botones incluyen solo los afectados.")
	if notice != "" {
		builder.WriteString("\n\n")
		builder.WriteString(notice)
	}
	keyboard := notifier.InlineKeyboard{
		{{Text: toggle, CallbackData: "price:settings:toggle"}},
		{
			{Text: "✏️ Umbral", CallbackData: "price:settings:ask"},
			{Text: "🔍 Revisar ahora", CallbackData: "price:settings:check"},
		},
		{{Text: "‹ Volver al panel", CallbackData: "nav:main"}},
	}
	return builder.String(), keyboard
}

func (runtime *telegramRuntime) handlePriceAlertSettingsCallback(
	ctx context.Context,
	chat string,
	parts []string,
	messageID int64,
) (string, notifier.InlineKeyboard) {
	if len(parts) != 3 {
		return "❌ Acción de avisos inválida.", mainMenu()
	}
	switch parts[2] {
	case "toggle":
		settings := runtime.priceAlertSettingsSnapshot()
		enabled := !settings.Enabled
		_, _ = runtime.updatePriceAlertSettings(ctx, func(settings *priceAlertSettings) {
			settings.Enabled = enabled
		})
		return runtime.alertsText(ctx, "Avisos "+statusWord(enabled)+".")
	case "ask":
		runtime.priceAlertMu.Lock()
		if runtime.priceAlertSession == nil {
			runtime.priceAlertSession = map[string]priceAlertSession{}
		}
		runtime.priceAlertSession[chat] = priceAlertSession{
			Kind: "settings", MessageID: messageID, At: time.Now(),
		}
		runtime.priceAlertMu.Unlock()
		return "✏️ Umbral de aviso\n\nEscribe el porcentaje de desvío (0.1–100). Ejemplo: 3", nil
	case "check":
		sent, affected := runtime.checkPriceAlerts(ctx, true)
		notice := "Revisión completada: sin desvíos."
		switch {
		case sent > 0:
			notice = fmt.Sprintf("Revisión completada: %d desvío(s), aviso consolidado enviado.", affected)
		case affected > 0:
			notice = fmt.Sprintf("Revisión completada: %d desvío(s); no se pudo enviar el aviso.", affected)
		}
		return runtime.alertsText(ctx, notice)
	default:
		return "❌ Acción de avisos inválida.", mainMenu()
	}
}
