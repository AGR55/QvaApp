-- Saldo antes/después de cada movimiento fiat. Las filas históricas quedan
-- nulas; las nuevas permiten verificar que el libro cuadra.
ALTER TABLE shadow.fiat_ledger
  ADD COLUMN IF NOT EXISTS balance_before numeric(20,8);
ALTER TABLE shadow.fiat_ledger
  ADD COLUMN IF NOT EXISTS balance_after numeric(20,8);
