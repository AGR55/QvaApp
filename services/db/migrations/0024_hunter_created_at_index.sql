-- Índice temporal para localizar las filas antiguas de hunter_events cuyo
-- created_at quedó en segundos. La normalización lo vacía; las filas nuevas
-- en milisegundos no entran en el predicado parcial y no pagan escritura.
CREATE INDEX IF NOT EXISTS idx_shadow_hunter_events_seconds_created
  ON shadow.hunter_events (created_at)
  WHERE created_at > 0 AND created_at < 100000000000;
