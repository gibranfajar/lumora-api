-- Flash sale dan voucher yang sudah diumumkan lewat notifikasi, agar tiap promo hanya sekali.
CREATE TABLE promo_notifications (
  kind text NOT NULL CHECK (kind IN ('flash_sale', 'voucher')),
  ref_id uuid NOT NULL,
  sent_at timestamptz NOT NULL,
  PRIMARY KEY (kind, ref_id)
);

-- Promo yang sudah berjalan saat fitur ini dipasang tidak diumumkan.
INSERT INTO promo_notifications SELECT 'flash_sale', id, now() FROM flash_sales WHERE is_active AND starts_at <= now();
INSERT INTO promo_notifications SELECT 'voucher', id, now() FROM vouchers WHERE is_active AND starts_at <= now();
