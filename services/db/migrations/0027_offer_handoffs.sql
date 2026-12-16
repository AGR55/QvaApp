-- Traspasos de ofertas de QvaApply a Magda. La clave offer_uuid es idempotente:
-- una oferta no se envía dos veces al puente de Magda.
CREATE TABLE IF NOT EXISTS shadow.offer_handoffs (
  offer_uuid text PRIMARY KEY,
  event_id text NOT NULL DEFAULT '',
  coin text NOT NULL,
  side text NOT NULL DEFAULT '',
  amount text NOT NULL,
  receive text NOT NULL,
  rate text NOT NULL,
  reason text NOT NULL,
  requested_amount text NOT NULL,
  status text NOT NULL CHECK (status IN ('pending', 'applied', 'failed')),
  order_uuid text NOT NULL DEFAULT '',
  error text NOT NULL DEFAULT '',
  created_at bigint NOT NULL,
  updated_at bigint NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_shadow_offer_handoffs_status_updated
  ON shadow.offer_handoffs (status, updated_at DESC);
