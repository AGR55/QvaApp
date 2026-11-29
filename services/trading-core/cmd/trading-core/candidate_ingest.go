package main

import (
	"context"

	"github.com/AGR55/QvaApp/services/trading-core/internal/platform/postgres"
)

// candidateIngest es el cuerpo de un candidato que llega por el camino directo
// del hunter. Solo se usa en memoria; la persistencia normal sigue siendo el
// respaldo si el core no lo acepta.
type candidateIngest struct {
	body []byte
}

// EnqueueCandidate acepta un candidato para el carril directo sin bloquear la
// petición HTTP. Devuelve false si la cola está llena o no hay core.
func (consumer *hunterConsumer) EnqueueCandidate(body []byte) bool {
	if consumer == nil || consumer.ingestQueue == nil || len(body) == 0 {
		return false
	}
	select {
	case consumer.ingestQueue <- candidateIngest{body: append([]byte(nil), body...)}:
		return true
	default:
		return false
	}
}

// runIngest procesa el carril directo en serie. El claim es atómico: si el
// lote ya insertó o reclamó el evento, aquí no se duplica.
func (consumer *hunterConsumer) runIngest(ctx context.Context) {
	repository := postgres.NewHunterEventRepository(consumer.pool)
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-consumer.ingestQueue:
			payload, err := parseHunterPayload(string(job.body))
			if err != nil || payload.EventID == "" || payload.OfferUUID == "" {
				if consumer.logger != nil {
					consumer.logger.Warn("candidato directo inválido", "error", err)
				}
				continue
			}
			event := postgres.HunterEvent{
				EventID: payload.EventID, PayloadJSON: string(job.body), Attempts: 1,
			}
			claimed, err := repository.ClaimOrInsert(ctx, event,
				payload.OfferUUID, payload.Coin, payload.Side, payload.Decision,
				payload.Rate, "ingest", postgres.NowMS())
			if err != nil {
				if consumer.logger != nil {
					consumer.logger.Warn("no se pudo reclamar el candidato directo",
						"event_id", payload.EventID, "error", err)
				}
				continue
			}
			if !claimed {
				continue
			}
			consumer.consume(ctx, repository, event)
		}
	}
}
