-- Skema PostgreSQL Lumora (PostgreSQL 15 atau lebih baru).
-- DIHASILKAN dari model/entities.mjs oleh `npm run build`. Jangan ubah manual; ubah modelnya.
--
-- Catatan:
--  * id memakai gen_random_uuid() hanya sebagai cadangan. Backend sebaiknya membuat UUID v7
--    (urut waktu, lebih baik untuk indeks) di aplikasi, atau memakai uuidv7() di PostgreSQL 18.
--  * Uang: bigint Rupiah bulat. Waktu: timestamptz, disimpan UTC.
--  * Untuk Go, buat struct dengan sqlc dari berkas ini.

CREATE OR REPLACE FUNCTION set_updated_at() RETURNS trigger AS $$
BEGIN
  NEW.updated_at = now();
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TYPE product_status AS ENUM ('draft', 'active', 'archived');
CREATE TYPE size AS ENUM ('XS', 'S', 'M', 'L', 'XL');
CREATE TYPE stock_movement_type AS ENUM ('receipt', 'reservation', 'release', 'sale', 'return', 'adjustment', 'damage');
CREATE TYPE store_credit_transaction_reason AS ENUM ('return', 'goodwill', 'used', 'expired');
CREATE TYPE review_status AS ENUM ('pending', 'published', 'hidden');
CREATE TYPE support_ticket_priority AS ENUM ('low', 'normal', 'high');
CREATE TYPE support_ticket_status AS ENUM ('open', 'in_progress', 'closed');
CREATE TYPE voucher_discount_type AS ENUM ('percent', 'amount', 'shipping');
CREATE TYPE voucher_audience AS ENUM ('all', 'first_order', 'tier');
CREATE TYPE payment_method AS ENUM ('card', 'virtual_account', 'qris', 'ewallet');
CREATE TYPE order_status AS ENUM ('pending_payment', 'packed', 'shipped', 'completed', 'cancelled', 'return_requested', 'refunded');
CREATE TYPE payment_status AS ENUM ('pending', 'paid', 'failed', 'expired', 'refunded', 'partially_refunded');
CREATE TYPE return_request_resolution AS ENUM ('refund', 'store_credit', 'exchange');
CREATE TYPE return_request_status AS ENUM ('requested', 'approved', 'rejected', 'received', 'completed');
CREATE TYPE refund_destination AS ENUM ('original_payment', 'store_credit');
CREATE TYPE refund_status AS ENUM ('requested', 'paid', 'failed');
CREATE TYPE shipment_status AS ENUM ('pending', 'shipped', 'in_transit', 'delivered', 'returned');
CREATE TYPE banner_placement AS ENUM ('home_journal', 'home_menswear', 'home_womenswear', 'home_quote', 'home_join');
CREATE TYPE channel AS ENUM ('all', 'web', 'app');
CREATE TYPE editorial_type AS ENUM ('campaign', 'lookbook');
CREATE TYPE popup_audience AS ENUM ('all', 'guest');
CREATE TYPE notification_campaign_channel AS ENUM ('push', 'email', 'whatsapp');
CREATE TYPE notification_campaign_audience AS ENUM ('all', 'members', 'gold_plus', 'inactive_90d');
CREATE TYPE notification_campaign_status AS ENUM ('draft', 'scheduled', 'sent', 'cancelled');

