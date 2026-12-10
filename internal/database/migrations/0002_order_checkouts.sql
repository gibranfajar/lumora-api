-- Tambahan backend (di luar kontrak). Tabel orders tidak menyimpan layanan kurir pilihan pembeli,
-- padahal baris shipments baru dibuat setelah pembayaran. Pilihan itu disimpan di sini.
CREATE TABLE order_checkouts (
  order_id uuid PRIMARY KEY REFERENCES orders(id) ON DELETE CASCADE,
  shipping_method_id uuid NOT NULL REFERENCES shipping_methods(id) ON DELETE RESTRICT,
  weight_gram integer NOT NULL CHECK (weight_gram >= 0)
);
