-- Core API (aplikasi mobile): satu baris berisi halaman Snap ATAU instruksi bayar sebuah kanal.
ALTER TABLE midtrans_transactions
  ALTER COLUMN snap_token DROP NOT NULL,
  ALTER COLUMN redirect_url DROP NOT NULL,
  ADD COLUMN channel text,
  ADD COLUMN instruction jsonb,
  ADD CONSTRAINT ck_midtrans_transactions_kind CHECK (
    (channel IS NULL AND snap_token IS NOT NULL AND redirect_url IS NOT NULL) OR
    (channel IS NOT NULL AND instruction IS NOT NULL));
