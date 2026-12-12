-- Retención y camino de escritura del hunter.
--
-- Estos índices no se usan en las consultas reales y solo añaden escrituras,
-- WAL y bloat en las tablas que el hunter inserta en cada evento. El claim de
-- hunter_events y la limpieza de hunter_candidates siguen cubiertos por
-- idx_shadow_hunter_events_due_created e idx_shadow_hunter_candidates_observed.
DROP INDEX IF EXISTS shadow.idx_shadow_hunter_candidates_offer;
DROP INDEX IF EXISTS shadow.idx_shadow_hunter_candidates_decision;
DROP INDEX IF EXISTS shadow.idx_shadow_hunter_events_offer;
DROP INDEX IF EXISTS shadow.idx_shadow_hunter_events_due;
DROP INDEX IF EXISTS shadow.idx_shadow_hunter_polls_polled;

-- La retención borra eventos processed por processed_at. Sin este índice el
-- DELETE recorre toda la tabla.
CREATE INDEX IF NOT EXISTS idx_shadow_hunter_events_processed
  ON shadow.hunter_events (state, processed_at)
  WHERE state = 'processed';

-- La retención del feed borra eventos por received_at y conserva los que aún
-- tienen un reenvío pendiente en el outbox.
CREATE INDEX IF NOT EXISTS idx_shadow_qvapay_feed_events_received
  ON shadow.qvapay_feed_events (received_at);
