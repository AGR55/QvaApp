// Servicio trading-core en modo shadow para F3.
//
// Expone únicamente superficies de operación (salud, readiness y métricas).
// No incluye endpoints de negocio ni mutaciones.
package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AGR55/QvaApp/services/trading-core/internal/handoff"
	"github.com/AGR55/QvaApp/services/trading-core/internal/magda"
	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/postgres"
	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/shadow"
)

const (
	defaultPort        = "8090"
	defaultServiceName = "trading-core"
	shutdownTimeout    = 10 * time.Second
	readinessTimeout   = 3 * time.Second
)

type config struct {
	Port        string
	DatabaseURL string
	ShadowMode  bool
	ServiceName string
	// IngestToken autoriza el camino directo hunter → core. Vacío lo desactiva.
	IngestToken   string
	IngestEnabled bool
	// InternalToken autoriza llamadas internas edge → core (traspasos).
	InternalToken string
}

// loadConfig lee la configuración exclusivamente del entorno.
func loadConfig() (config, error) {
	cfg := config{
		Port:        envOrDefault("PORT", defaultPort),
		DatabaseURL: strings.TrimSpace(os.Getenv("DATABASE_URL")),
		ShadowMode:  true,
		ServiceName: envOrDefault("SERVICE_NAME", defaultServiceName),
	}

	port, err := strconv.Atoi(cfg.Port)
	if err != nil || port < 1 || port > 65535 {
		return config{}, fmt.Errorf("PORT inválido: %q", cfg.Port)
	}

	if raw := strings.TrimSpace(os.Getenv("SHADOW_MODE")); raw != "" {
		shadow, err := strconv.ParseBool(raw)
		if err != nil {
			return config{}, fmt.Errorf("SHADOW_MODE inválido: %q", raw)
		}
		cfg.ShadowMode = shadow
	}
	cfg.IngestToken = strings.TrimSpace(os.Getenv("HUNTER_FEED_TOKEN"))
	cfg.IngestEnabled = cfg.IngestToken != ""
	cfg.InternalToken = strings.TrimSpace(os.Getenv("NOTIFIER_INTERNAL_TOKEN"))
	if raw := strings.TrimSpace(os.Getenv("CORE_INGEST_ENABLED")); raw != "" {
		enabled, err := strconv.ParseBool(raw)
		if err != nil {
			return config{}, fmt.Errorf("CORE_INGEST_ENABLED inválido: %q", raw)
		}
		cfg.IngestEnabled = enabled && cfg.IngestToken != ""
	}

	return cfg, nil
}

func envOrDefault(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck())
	}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(logger); err != nil {
		logger.Error("trading-core terminó con error", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var readyCheck func(context.Context) error
	var shadowStats shadowStatsFunc
	var consumer *hunterConsumer
	if cfg.DatabaseURL != "" {
		pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
		if err != nil {
			// No se registra la URL para no filtrar credenciales.
			logger.Error("no se pudo crear el pool de Postgres", "error", err)
			readyCheck = func(context.Context) error {
				return errors.New("pool de Postgres no disponible")
			}
		} else {
			defer pool.Close()
			readyCheck = pool.Ping
			shadowStats = postgres.NewShadowRepository(pool).Stats
			if envOrDefault("HUNTER_EVENTS_CONSUMER", "true") != "false" {
				consumer = newHunterConsumer(pool, logger)
				bridgeConfig, bridgeErr := magda.ConfigFromEnv(os.Getenv)
				switch {
				case bridgeErr != nil:
					logger.Warn("puente fiat Magda deshabilitado por configuración inválida", "error", bridgeErr)
				case !bridgeConfig.Enabled():
					logger.Warn("puente fiat Magda deshabilitado: falta MAGDA_BRIDGE_TOKEN")
				default:
					bridge := magda.NewBridge(bridgeConfig, logger)
					consumer.SetMagdaBridge(bridge)
					logger.Info("puente fiat Magda habilitado",
						"socket", bridgeConfig.Socket,
						"poll_ms", bridgeConfig.PollInterval.Milliseconds(),
						"stale_ms", bridgeConfig.StaleAfter.Milliseconds())
				}
				go consumer.run(ctx)
				logger.Info("consumidor hunter_events iniciado", "worker", consumer.worker)
			}
			// El antiguo worker shadow confirmaba operaciones con un remoto
			// no-op y competía con la aplicación real, impidiendo que el
			// autotrade llegara a QvaPay. La única vía de aplicación es el
			// consumidor anterior.
		}
	}

	server := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           newHandler(cfg, readyCheck, shadowStats, consumer),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.ListenAndServe()
	}()

	logger.Info("trading-core iniciado",
		"service", cfg.ServiceName,
		"port", cfg.Port,
		"shadow_mode", cfg.ShadowMode,
		"database_configured", cfg.DatabaseURL != "",
	)

	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("servidor HTTP: %w", err)
	case <-ctx.Done():
		logger.Info("señal de apagado recibida", "service", cfg.ServiceName)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	if err := server.Shutdown(shutdownCtx); err != nil {
		_ = server.Close()
		return fmt.Errorf("apagado ordenado: %w", err)
	}

	logger.Info("trading-core detenido", "service", cfg.ServiceName)
	return nil
}

