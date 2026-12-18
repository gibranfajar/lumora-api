-- Tambahan backend: kode reset kata sandi pelanggan, satu baris per akun.
CREATE TABLE password_resets (
  customer_id uuid PRIMARY KEY REFERENCES customers(id) ON DELETE CASCADE,
  code_hash text NOT NULL,
  attempts integer NOT NULL DEFAULT 0, -- tebakan untuk kode yang berlaku
  sends integer NOT NULL DEFAULT 1,    -- kode terkirim sejak window_start
  window_start timestamptz NOT NULL,
  sent_at timestamptz NOT NULL,
  expires_at timestamptz NOT NULL
);
