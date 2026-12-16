-- Tablas de alto recambio: eventos y candidatos pasan por pending/claimed/
-- processed y generan dead tuples. El default de autovacuum (20%) deja la
-- visibility map vieja y los counts del panel vuelven a hacer heap fetches.
-- Estos umbrales son idempotentes y no reescriben las tablas.
ALTER TABLE shadow.hunter_events SET (
  autovacuum_vacuum_scale_factor = 0.02,
  autovacuum_analyze_scale_factor = 0.01
);
ALTER TABLE shadow.core_decisions SET (
  autovacuum_vacuum_scale_factor = 0.02,
  autovacuum_analyze_scale_factor = 0.01
);
ALTER TABLE shadow.hunter_candidates SET (
  autovacuum_vacuum_scale_factor = 0.02,
  autovacuum_analyze_scale_factor = 0.01
);
ALTER TABLE shadow.hunter_polls SET (
  autovacuum_vacuum_scale_factor = 0.02,
  autovacuum_analyze_scale_factor = 0.01
);
ALTER TABLE shadow.qvapay_feed_events SET (
  autovacuum_vacuum_scale_factor = 0.02,
  autovacuum_analyze_scale_factor = 0.01
);
ALTER TABLE shadow.qvapay_feed_forward_outbox SET (
  autovacuum_vacuum_scale_factor = 0.02,
  autovacuum_analyze_scale_factor = 0.01
);
ALTER TABLE shadow.core_operations SET (
  autovacuum_vacuum_scale_factor = 0.05,
  autovacuum_analyze_scale_factor = 0.02
);
