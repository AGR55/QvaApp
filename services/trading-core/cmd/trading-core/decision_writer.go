package main

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/postgres"
)

const (
	decisionWriterQueue    = 1024
	decisionWriteAttempts  = 3
	decisionWriteTimeout   = 3 * time.Second
	decisionDrainTimeout   = 5 * time.Second
	decisionRetryBaseDelay = 50 * time.Millisecond
)

// decisionJob es una decisión ya aplicada cuya escritura de auditoría se
// difiere para no retrasar el envío a QvaPay. La operación reservada ya está
// persistida con oferta y lado, así que la guarda de doble aplicación no
// depende de esta fila.
type decisionJob struct {
	repository *postgres.HunterEventRepository
	decision   postgres.CoreDecision
	eventID    string
	attempts   int
}

// decisionWriter escribe las decisiones diferidas. Si no logra escribirla, marca
// el evento como fallido: el siguiente procesamiento encuentra la operación ya
// existente y escribe la decisión de forma síncrona (ver recoverDecision).
type decisionWriter struct {
	jobs    chan decisionJob
	logger  *slog.Logger
	written atomic.Uint64
	failed  atomic.Uint64
}

func newDecisionWriter(logger *slog.Logger) *decisionWriter {
	return &decisionWriter{jobs: make(chan decisionJob, decisionWriterQueue), logger: logger}
}

// submit encola una escritura. Devuelve false si no hay escritor o el contexto
// terminó; el llamador escribe entonces de forma síncrona.
func (writer *decisionWriter) submit(ctx context.Context, job decisionJob) bool {
	if writer == nil || ctx.Err() != nil {
		return false
	}
	select {
	case writer.jobs <- job:
		return true
	case <-ctx.Done():
		return false
	}
}

// run procesa la cola hasta que el contexto termina. Al cerrar intenta vaciar
// lo pendiente durante un plazo acotado.
func (writer *decisionWriter) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			writer.drain()
			return
		case job := <-writer.jobs:
			writer.write(ctx, job)
		}
	}
}

func (writer *decisionWriter) drain() {
	drainCtx, cancel := context.WithTimeout(context.Background(), decisionDrainTimeout)
	defer cancel()
	for {
		select {
		case job := <-writer.jobs:
			writer.write(drainCtx, job)
		default:
			return
		}
	}
}

func (writer *decisionWriter) write(ctx context.Context, job decisionJob) {
	var err error
	for attempt := 0; attempt < decisionWriteAttempts; attempt++ {
		writeCtx, cancel := context.WithTimeout(ctx, decisionWriteTimeout)
		err = job.repository.CompleteWithDecision(writeCtx, job.decision, postgres.NowMS())
		cancel()
		if err == nil {
			writer.written.Add(1)
			return
		}
		if ctx.Err() != nil {
			break
		}
		timer := time.NewTimer(decisionRetryBaseDelay << attempt)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	writer.failed.Add(1)
	if writer.logger != nil {
		writer.logger.Warn("escritura diferida de decisión falló; el evento se reintentará",
			"event_id", job.eventID, "error", err)
	}
	failCtx, cancel := context.WithTimeout(context.Background(), decisionWriteTimeout)
	defer cancel()
	_ = job.repository.Fail(failCtx, job.eventID, job.attempts, postgres.NowMS(),
		"escritura diferida de decisión: "+shortError(err, 400))
}

func shortError(err error, max int) string {
	text := err.Error()
	if len(text) > max {
		return text[:max]
	}
	return text
}
