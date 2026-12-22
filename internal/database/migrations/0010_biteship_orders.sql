-- Pengiriman yang dipesan lewat Biteship. Nomor resinya juga tersimpan di shipments.
CREATE TABLE biteship_orders (
  order_id uuid PRIMARY KEY REFERENCES orders(id) ON DELETE CASCADE,
  biteship_order_id text NOT NULL,
  tracking_id text NOT NULL,
  waybill_id text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);
