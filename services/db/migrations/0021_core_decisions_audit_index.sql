-- El panel pide las últimas decisiones por created_at. Sin este índice la
-- consulta ordena 150k+ filas y puede superar el timeout de /api/audit.
CREATE INDEX IF NOT EXISTS idx_shadow_core_decisions_created_event
  ON shadow.core_decisions (created_at DESC, event_id);
