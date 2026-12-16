-- La operación reservada guarda su oferta y su lado. La guarda contra doble
-- aplicación y el cálculo de exposición ya no dependen de core_decisions, que
-- ahora se escribe después del envío. Seguro de aplicar varias veces.

ALTER TABLE shadow.core_operations ADD COLUMN IF NOT EXISTS offer_uuid TEXT NOT NULL DEFAULT '';
ALTER TABLE shadow.core_operations ADD COLUMN IF NOT EXISTS side TEXT NOT NULL DEFAULT '';

UPDATE shadow.core_operations o
SET offer_uuid = d.offer_uuid, side = d.side
FROM shadow.core_decisions d
WHERE d.event_id = o.operation_id
  AND (o.offer_uuid = '' OR o.side = '');

CREATE INDEX IF NOT EXISTS idx_shadow_core_operations_offer_state
  ON shadow.core_operations (offer_uuid, state);