-- Pohon kategori (maksimal 2 tingkat). Kategori utama: Pria dan Wanita; anaknya subkategori.
CREATE TABLE categories (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  parent_id uuid REFERENCES categories(id) ON DELETE RESTRICT,
  name jsonb NOT NULL CHECK (jsonb_typeof(name) = 'object' AND name ? 'id' AND name ? 'en'),
  slug text NOT NULL,
  description jsonb CHECK (jsonb_typeof(description) = 'object' AND description ? 'id' AND description ? 'en'),
  image text,
  sort_order integer NOT NULL DEFAULT 0,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_categories_slug UNIQUE (slug)
);
CREATE INDEX idx_categories_parent_id ON categories (parent_id);
CREATE TRIGGER trg_categories_updated_at BEFORE UPDATE ON categories FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Kumpulan produk bertema (mis. SS27). Berbeda dengan editorial/lookbook yang berisi foto dan cerita.
CREATE TABLE collections (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name jsonb NOT NULL CHECK (jsonb_typeof(name) = 'object' AND name ? 'id' AND name ? 'en'),
  slug text NOT NULL,
  description jsonb CHECK (jsonb_typeof(description) = 'object' AND description ? 'id' AND description ? 'en'),
  image text,
  sort_order integer NOT NULL DEFAULT 0,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_collections_slug UNIQUE (slug)
);
CREATE TRIGGER trg_collections_updated_at BEFORE UPDATE ON collections FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Produk. Stok tidak di sini, melainkan per ukuran di productVariants.
CREATE TABLE products (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  sku text NOT NULL,
  slug text NOT NULL,
  name text NOT NULL,
  category_id uuid NOT NULL REFERENCES categories(id) ON DELETE RESTRICT,
  color text NOT NULL,
  description jsonb NOT NULL CHECK (jsonb_typeof(description) = 'object' AND description ? 'id' AND description ? 'en'),
  price bigint NOT NULL CHECK (price >= 0),
  discount_percent smallint NOT NULL DEFAULT 0 CHECK (discount_percent BETWEEN 0 AND 100),
  cost bigint CHECK (cost >= 0),
  weight_gram integer NOT NULL,
  image_primary text NOT NULL,
  image_hover text,
  is_featured boolean NOT NULL DEFAULT false,
  status product_status NOT NULL DEFAULT 'draft',
  seo_title text,
  seo_description text,
  deleted_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_products_sku UNIQUE (sku),
  CONSTRAINT uq_products_slug UNIQUE (slug),
  CHECK (price >= cost OR cost IS NULL)
);
CREATE INDEX idx_products_category_id ON products (category_id);
CREATE TRIGGER trg_products_updated_at BEFORE UPDATE ON products FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Relasi banyak-ke-banyak produk dan koleksi.
CREATE TABLE product_collections (
  product_id uuid NOT NULL REFERENCES products(id) ON DELETE CASCADE,
  collection_id uuid NOT NULL REFERENCES collections(id) ON DELETE CASCADE,
  sort_order integer NOT NULL DEFAULT 0,
  PRIMARY KEY (product_id, collection_id)
);
CREATE INDEX idx_product_collections_collection_id ON product_collections (collection_id);