type shadowStatsFunc func(context.Context) (shadow.Stats, error)

type app struct {
	cfg           config
	readyCheck    func(context.Context) error
	shadowStats   shadowStatsFunc
	consumer      *hunterConsumer
	requests      atomic.Uint64
	ingestToken   string
	ingestEnabled bool
}

// newHandler construye el router HTTP. readyCheck nil significa que no hay
// base de datos configurada y /readyz responde listo.
func newHandler(
	cfg config,
	readyCheck func(context.Context) error,
	shadowStats shadowStatsFunc,
	consumers ...*hunterConsumer,
) http.Handler {
	var consumer *hunterConsumer
	if len(consumers) > 0 {
		consumer = consumers[0]
	}
	a := &app{
		cfg: cfg, readyCheck: readyCheck, shadowStats: shadowStats, consumer: consumer,
		ingestToken: cfg.IngestToken, ingestEnabled: cfg.IngestEnabled,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", a.handleHealthz)
	mux.HandleFunc("GET /readyz", a.handleReadyz)
	mux.HandleFunc("GET /metrics", a.handleMetrics)
	mux.HandleFunc("POST /internal/candidates", a.handleCandidate)
	mux.HandleFunc("POST /internal/handoffs", a.handleHandoff)
	mux.HandleFunc("/", a.handleNotFound)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.requests.Add(1)
		mux.ServeHTTP(w, r)
	})
}

