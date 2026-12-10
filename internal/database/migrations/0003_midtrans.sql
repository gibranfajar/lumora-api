-- Tambahan backend: halaman bayar Snap per percobaan pembayaran (kontrak tidak punya kolomnya).
CREATE TABLE midtrans_transactions (
  payment_id uuid PRIMARY KEY REFERENCES payments(id) ON DELETE CASCADE,
  snap_token text NOT NULL,
  redirect_url text NOT NULL,
  closed_at timestamptz, -- sudah diminta ditutup di Midtrans
  created_at timestamptz NOT NULL DEFAULT now()
);
