-- Estado idempotente del vigilante del chat P2P. Cada operación activa tiene
-- una fila: evita reenviar avisos o cancelar dos veces tras un reinicio.
CREATE TABLE IF NOT EXISTS shadow.operation_chat_state (
  operation_uuid text PRIMARY KEY,
  start_notice_at bigint,
  payment_notice_at bigint,
  rating_notice_at bigint,
  cancel_requested_at bigint,
  cancel_confirmed_at bigint,
  cancel_reply_at bigint,
  last_message_at bigint NOT NULL DEFAULT 0,
  last_message_id text NOT NULL DEFAULT '',
  updated_at bigint NOT NULL
);

-- El vigilante consulta operaciones activas y completadas recientes por
-- updated_at. El índice de 0017 usa created_at y no cubre esta lectura.
CREATE INDEX IF NOT EXISTS idx_shadow_local_operations_state_updated
  ON shadow.local_operations (state, updated_at DESC);