func (a *app) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *app) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if a.readyCheck != nil {
		ctx, cancel := context.WithTimeout(r.Context(), readinessTimeout)
		defer cancel()

		if err := a.readyCheck(ctx); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"status": "not_ready",
				"error":  err.Error(),
			})
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *app) handleMetrics(w http.ResponseWriter, r *http.Request) {
	shadowMode := 0
	if a.cfg.ShadowMode {
		shadowMode = 1
	}

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, "# HELP trading_core_up Proceso trading-core en ejecución.\n")
	fmt.Fprintf(w, "# TYPE trading_core_up gauge\n")
	fmt.Fprintf(w, "trading_core_up 1\n")
	fmt.Fprintf(w, "# HELP trading_core_shadow_mode Modo shadow activo (1) o desactivado (0).\n")
	fmt.Fprintf(w, "# TYPE trading_core_shadow_mode gauge\n")
	fmt.Fprintf(w, "trading_core_shadow_mode %d\n", shadowMode)
	fmt.Fprintf(w, "# HELP trading_core_http_requests_total Total de peticiones HTTP recibidas.\n")
	fmt.Fprintf(w, "# TYPE trading_core_http_requests_total counter\n")
	fmt.Fprintf(w, "trading_core_http_requests_total %d\n", a.requests.Load())

	stats := shadow.Stats{}
	statsErr := 0
	if a.shadowStats != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		value, err := a.shadowStats(ctx)
		cancel()
		if err != nil {
			statsErr = 1
		} else {
			stats = value
		}
	}
	fmt.Fprintf(w, "# HELP trading_core_shadow_runs_total Runs shadow persistidos.\n")
	fmt.Fprintf(w, "# TYPE trading_core_shadow_runs_total gauge\n")
	fmt.Fprintf(w, "trading_core_shadow_runs_total %d\n", stats.Runs)
	fmt.Fprintf(w, "# HELP trading_core_shadow_decisions_total Decisiones shadow evaluadas.\n")
	fmt.Fprintf(w, "# TYPE trading_core_shadow_decisions_total gauge\n")
	fmt.Fprintf(w, "trading_core_shadow_decisions_total %d\n", stats.Decisions)
	fmt.Fprintf(w, "# HELP trading_core_shadow_mismatches_total Divergencias shadow detectadas.\n")
	fmt.Fprintf(w, "# TYPE trading_core_shadow_mismatches_total gauge\n")
	fmt.Fprintf(w, "trading_core_shadow_mismatches_total %d\n", stats.Mismatches)
	fmt.Fprintf(w, "# HELP trading_core_shadow_last_run_timestamp_seconds Último run shadow (Unix).\n")
	fmt.Fprintf(w, "# TYPE trading_core_shadow_last_run_timestamp_seconds gauge\n")
	fmt.Fprintf(w, "trading_core_shadow_last_run_timestamp_seconds %d\n", stats.LastRunAt)
	fmt.Fprintf(w, "# HELP trading_core_shadow_invariant_violations_total Violaciones de invariantes acumuladas.\n")
	fmt.Fprintf(w, "# TYPE trading_core_shadow_invariant_violations_total gauge\n")
	fmt.Fprintf(w, "trading_core_shadow_invariant_violations_total %d\n", stats.InvariantViolations)
	fmt.Fprintf(w, "# HELP trading_core_shadow_last_invariant_timestamp_seconds Último auditor de invariantes (Unix).\n")
	fmt.Fprintf(w, "# TYPE trading_core_shadow_last_invariant_timestamp_seconds gauge\n")
	fmt.Fprintf(w, "trading_core_shadow_last_invariant_timestamp_seconds %d\n", stats.LastInvariantAt)
	fmt.Fprintf(w, "# HELP trading_core_shadow_last_qvapay_timestamp_seconds Último snapshot QvaPay read-only (Unix).\n")
	fmt.Fprintf(w, "# TYPE trading_core_shadow_last_qvapay_timestamp_seconds gauge\n")
	fmt.Fprintf(w, "trading_core_shadow_last_qvapay_timestamp_seconds %d\n", stats.LastQvaPayAt)
	if a.consumer != nil {
		fmt.Fprintf(w, "# HELP trading_core_hunter_events_processed_total Eventos hunter consumidos.\n")
		fmt.Fprintf(w, "# TYPE trading_core_hunter_events_processed_total counter\n")
		fmt.Fprintf(w, "trading_core_hunter_events_processed_total %d\n", a.consumer.processed.Load())
		fmt.Fprintf(w, "# HELP trading_core_hunter_events_failed_total Eventos hunter fallidos.\n")
		fmt.Fprintf(w, "# TYPE trading_core_hunter_events_failed_total counter\n")
		fmt.Fprintf(w, "trading_core_hunter_events_failed_total %d\n", a.consumer.failed.Load())
		fmt.Fprintf(w, "# HELP trading_core_hunter_events_pending Eventos hunter pendientes.\n")
		fmt.Fprintf(w, "# TYPE trading_core_hunter_events_pending gauge\n")
		fmt.Fprintf(w, "trading_core_hunter_events_pending %d\n", a.consumer.pending.Load())
		fmt.Fprintf(w, "# HELP trading_core_core_decisions_allowed_total Decisiones core allowed.\n")
		fmt.Fprintf(w, "# TYPE trading_core_core_decisions_allowed_total counter\n")
		fmt.Fprintf(w, "trading_core_core_decisions_allowed_total %d\n", a.consumer.allowed.Load())
		fmt.Fprintf(w, "# HELP trading_core_core_decisions_blocked_total Decisiones core bloqueadas.\n")
		fmt.Fprintf(w, "# TYPE trading_core_core_decisions_blocked_total counter\n")
		fmt.Fprintf(w, "trading_core_core_decisions_blocked_total %d\n", a.consumer.blocked.Load())
		fmt.Fprintf(w, "# HELP trading_core_core_executions_total Ejecuciones ledger simuladas.\n")
		fmt.Fprintf(w, "# TYPE trading_core_core_executions_total counter\n")
		fmt.Fprintf(w, "trading_core_core_executions_total %d\n", a.consumer.executions.Load())
		fmt.Fprintf(w, "# HELP trading_core_core_operations_reserved_total Operaciones shadow reservadas.\n")
		fmt.Fprintf(w, "# TYPE trading_core_core_operations_reserved_total counter\n")
		fmt.Fprintf(w, "trading_core_core_operations_reserved_total %d\n", a.consumer.operations.Load())
		fmt.Fprintf(w, "# HELP trading_core_runtime_config_version Versión de configuración aplicada.\n")
		fmt.Fprintf(w, "# TYPE trading_core_runtime_config_version gauge\n")
		fmt.Fprintf(w, "trading_core_runtime_config_version %d\n", a.consumer.runtimeVersion.Load())
		fmt.Fprintf(w, "# HELP trading_core_autotrade_applied_total Aplicaciones confirmadas por el motor Go.\n")
		fmt.Fprintf(w, "# TYPE trading_core_autotrade_applied_total counter\n")
		fmt.Fprintf(w, "trading_core_autotrade_applied_total %d\n", a.consumer.applied.Load())
		fmt.Fprintf(w, "# HELP trading_core_apply_cooldown_active Cortafuegos temporal de aplicaciones QvaPay activo.\n")
		fmt.Fprintf(w, "# TYPE trading_core_apply_cooldown_active gauge\n")
		cooldownActive := 0
		if a.consumer.applyCooldownActive(time.Now()) {
			cooldownActive = 1
		}
		fmt.Fprintf(w, "trading_core_apply_cooldown_active %d\n", cooldownActive)
		fmt.Fprintf(w, "# HELP trading_core_apply_cooldown_total Cortafuegos temporales activados por límite de QvaPay.\n")
		fmt.Fprintf(w, "# TYPE trading_core_apply_cooldown_total counter\n")
		fmt.Fprintf(w, "trading_core_apply_cooldown_total %d\n", a.consumer.applyCooldownCount.Load())
		if handoffs := a.consumer.handoff; handoffs != nil {
			stats := handoffs.Stats()
			fmt.Fprintf(w, "# HELP trading_core_handoffs_created_total Traspasos creados hacia Magda.\n")
			fmt.Fprintf(w, "# TYPE trading_core_handoffs_created_total counter\n")
			fmt.Fprintf(w, "trading_core_handoffs_created_total %d\n", stats.Created)
			fmt.Fprintf(w, "# HELP trading_core_handoffs_applied_total Traspasos aplicados por Magda.\n")
			fmt.Fprintf(w, "# TYPE trading_core_handoffs_applied_total counter\n")
			fmt.Fprintf(w, "trading_core_handoffs_applied_total %d\n", stats.Applied)
			fmt.Fprintf(w, "# HELP trading_core_handoffs_failed_total Traspasos rechazados o fallidos en Magda.\n")
			fmt.Fprintf(w, "# TYPE trading_core_handoffs_failed_total counter\n")
			fmt.Fprintf(w, "trading_core_handoffs_failed_total %d\n", stats.Failed)
			fmt.Fprintf(w, "# HELP trading_core_handoff_poll_errors_total Errores consultando estado de traspasos.\n")
			fmt.Fprintf(w, "# TYPE trading_core_handoff_poll_errors_total counter\n")
			fmt.Fprintf(w, "trading_core_handoff_poll_errors_total %d\n", stats.PollErrors)
		}
		if notifications := a.consumer.notifications; notifications != nil {
			fmt.Fprintf(w, "# HELP trading_core_notifications_enqueued_total Avisos encolados para Telegram.\n")
			fmt.Fprintf(w, "# TYPE trading_core_notifications_enqueued_total counter\n")
			fmt.Fprintf(w, "trading_core_notifications_enqueued_total %d\n", notifications.enqueued.Load())
			fmt.Fprintf(w, "# HELP trading_core_notifications_sent_total Avisos entregados al notifier.\n")
			fmt.Fprintf(w, "# TYPE trading_core_notifications_sent_total counter\n")
			fmt.Fprintf(w, "trading_core_notifications_sent_total %d\n", notifications.sent.Load())
			fmt.Fprintf(w, "# HELP trading_core_notifications_failed_total Avisos que agotaron los reintentos.\n")
			fmt.Fprintf(w, "# TYPE trading_core_notifications_failed_total counter\n")
			fmt.Fprintf(w, "trading_core_notifications_failed_total %d\n", notifications.failed.Load())
			fmt.Fprintf(w, "# HELP trading_core_notifications_queue_depth Avisos pendientes en la cola local.\n")
			fmt.Fprintf(w, "# TYPE trading_core_notifications_queue_depth gauge\n")
			fmt.Fprintf(w, "trading_core_notifications_queue_depth %d\n", notifications.queueDepth())
			fmt.Fprintf(w, "# HELP trading_core_notification_queue_wait_ms_total Espera acumulada en cola (ms).\n")
			fmt.Fprintf(w, "# TYPE trading_core_notification_queue_wait_ms_total counter\n")
			fmt.Fprintf(w, "trading_core_notification_queue_wait_ms_total %d\n", notifications.queueWaitMS.Load())
			fmt.Fprintf(w, "# HELP trading_core_notification_send_ms_total Tiempo acumulado de envío (ms).\n")
			fmt.Fprintf(w, "# TYPE trading_core_notification_send_ms_total counter\n")
			fmt.Fprintf(w, "trading_core_notification_send_ms_total %d\n", notifications.sendMS.Load())
		}
		if bridge := a.consumer.magda; bridge != nil {
			stats := bridge.Stats(time.Now())
			fmt.Fprintf(w, "# HELP trading_core_magda_bridge_up Puente fiat Magda con caché fresca.\n")
			fmt.Fprintf(w, "# TYPE trading_core_magda_bridge_up gauge\n")
			up := 0
			if stats.Up {
				up = 1
			}
			fmt.Fprintf(w, "trading_core_magda_bridge_up %d\n", up)
			fmt.Fprintf(w, "# HELP trading_core_magda_last_success_timestamp_seconds Última lectura correcta del puente (Unix).\n")
			fmt.Fprintf(w, "# TYPE trading_core_magda_last_success_timestamp_seconds gauge\n")
			lastSuccess := int64(0)
			if !stats.LastSuccess.IsZero() {
				lastSuccess = stats.LastSuccess.Unix()
			}
			fmt.Fprintf(w, "trading_core_magda_last_success_timestamp_seconds %d\n", lastSuccess)
			fmt.Fprintf(w, "# HELP trading_core_magda_cache_age_seconds Antigüedad de la última lectura correcta.\n")
			fmt.Fprintf(w, "# TYPE trading_core_magda_cache_age_seconds gauge\n")
			fmt.Fprintf(w, "trading_core_magda_cache_age_seconds %.3f\n", stats.CacheAge.Seconds())
			fmt.Fprintf(w, "# HELP trading_core_magda_poll_failures_total Fallos leyendo el puente fiat.\n")
			fmt.Fprintf(w, "# TYPE trading_core_magda_poll_failures_total counter\n")
			fmt.Fprintf(w, "trading_core_magda_poll_failures_total %d\n", stats.PollFailures)
			fmt.Fprintf(w, "# HELP trading_core_magda_publish_failures_total Fallos publicando el fiat propio.\n")
			fmt.Fprintf(w, "# TYPE trading_core_magda_publish_failures_total counter\n")
			fmt.Fprintf(w, "trading_core_magda_publish_failures_total %d\n", stats.PublishFailures)
			fmt.Fprintf(w, "# HELP trading_core_magda_poll_error Última lectura del puente falló.\n")
			fmt.Fprintf(w, "# TYPE trading_core_magda_poll_error gauge\n")
			errValue := 0
			if stats.LastError != "" {
				errValue = 1
			}
			fmt.Fprintf(w, "trading_core_magda_poll_error %d\n", errValue)
			coins := make([]string, 0, len(stats.Balances))
			for coin := range stats.Balances {
				coins = append(coins, coin)
			}
			sort.Strings(coins)
			fmt.Fprintf(w, "# HELP trading_core_magda_partner_fiat Fiat de la pareja usado en la decisión.\n")
			fmt.Fprintf(w, "# TYPE trading_core_magda_partner_fiat gauge\n")
			for _, coin := range coins {
				fmt.Fprintf(w, "trading_core_magda_partner_fiat{coin=%q} %s\n", coin,
					stats.Balances[coin].Value.Format(8))
			}
			fmt.Fprintf(w, "# HELP trading_core_magda_partner_updated_timestamp_seconds Fecha del partner en Magda (Unix).\n")
			fmt.Fprintf(w, "# TYPE trading_core_magda_partner_updated_timestamp_seconds gauge\n")
			for _, coin := range coins {
				updated := int64(0)
				if !stats.Balances[coin].UpdatedAt.IsZero() {
					updated = stats.Balances[coin].UpdatedAt.Unix()
				}
				fmt.Fprintf(w, "trading_core_magda_partner_updated_timestamp_seconds{coin=%q} %d\n", coin, updated)
			}
		}
		if coverer := a.consumer.coverer; coverer != nil {
			stats := coverer.Stats()
			fmt.Fprintf(w, "# HELP trading_core_magda_cover_applied_total Coberturas fiat de Magda completadas.\n")
			fmt.Fprintf(w, "# TYPE trading_core_magda_cover_applied_total counter\n")
			fmt.Fprintf(w, "trading_core_magda_cover_applied_total %d\n", stats.Applied)
			fmt.Fprintf(w, "# HELP trading_core_magda_cover_rejected_total Intentos de cobertura rechazados por Magda.\n")
			fmt.Fprintf(w, "# TYPE trading_core_magda_cover_rejected_total counter\n")
			fmt.Fprintf(w, "trading_core_magda_cover_rejected_total %d\n", stats.Rejected)
			fmt.Fprintf(w, "# HELP trading_core_magda_cover_pending Coberturas fiat pendientes de reintento.\n")
			fmt.Fprintf(w, "# TYPE trading_core_magda_cover_pending gauge\n")
			fmt.Fprintf(w, "trading_core_magda_cover_pending %d\n", stats.Pending)
		}
	}
	fmt.Fprintf(w, "# HELP trading_core_shadow_stats_error Error consultando estadísticas shadow.\n")
	fmt.Fprintf(w, "# TYPE trading_core_shadow_stats_error gauge\n")
	fmt.Fprintf(w, "trading_core_shadow_stats_error %d\n", statsErr)
}