-- Satu ukuran dari satu produk. Stok tersedia = stockOnHand - stockReserved.
CREATE TABLE product_variants (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  product_id uuid NOT NULL REFERENCES products(id) ON DELETE CASCADE,
  size size NOT NULL,
  sku text NOT NULL,
  stock_on_hand integer NOT NULL DEFAULT 0,
  stock_reserved integer NOT NULL DEFAULT 0,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_product_variants_product_id_size UNIQUE (product_id, size),
  CONSTRAINT uq_product_variants_sku UNIQUE (sku),
  CHECK (stock_on_hand >= 0),
  CHECK (stock_reserved >= 0),
  CHECK (stock_reserved <= stock_on_hand)
);
CREATE TRIGGER trg_product_variants_updated_at BEFORE UPDATE ON product_variants FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Level member. Level pelanggan dihitung dari total belanja pesanan selesai 12 bulan terakhir.
CREATE TABLE member_tiers (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  code text NOT NULL,
  name text NOT NULL,
  min_spend bigint NOT NULL CHECK (min_spend >= 0),
  discount_percent smallint NOT NULL DEFAULT 0 CHECK (discount_percent BETWEEN 0 AND 100),
  free_shipping boolean NOT NULL DEFAULT false,
  sort_order integer NOT NULL DEFAULT 0,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_member_tiers_code UNIQUE (code)
);
CREATE TRIGGER trg_member_tiers_updated_at BEFORE UPDATE ON member_tiers FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Akun pelanggan. Dipakai bersama oleh web dan app.
CREATE TABLE customers (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  email text NOT NULL,
  first_name text NOT NULL,
  last_name text NOT NULL,
  phone text NOT NULL,
  birth_date date,
  password_hash text,
  tier_id uuid NOT NULL REFERENCES member_tiers(id) ON DELETE RESTRICT,
  store_credit_balance bigint NOT NULL DEFAULT 0 CHECK (store_credit_balance >= 0),
  marketing_opt_in boolean NOT NULL DEFAULT false,
  is_active boolean NOT NULL DEFAULT true,
  last_login_at timestamptz,
  deleted_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_customers_email UNIQUE (email),
  CHECK (email = lower(email))
);
CREATE INDEX idx_customers_tier_id ON customers (tier_id);
CREATE TRIGGER trg_customers_updated_at BEFORE UPDATE ON customers FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Voucher. Satu pesanan maksimal satu voucher. Jumlah terpakai dihitung dari voucherRedemptions, tidak disimpan.
CREATE TABLE vouchers (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  code text NOT NULL,
  title jsonb NOT NULL CHECK (jsonb_typeof(title) = 'object' AND title ? 'id' AND title ? 'en'),
  description jsonb CHECK (jsonb_typeof(description) = 'object' AND description ? 'id' AND description ? 'en'),
  discount_type voucher_discount_type NOT NULL,
  value integer NOT NULL,
  max_discount bigint CHECK (max_discount >= 0),
  min_spend bigint NOT NULL DEFAULT 0 CHECK (min_spend >= 0),
  quota integer,
  per_customer_limit integer NOT NULL DEFAULT 1,
  audience voucher_audience NOT NULL DEFAULT 'all',
  tier_id uuid REFERENCES member_tiers(id) ON DELETE RESTRICT,
  starts_at timestamptz NOT NULL,
  ends_at timestamptz NOT NULL,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_vouchers_code UNIQUE (code),
  CHECK (ends_at > starts_at)
);
CREATE INDEX idx_vouchers_tier_id ON vouchers (tier_id);
CREATE TRIGGER trg_vouchers_updated_at BEFORE UPDATE ON vouchers FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Pesanan. Harga, diskon, dan alamat disalin saat dibuat. Pembayaran dan pengiriman ada di tabel sendiri.
CREATE TABLE orders (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  order_number text NOT NULL,
  customer_id uuid NOT NULL REFERENCES customers(id) ON DELETE RESTRICT,
  status order_status NOT NULL DEFAULT 'pending_payment',
  items_subtotal bigint NOT NULL CHECK (items_subtotal >= 0),
  voucher_id uuid REFERENCES vouchers(id) ON DELETE RESTRICT,
  voucher_discount bigint NOT NULL DEFAULT 0 CHECK (voucher_discount >= 0),
  member_discount bigint NOT NULL DEFAULT 0 CHECK (member_discount >= 0),
  shipping_fee bigint NOT NULL CHECK (shipping_fee >= 0),
  shipping_discount bigint NOT NULL DEFAULT 0 CHECK (shipping_discount >= 0),
  grand_total bigint NOT NULL CHECK (grand_total >= 0),
  shipping_address jsonb NOT NULL,
  customer_note text,
  internal_note text,
  placed_at timestamptz NOT NULL,
  payment_expires_at timestamptz,
  completed_at timestamptz,
  cancelled_at timestamptz,
  cancel_reason text,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_orders_order_number UNIQUE (order_number),
  CHECK (grand_total = items_subtotal - voucher_discount - member_discount + shipping_fee - shipping_discount)
);
CREATE INDEX idx_orders_customer_id ON orders (customer_id);
CREATE INDEX idx_orders_voucher_id ON orders (voucher_id);
CREATE TRIGGER trg_orders_updated_at BEFORE UPDATE ON orders FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Role staf dan izinnya.
CREATE TABLE staff_roles (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  code text NOT NULL,
  name text NOT NULL,
  permissions text[] NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_staff_roles_code UNIQUE (code)
);
CREATE TRIGGER trg_staff_roles_updated_at BEFORE UPDATE ON staff_roles FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Akun staf backoffice, terpisah dari akun pelanggan.
CREATE TABLE staff_users (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  email text NOT NULL,
  name text NOT NULL,
  role_id uuid NOT NULL REFERENCES staff_roles(id) ON DELETE RESTRICT,
  password_hash text,
  is_active boolean NOT NULL DEFAULT true,
  last_login_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_staff_users_email UNIQUE (email),
  CHECK (email = lower(email))
);
CREATE INDEX idx_staff_users_role_id ON staff_users (role_id);
CREATE TRIGGER trg_staff_users_updated_at BEFORE UPDATE ON staff_users FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Buku besar stok, hanya ditambah, tidak pernah diubah. stockOnHand = jumlah onHandDelta; stockReserved = jumlah reservedDelta.
CREATE TABLE stock_movements (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  variant_id uuid NOT NULL REFERENCES product_variants(id) ON DELETE RESTRICT,
  type stock_movement_type NOT NULL,
  on_hand_delta integer NOT NULL,
  reserved_delta integer NOT NULL,
  order_id uuid REFERENCES orders(id) ON DELETE RESTRICT,
  reason text,
  actor_id uuid REFERENCES staff_users(id) ON DELETE RESTRICT,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_stock_movements_variant_id ON stock_movements (variant_id);
CREATE INDEX idx_stock_movements_order_id ON stock_movements (order_id);
CREATE INDEX idx_stock_movements_actor_id ON stock_movements (actor_id);

-- Tabel ukuran dalam cm untuk halaman produk.
CREATE TABLE size_guides (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  category_id uuid REFERENCES categories(id) ON DELETE RESTRICT,
  size size NOT NULL,
  chest_cm integer NOT NULL,
  length_cm integer NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_size_guides_category_id_size UNIQUE (category_id, size)
);
CREATE TRIGGER trg_size_guides_updated_at BEFORE UPDATE ON size_guides FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Diskon terjadwal per produk. Diskon efektif = yang terbesar antara discountPercent produk dan flash sale aktif.
CREATE TABLE flash_sales (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name jsonb NOT NULL CHECK (jsonb_typeof(name) = 'object' AND name ? 'id' AND name ? 'en'),
  product_id uuid NOT NULL REFERENCES products(id) ON DELETE RESTRICT,
  discount_percent smallint NOT NULL CHECK (discount_percent BETWEEN 0 AND 100),
  stock_limit integer NOT NULL,
  starts_at timestamptz NOT NULL,
  ends_at timestamptz NOT NULL,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CHECK (ends_at > starts_at)
);
CREATE INDEX idx_flash_sales_product_id ON flash_sales (product_id);
CREATE TRIGGER trg_flash_sales_updated_at BEFORE UPDATE ON flash_sales FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Buku alamat. Pesanan menyalin alamat saat dibuat, jadi mengubah di sini tidak memengaruhi pesanan lama.
CREATE TABLE customer_addresses (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  customer_id uuid NOT NULL REFERENCES customers(id) ON DELETE CASCADE,
  label text NOT NULL,
  recipient_name text NOT NULL,
  phone text NOT NULL,
  street text NOT NULL,
  district text NOT NULL,
  city text NOT NULL,
  province text NOT NULL,
  postal_code text NOT NULL,
  country text NOT NULL DEFAULT 'Indonesia',
  is_default boolean NOT NULL DEFAULT false,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_customer_addresses_customer_id ON customer_addresses (customer_id);
CREATE TRIGGER trg_customer_addresses_updated_at BEFORE UPDATE ON customer_addresses FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Buku besar kredit toko (berlaku 6 bulan sejak diterbitkan). Hanya ditambah.
CREATE TABLE store_credit_transactions (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  customer_id uuid NOT NULL REFERENCES customers(id) ON DELETE RESTRICT,
  amount bigint NOT NULL,
  reason store_credit_transaction_reason NOT NULL,
  order_id uuid REFERENCES orders(id) ON DELETE RESTRICT,
  expires_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_store_credit_transactions_customer_id ON store_credit_transactions (customer_id);
CREATE INDEX idx_store_credit_transactions_order_id ON store_credit_transactions (order_id);

-- Daftar favorit pelanggan.
CREATE TABLE wishlist_items (
  customer_id uuid NOT NULL REFERENCES customers(id) ON DELETE CASCADE,
  product_id uuid NOT NULL REFERENCES products(id) ON DELETE CASCADE,
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (customer_id, product_id)
);
CREATE INDEX idx_wishlist_items_product_id ON wishlist_items (product_id);

-- Baris pesanan. Nama, SKU, dan harga disalin saat beli, sehingga perubahan produk tidak mengubah pesanan lama.
CREATE TABLE order_items (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  order_id uuid NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
  variant_id uuid NOT NULL REFERENCES product_variants(id) ON DELETE RESTRICT,
  product_id uuid NOT NULL REFERENCES products(id) ON DELETE RESTRICT,
  product_name text NOT NULL,
  sku text NOT NULL,
  size size NOT NULL,
  color text NOT NULL,
  unit_price bigint NOT NULL CHECK (unit_price >= 0),
  discount_percent smallint NOT NULL DEFAULT 0 CHECK (discount_percent BETWEEN 0 AND 100),
  final_unit_price bigint NOT NULL CHECK (final_unit_price >= 0),
  quantity integer NOT NULL,
  line_total bigint NOT NULL CHECK (line_total >= 0),
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CHECK (quantity > 0),
  CHECK (line_total = final_unit_price * quantity)
);
CREATE INDEX idx_order_items_order_id ON order_items (order_id);
CREATE INDEX idx_order_items_variant_id ON order_items (variant_id);
CREATE INDEX idx_order_items_product_id ON order_items (product_id);
CREATE TRIGGER trg_order_items_updated_at BEFORE UPDATE ON order_items FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Ulasan produk, hanya dari pembeli (orderItemId wajib untuk ulasan asli). Tayang setelah dimoderasi.
CREATE TABLE reviews (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  product_id uuid NOT NULL REFERENCES products(id) ON DELETE RESTRICT,
  customer_id uuid NOT NULL REFERENCES customers(id) ON DELETE RESTRICT,
  order_item_id uuid REFERENCES order_items(id) ON DELETE RESTRICT,
  rating integer NOT NULL,
  comment text NOT NULL,
  status review_status NOT NULL DEFAULT 'pending',
  reply text,
  replied_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CHECK (rating BETWEEN 1 AND 5)
);
CREATE INDEX idx_reviews_product_id ON reviews (product_id);
CREATE INDEX idx_reviews_customer_id ON reviews (customer_id);
CREATE INDEX idx_reviews_order_item_id ON reviews (order_item_id);
CREATE TRIGGER trg_reviews_updated_at BEFORE UPDATE ON reviews FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Tiket bantuan pelanggan.
CREATE TABLE support_tickets (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  ticket_number text NOT NULL,
  customer_id uuid NOT NULL REFERENCES customers(id) ON DELETE RESTRICT,
  order_id uuid REFERENCES orders(id) ON DELETE RESTRICT,
  subject text NOT NULL,
  message text NOT NULL,
  priority support_ticket_priority NOT NULL DEFAULT 'normal',
  status support_ticket_status NOT NULL DEFAULT 'open',
  reply text,
  assigned_to_id uuid REFERENCES staff_users(id) ON DELETE RESTRICT,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_support_tickets_ticket_number UNIQUE (ticket_number)
);
CREATE INDEX idx_support_tickets_customer_id ON support_tickets (customer_id);
CREATE INDEX idx_support_tickets_order_id ON support_tickets (order_id);
CREATE INDEX idx_support_tickets_assigned_to_id ON support_tickets (assigned_to_id);
CREATE TRIGGER trg_support_tickets_updated_at BEFORE UPDATE ON support_tickets FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Pelanggan buletin (boleh belum punya akun).
CREATE TABLE newsletter_subscribers (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  email text NOT NULL,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_newsletter_subscribers_email UNIQUE (email)
);
CREATE TRIGGER trg_newsletter_subscribers_updated_at BEFORE UPDATE ON newsletter_subscribers FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Kartu hadiah.
CREATE TABLE gift_cards (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  code text NOT NULL,
  initial_amount bigint NOT NULL CHECK (initial_amount >= 0),
  balance bigint NOT NULL CHECK (balance >= 0),
  recipient_email text,
  expires_at timestamptz NOT NULL,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_gift_cards_code UNIQUE (code),
  CHECK (balance <= initial_amount)
);
CREATE TRIGGER trg_gift_cards_updated_at BEFORE UPDATE ON gift_cards FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Metode pembayaran yang dibuka di checkout.
CREATE TABLE payment_methods (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  code payment_method NOT NULL,
  name text NOT NULL,
  is_active boolean NOT NULL DEFAULT true,
  sort_order integer NOT NULL DEFAULT 0,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_payment_methods_code UNIQUE (code)
);
CREATE TRIGGER trg_payment_methods_updated_at BEFORE UPDATE ON payment_methods FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Percobaan pembayaran. Satu pesanan boleh punya beberapa (mis. gagal lalu coba metode lain).
CREATE TABLE payments (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  order_id uuid NOT NULL REFERENCES orders(id) ON DELETE RESTRICT,
  method payment_method NOT NULL,
  provider text,
  provider_reference text,
  status payment_status NOT NULL DEFAULT 'pending',
  amount bigint NOT NULL CHECK (amount >= 0),
  paid_at timestamptz,
  expires_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_payments_order_id ON payments (order_id);
CREATE TRIGGER trg_payments_updated_at BEFORE UPDATE ON payments FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Pemakaian voucher; satu baris per pesanan.
CREATE TABLE voucher_redemptions (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  voucher_id uuid NOT NULL REFERENCES vouchers(id) ON DELETE RESTRICT,
  customer_id uuid NOT NULL REFERENCES customers(id) ON DELETE RESTRICT,
  order_id uuid NOT NULL REFERENCES orders(id) ON DELETE RESTRICT,
  amount bigint NOT NULL CHECK (amount >= 0),
  created_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_voucher_redemptions_order_id UNIQUE (order_id)
);
CREATE INDEX idx_voucher_redemptions_voucher_id ON voucher_redemptions (voucher_id);
CREATE INDEX idx_voucher_redemptions_customer_id ON voucher_redemptions (customer_id);

-- Permintaan retur/tukar. Diajukan maksimal 14 hari setelah barang diterima; barang diskon tidak dapat diretur.
CREATE TABLE return_requests (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  order_id uuid NOT NULL REFERENCES orders(id) ON DELETE RESTRICT,
  reason text NOT NULL,
  resolution return_request_resolution NOT NULL,
  status return_request_status NOT NULL DEFAULT 'requested',
  decided_by_id uuid REFERENCES staff_users(id) ON DELETE RESTRICT,
  decided_at timestamptz,
  note text,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_return_requests_order_id ON return_requests (order_id);
CREATE INDEX idx_return_requests_decided_by_id ON return_requests (decided_by_id);
CREATE TRIGGER trg_return_requests_updated_at BEFORE UPDATE ON return_requests FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Pengembalian dana ke metode asal atau kredit toko.
CREATE TABLE refunds (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  order_id uuid NOT NULL REFERENCES orders(id) ON DELETE RESTRICT,
  payment_id uuid REFERENCES payments(id) ON DELETE RESTRICT,
  return_request_id uuid REFERENCES return_requests(id) ON DELETE RESTRICT,
  amount bigint NOT NULL CHECK (amount >= 0),
  destination refund_destination NOT NULL,
  status refund_status NOT NULL DEFAULT 'requested',
  processed_at timestamptz,
  processed_by_id uuid REFERENCES staff_users(id) ON DELETE RESTRICT,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_refunds_order_id ON refunds (order_id);
CREATE INDEX idx_refunds_payment_id ON refunds (payment_id);
CREATE INDEX idx_refunds_return_request_id ON refunds (return_request_id);
CREATE INDEX idx_refunds_processed_by_id ON refunds (processed_by_id);
CREATE TRIGGER trg_refunds_updated_at BEFORE UPDATE ON refunds FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Kurir dan layanannya.
CREATE TABLE shipping_methods (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  courier_code text NOT NULL,
  courier_name text NOT NULL,
  service_code text NOT NULL,
  service_name text NOT NULL,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_shipping_methods_courier_code_service_code UNIQUE (courier_code, service_code)
);
CREATE TRIGGER trg_shipping_methods_updated_at BEFORE UPDATE ON shipping_methods FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Kelompok provinsi untuk tarif.
CREATE TABLE shipping_zones (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name text NOT NULL,
  provinces text[] NOT NULL,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER trg_shipping_zones_updated_at BEFORE UPDATE ON shipping_zones FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Tarif = baseFee + perKgFee x kg (dibulatkan ke atas). Berat = jumlah weightGram x quantity.
CREATE TABLE shipping_rates (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  zone_id uuid NOT NULL REFERENCES shipping_zones(id) ON DELETE CASCADE,
  method_id uuid NOT NULL REFERENCES shipping_methods(id) ON DELETE CASCADE,
  base_fee bigint NOT NULL CHECK (base_fee >= 0),
  per_kg_fee bigint NOT NULL CHECK (per_kg_fee >= 0),
  eta_min_days integer NOT NULL,
  eta_max_days integer NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_shipping_rates_zone_id_method_id UNIQUE (zone_id, method_id),
  CHECK (eta_max_days >= eta_min_days)
);
CREATE INDEX idx_shipping_rates_method_id ON shipping_rates (method_id);
CREATE TRIGGER trg_shipping_rates_updated_at BEFORE UPDATE ON shipping_rates FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Pengiriman satu pesanan. Dibuat saat pesanan mulai dikemas; resi diisi saat dikirim.
CREATE TABLE shipments (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  order_id uuid NOT NULL REFERENCES orders(id) ON DELETE RESTRICT,
  method_id uuid NOT NULL REFERENCES shipping_methods(id) ON DELETE RESTRICT,
  tracking_number text,
  status shipment_status NOT NULL DEFAULT 'pending',
  fee bigint NOT NULL CHECK (fee >= 0),
  weight_gram integer NOT NULL,
  shipped_at timestamptz,
  delivered_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_shipments_order_id UNIQUE (order_id)
);
CREATE INDEX idx_shipments_method_id ON shipments (method_id);
CREATE TRIGGER trg_shipments_updated_at BEFORE UPDATE ON shipments FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Banner beranda. Tayang jika isActive dan tanggal sedang berlaku.
CREATE TABLE banners (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  title jsonb NOT NULL CHECK (jsonb_typeof(title) = 'object' AND title ? 'id' AND title ? 'en'),
  placement banner_placement NOT NULL,
  image text NOT NULL,
  link text NOT NULL,
  channel channel NOT NULL DEFAULT 'all',
  sort_order integer NOT NULL DEFAULT 0,
  starts_at timestamptz NOT NULL,
  ends_at timestamptz NOT NULL,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CHECK (ends_at > starts_at)
);
CREATE TRIGGER trg_banners_updated_at BEFORE UPDATE ON banners FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Slide hero beranda: foto model yang menampilkan satu produk.
CREATE TABLE hero_slides (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  product_id uuid NOT NULL REFERENCES products(id) ON DELETE RESTRICT,
  model_image text NOT NULL,
  tint text NOT NULL,
  channel channel NOT NULL DEFAULT 'all',
  sort_order integer NOT NULL DEFAULT 0,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_hero_slides_product_id ON hero_slides (product_id);
CREATE TRIGGER trg_hero_slides_updated_at BEFORE UPDATE ON hero_slides FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Konten editorial: campaign dan lookbook.
CREATE TABLE editorials (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  type editorial_type NOT NULL,
  slug text NOT NULL,
  title text NOT NULL,
  summary jsonb NOT NULL CHECK (jsonb_typeof(summary) = 'object' AND summary ? 'id' AND summary ? 'en'),
  image text NOT NULL,
  published_at timestamptz NOT NULL,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_editorials_slug UNIQUE (slug)
);
CREATE TRIGGER trg_editorials_updated_at BEFORE UPDATE ON editorials FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Teks berjalan di atas beranda.
CREATE TABLE ticker_messages (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  text jsonb NOT NULL CHECK (jsonb_typeof(text) = 'object' AND text ? 'id' AND text ? 'en'),
  sort_order integer NOT NULL DEFAULT 0,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER trg_ticker_messages_updated_at BEFORE UPDATE ON ticker_messages FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Pop-up pengumuman.
CREATE TABLE popups (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  title jsonb NOT NULL CHECK (jsonb_typeof(title) = 'object' AND title ? 'id' AND title ? 'en'),
  image text,
  link text,
  audience popup_audience NOT NULL DEFAULT 'all',
  starts_at timestamptz NOT NULL,
  ends_at timestamptz NOT NULL,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CHECK (ends_at > starts_at)
);
CREATE TRIGGER trg_popups_updated_at BEFORE UPDATE ON popups FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Susunan bagian beranda: bisa diurutkan dan dimatikan.
CREATE TABLE home_sections (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  code text NOT NULL,
  title text NOT NULL,
  sort_order integer NOT NULL DEFAULT 0,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_home_sections_code UNIQUE (code)
);
CREATE TRIGGER trg_home_sections_updated_at BEFORE UPDATE ON home_sections FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Halaman statis dan legal. Isi berupa bagian (judul dan paragraf) per bahasa.
CREATE TABLE pages (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  slug text NOT NULL,
  title jsonb NOT NULL CHECK (jsonb_typeof(title) = 'object' AND title ? 'id' AND title ? 'en'),
  content jsonb NOT NULL,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_pages_slug UNIQUE (slug)
);
CREATE TRIGGER trg_pages_updated_at BEFORE UPDATE ON pages FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Pertanyaan umum.
CREATE TABLE faqs (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  question jsonb NOT NULL CHECK (jsonb_typeof(question) = 'object' AND question ? 'id' AND question ? 'en'),
  answer jsonb NOT NULL CHECK (jsonb_typeof(answer) = 'object' AND answer ? 'id' AND answer ? 'en'),
  sort_order integer NOT NULL DEFAULT 0,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER trg_faqs_updated_at BEFORE UPDATE ON faqs FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Toko fisik.
CREATE TABLE stores (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name text NOT NULL,
  venue text NOT NULL,
  address text NOT NULL,
  phone text NOT NULL,
  opening_hours jsonb NOT NULL,
  image text,
  sort_order integer NOT NULL DEFAULT 0,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER trg_stores_updated_at BEFORE UPDATE ON stores FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Pustaka media. Berkas disimpan di penyimpanan objek; tabel ini mencatat path-nya. Kolom gambar di tabel lain berisi path ini.
CREATE TABLE media_assets (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  path text NOT NULL,
  name text NOT NULL,
  mime_type text NOT NULL,
  width integer,
  height integer,
  size_bytes integer,
  alt_text jsonb CHECK (jsonb_typeof(alt_text) = 'object' AND alt_text ? 'id' AND alt_text ? 'en'),
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_media_assets_path UNIQUE (path)
);
CREATE TRIGGER trg_media_assets_updated_at BEFORE UPDATE ON media_assets FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Pesan terjadwal ke pelanggan (push, email, WhatsApp).
CREATE TABLE notification_campaigns (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  title text NOT NULL,
  message text NOT NULL,
  channel notification_campaign_channel NOT NULL,
  audience notification_campaign_audience NOT NULL,
  scheduled_at timestamptz NOT NULL,
  sent_at timestamptz,
  status notification_campaign_status NOT NULL DEFAULT 'draft',
  created_by_id uuid REFERENCES staff_users(id) ON DELETE RESTRICT,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_notification_campaigns_created_by_id ON notification_campaigns (created_by_id);
CREATE TRIGGER trg_notification_campaigns_updated_at BEFORE UPDATE ON notification_campaigns FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Jejak aktivitas staf. Hanya ditambah.
CREATE TABLE audit_logs (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  actor_id uuid REFERENCES staff_users(id) ON DELETE RESTRICT,
  action text NOT NULL,
  entity text NOT NULL,
  entity_id uuid,
  summary text NOT NULL,
  metadata jsonb,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_audit_logs_actor_id ON audit_logs (actor_id);

-- Pengaturan toko (satu baris). Aturan dari Syarat & Ketentuan disimpan di sini agar tidak hardcode di web dan app.
CREATE TABLE store_settings (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  support_email text NOT NULL,
  phone text NOT NULL,
  whatsapp text NOT NULL,
  address text NOT NULL,
  free_shipping_threshold bigint NOT NULL CHECK (free_shipping_threshold >= 0),
  payment_deadline_hours integer NOT NULL,
  cancel_window_hours integer NOT NULL,
  return_window_days integer NOT NULL,
  store_credit_valid_months integer NOT NULL,
  min_age integer NOT NULL,
  low_stock_threshold integer NOT NULL,
  maintenance_mode boolean NOT NULL DEFAULT false,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX uq_store_settings_singleton ON store_settings ((true));
CREATE TRIGGER trg_store_settings_updated_at BEFORE UPDATE ON store_settings FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Indeks tambahan untuk pencarian yang sering dipakai
CREATE INDEX idx_orders_customer_placed ON orders (customer_id, placed_at DESC);
CREATE INDEX idx_orders_status_placed ON orders (status, placed_at DESC);
CREATE INDEX idx_products_status_category ON products (status, category_id) WHERE deleted_at IS NULL;
CREATE INDEX idx_stock_movements_variant ON stock_movements (variant_id, created_at);
CREATE INDEX idx_audit_logs_entity ON audit_logs (entity, entity_id);