const candidateMaxBody = 16 << 10

// handleCandidate recibe un candidato del hunter por el camino directo. Responde
// en cuanto lo encola; el carril serializado es el que decide y aplica.
func (a *app) handleCandidate(w http.ResponseWriter, r *http.Request) {
	if !a.ingestEnabled || a.consumer == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"status": "not_found"})
		return
	}
	if subtle.ConstantTimeCompare(
		[]byte(r.Header.Get("X-Hunter-Feed-Token")), []byte(a.ingestToken),
	) != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"status": "unauthorized"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, candidateMaxBody+1))
	if err != nil || len(body) > candidateMaxBody {
		writeJSON(w, http.StatusBadRequest, map[string]string{"status": "bad_request"})
		return
	}
	payload, err := parseHunterPayload(string(body))
	if err != nil || payload.EventID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"status": "invalid_candidate"})
		return
	}
	if !a.consumer.EnqueueCandidate(payload, body) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "ingest_busy"})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
}

const handoffMaxBody = 4 << 10

// handleHandoff recibe de edge la orden de traspasar una oferta bloqueada a
// Magda. El token interno nunca se registra y el trabajo de red lo hace el
// handoffService con el socket y los tokens del puente.
func (a *app) handleHandoff(w http.ResponseWriter, r *http.Request) {
	if a.consumer == nil || a.consumer.handoff == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "handoff_unavailable"})
		return
	}
	if a.cfg.InternalToken == "" || subtle.ConstantTimeCompare(
		[]byte(r.Header.Get("X-Internal-Token")), []byte(a.cfg.InternalToken),
	) != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"status": "unauthorized"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, handoffMaxBody+1))
	if err != nil || len(body) > handoffMaxBody {
		writeJSON(w, http.StatusBadRequest, map[string]string{"status": "bad_request"})
		return
	}
	var request struct {
		OfferUUID string `json:"offerUuid"`
		Reason    string `json:"reason"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Solicitud inválida."})
		return
	}
	request.OfferUUID = strings.TrimSpace(request.OfferUUID)
	if request.OfferUUID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Falta offerUuid."})
		return
	}
	if request.Reason != "" {
		if _, ok := handoff.ParseReason(request.Reason); !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Motivo de traspaso inválido."})
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	row, err := a.consumer.handoff.Create(ctx, request.OfferUUID, request.Reason)
	if err != nil {
		if errors.Is(err, postgres.ErrOfferHandoffCandidateNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "No hay una oferta candidata bloqueada para ese UUID."})
			return
		}
		if a.consumer.logger != nil {
			a.consumer.logger.Warn("crear traspaso a Magda falló",
				"offer_uuid", request.OfferUUID, "error", err)
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "No se pudo crear el traspaso en Magda."})
		return
	}
	message := "Oferta pasada a Magda"
	if row.Status == "failed" {
		message = "Magda no pudo aplicar la oferta."
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{
		"offerUuid": row.OfferUUID, "coin": row.Coin, "amount": row.Amount,
		"receive": row.Receive, "rate": row.Rate, "reason": row.Reason,
		"requestedAmount": row.RequestedAmount, "status": row.Status,
		"orderUuid": row.OrderUUID, "error": row.Error, "message": message,
	}})
}

func (a *app) handleNotFound(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusNotFound, map[string]string{"status": "not_found"})
}

func healthcheck() int {
	port := envOrDefault("PORT", defaultPort)
	client := &http.Client{Timeout: 3 * time.Second}
	response, err := client.Get("http://127.0.0.1:" + port + "/healthz")
	if err != nil {
		return 1
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
