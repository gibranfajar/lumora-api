package api

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"lumora/internal/biteship"
	"lumora/internal/rules"
)

type settings struct {
	FreeShippingThreshold  int64
	PaymentDeadlineHours   int
	CancelWindowHours      int
	ReturnWindowDays       int
	StoreCreditValidMonths int
	LowStockThreshold      int
	MaintenanceMode        bool
}

func loadSettings(ctx context.Context, q querier) (st settings, err error) {
	err = q.QueryRow(ctx, `SELECT free_shipping_threshold, payment_deadline_hours, cancel_window_hours, return_window_days,
		store_credit_valid_months, low_stock_threshold, maintenance_mode FROM store_settings`).Scan(
		&st.FreeShippingThreshold, &st.PaymentDeadlineHours, &st.CancelWindowHours, &st.ReturnWindowDays,
		&st.StoreCreditValidMonths, &st.LowStockThreshold, &st.MaintenanceMode)
	return st, err
}

type cartItem struct {
	VariantID string `json:"variantId"`
	Quantity  int    `json:"quantity"`
}

type checkoutInput struct {
	Items            []cartItem `json:"items"`
	AddressID        string     `json:"addressId"`
	ShippingMethodID string     `json:"shippingMethodId"`
	VoucherCode      string     `json:"voucherCode"`
	PaymentMethod    string     `json:"paymentMethod"`
	PaymentChannel   string     `json:"paymentChannel"` // kanal Core API; kosong berarti halaman Snap
	CustomerNote     *string    `json:"customerNote"`

	live []biteship.Cost // tarif Biteship untuk alamat ini, diisi server; nil berarti tarif zona toko
}

type quoteLine struct {
	VariantID       string `json:"variantId"`
	ProductID       string `json:"productId"`
	ProductName     string `json:"productName"`
	SKU             string `json:"sku"`
	Size            string `json:"size"`
	Color           string `json:"color"`
	UnitPrice       int64  `json:"unitPrice"`
	DiscountPercent int    `json:"discountPercent"`
	FinalUnitPrice  int64  `json:"finalUnitPrice"`
	Quantity        int    `json:"quantity"`
	LineTotal       int64  `json:"lineTotal"`
}

type shippingAddress struct {
	RecipientName string `json:"recipientName"`
	Phone         string `json:"phone"`
	Street        string `json:"street"`
	District      string `json:"district"`
	City          string `json:"city"`
	Province      string `json:"province"`
	PostalCode    string `json:"postalCode"`
	Country       string `json:"country"`
}

type quote struct {
	rules.Totals
	Items      []quoteLine `json:"items"`
	WeightGram int         `json:"weightGram"`
	VoucherID  *string     `json:"voucherId"`
	// ShippingSource asal ongkir: "biteship" atau "store" (zona dan tarif toko).
	ShippingSource string `json:"shippingSource"`
	// ShippingEtdDays perkiraan lama kirim dalam hari ("2" atau "1-2"), hanya ada pada tarif Biteship.
	ShippingEtdDays string `json:"shippingEtdDays,omitempty"`
	address         shippingAddress
}

func memberTiers(ctx context.Context, q querier) ([]rules.Tier, error) {
	rows, err := q.Query(ctx, `SELECT id, min_spend, discount_percent, free_shipping FROM member_tiers`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[rules.Tier])
}

// spendSQL: belanja pesanan selesai 365 hari sebelum $2 milik pelanggan $1.
const spendSQL = `SELECT coalesce(sum(items_subtotal),0)::bigint FROM orders
	WHERE customer_id=$1 AND status='completed' AND placed_at < $2 AND placed_at > $2::timestamptz - interval '365 days'`

// price menghitung ulang seluruh nilai pesanan di server. Harus dipanggil di dalam transaksi;
// baris pelanggan, voucher, varian, dan flash sale dikunci (urutan tetap) agar tidak oversell.
func (s *Server) price(ctx context.Context, tx pgx.Tx, customerID string, in checkoutInput, now time.Time, st settings) (*quote, error) {
	if len(in.Items) == 0 || len(in.Items) > 50 {
		return nil, invalid("items harus berisi 1 sampai 50 barang")
	}
	qty := map[string]int{}
	for _, it := range in.Items {
		if it.Quantity < 1 || it.Quantity > 99 {
			return nil, invalid("quantity harus 1 sampai 99")
		}
		qty[strings.ToLower(it.VariantID)] += it.Quantity
	}
	ids := make([]string, 0, len(qty))
	for id := range qty {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	if _, err := tx.Exec(ctx, `SELECT 1 FROM customers WHERE id=$1 FOR UPDATE`, customerID); err != nil {
		return nil, err
	}

	q := &quote{}
	a := &q.address
	err := tx.QueryRow(ctx, `SELECT recipient_name, phone, street, district, city, province, postal_code, country
		FROM customer_addresses WHERE id=$1 AND customer_id=$2`, in.AddressID, customerID).
		Scan(&a.RecipientName, &a.Phone, &a.Street, &a.District, &a.City, &a.Province, &a.PostalCode, &a.Country)
	if err == pgx.ErrNoRows {
		return nil, invalid("alamat tidak ditemukan")
	} else if err != nil {
		return nil, err
	}

	var voucher *voucherRow
	if code := strings.ToUpper(strings.TrimSpace(in.VoucherCode)); code != "" {
		if voucher, err = lockVoucher(ctx, tx, code); err != nil {
			return nil, err
		}
	}

	type variant struct {
		ID, ProductID, Name, SKU, Size, Color string
		Price                                 int64
		Discount, Weight, Available           int
	}
	rows, err := tx.Query(ctx, `SELECT v.id, p.id, p.name, v.sku, v.size::text, p.color, p.price, p.discount_percent, p.weight_gram, v.stock_on_hand - v.stock_reserved
		FROM product_variants v JOIN products p ON p.id=v.product_id
		WHERE v.id = ANY($1::uuid[]) AND p.status='active' AND p.deleted_at IS NULL ORDER BY v.id FOR UPDATE OF v`, ids)
	if err != nil {
		return nil, err
	}
	variants, err := pgx.CollectRows(rows, pgx.RowToStructByPos[variant])
	if err != nil {
		return nil, err
	}
	if len(variants) != len(ids) {
		return nil, invalid("ada barang yang tidak tersedia")
	}
	productIDs := make([]string, len(variants))
	for i, v := range variants {
		productIDs[i] = v.ProductID
		if v.Available < qty[v.ID] {
			return nil, conflict("stok %s ukuran %s tinggal %d", v.Name, v.Size, v.Available)
		}
	}

	// Flash sale aktif: kunci barisnya, lalu hitung sisa kuota unit.
	type flash struct {
		ID, ProductID string
		Discount      int
		Limit         int
		Starts, Ends  time.Time
		left          int
	}
	rows, err = tx.Query(ctx, `SELECT id, product_id, discount_percent, stock_limit, starts_at, ends_at FROM flash_sales
		WHERE product_id = ANY($1::uuid[]) AND is_active AND $2 BETWEEN starts_at AND ends_at ORDER BY id FOR UPDATE`, productIDs, now)
	if err != nil {
		return nil, err
	}
	flashes, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*flash, error) {
		f := &flash{}
		return f, r.Scan(&f.ID, &f.ProductID, &f.Discount, &f.Limit, &f.Starts, &f.Ends)
	})
	if err != nil {
		return nil, err
	}
	best := map[string]*flash{}
	for _, f := range flashes {
		var sold int
		if err := tx.QueryRow(ctx, `SELECT coalesce(sum(i.quantity),0)::int FROM order_items i JOIN orders o ON o.id=i.order_id
			WHERE i.product_id=$1 AND i.discount_percent=$2 AND o.status<>'cancelled' AND o.placed_at BETWEEN $3 AND $4`,
			f.ProductID, f.Discount, f.Starts, f.Ends).Scan(&sold); err != nil {
			return nil, err
		}
		f.left = f.Limit - sold
		if f.left > 0 && (best[f.ProductID] == nil || f.Discount > best[f.ProductID].Discount) {
			best[f.ProductID] = f
		}
	}

	add := func(v variant, discount, n int) {
		final := rules.FinalUnitPrice(v.Price, discount)
		q.Items = append(q.Items, quoteLine{v.ID, v.ProductID, v.Name, v.SKU, v.Size, v.Color, v.Price, discount, final, n, final * int64(n)})
		q.ItemsSubtotal += final * int64(n)
		q.WeightGram += v.Weight * n
	}
	for _, v := range variants {
		n := qty[v.ID]
		// Unit di atas kuota flash sale memakai diskon produk biasa (baris terpisah).
		if f := best[v.ProductID]; f != nil && f.Discount > v.Discount && f.left > 0 {
			k := min(n, f.left)
			f.left -= k
			add(v, f.Discount, k)
			n -= k
		}
		if n > 0 {
			add(v, v.Discount, n)
		}
	}

	tiers, err := memberTiers(ctx, tx)
	if err != nil {
		return nil, err
	}
	var spend int64
	if err := tx.QueryRow(ctx, spendSQL, customerID, now).Scan(&spend); err != nil {
		return nil, err
	}
	tier := rules.TierFor(spend, tiers)

	// Tarif Biteship diutamakan. Zona toko dipakai bila tarifnya tidak ada.
	option, live, err := liveFee(ctx, tx, in.ShippingMethodID, in.live)
	if err != nil {
		return nil, err
	}
	fee := option.Cost
	q.ShippingSource, q.ShippingEtdDays = "biteship", etdDays(option.ETD)
	if !live {
		q.ShippingSource = "store"
		var base, perKg int64
		err = tx.QueryRow(ctx, `SELECT r.base_fee, r.per_kg_fee FROM shipping_rates r
			JOIN shipping_zones z ON z.id=r.zone_id AND z.is_active JOIN shipping_methods m ON m.id=r.method_id AND m.is_active
			WHERE m.id=$1 AND $2 = ANY(z.provinces) ORDER BY z.created_at LIMIT 1`, in.ShippingMethodID, a.Province).Scan(&base, &perKg)
		if err == pgx.ErrNoRows {
			return nil, invalid("layanan kurir tidak tersedia untuk provinsi %s", a.Province)
		} else if err != nil {
			return nil, err
		}
		fee = rules.ShippingFee(base, perKg, q.WeightGram)
	}

	var applied *rules.Voucher
	if voucher != nil {
		after := q.ItemsSubtotal - rules.MemberDiscount(q.ItemsSubtotal, tier)
		if err := voucher.eligible(ctx, tx, customerID, tier.ID, after, now); err != nil {
			return nil, err
		}
		if voucher.Type == rules.VoucherShipping && rules.FreeShipping(after, st.FreeShippingThreshold, tier) {
			return nil, invalid("ongkir sudah gratis, voucher ongkir tidak perlu dipakai")
		}
		applied = &rules.Voucher{Type: voucher.Type, Value: voucher.Value, MaxDiscount: voucher.MaxDiscount}
		q.VoucherID = &voucher.ID
	}
	q.Totals = rules.Calculate(q.ItemsSubtotal, tier, applied, fee, st.FreeShippingThreshold)
	return q, nil
}

type voucherRow struct {
	ID, Type         string
	Value            int64
	MaxDiscount      *int64
	MinSpend         int64
	Quota            *int
	PerCustomerLimit int
	Audience         string
	TierID           *string
	Starts, Ends     time.Time
	Active           bool
}

func lockVoucher(ctx context.Context, tx pgx.Tx, code string) (*voucherRow, error) {
	v := &voucherRow{}
	err := tx.QueryRow(ctx, `SELECT id, discount_type, value, max_discount, min_spend, quota, per_customer_limit, audience, tier_id, starts_at, ends_at, is_active
		FROM vouchers WHERE code=$1 FOR UPDATE`, code).Scan(&v.ID, &v.Type, &v.Value, &v.MaxDiscount, &v.MinSpend, &v.Quota, &v.PerCustomerLimit, &v.Audience, &v.TierID, &v.Starts, &v.Ends, &v.Active)
	if err == pgx.ErrNoRows {
		return nil, invalid("kode voucher tidak dikenal")
	}
	return v, err
}

// eligible memeriksa syarat voucher. Pemakaian pada pesanan batal tidak mengurangi kuota.
func (v *voucherRow) eligible(ctx context.Context, q querier, customerID, tierID string, base int64, now time.Time) error {
	switch {
	case !v.Active || now.Before(v.Starts) || now.After(v.Ends):
		return invalid("voucher tidak berlaku saat ini")
	case base < v.MinSpend:
		return invalid("minimal belanja voucher Rp%d", v.MinSpend)
	case v.Audience == "tier" && (v.TierID == nil || *v.TierID != tierID):
		return invalid("voucher khusus level member tertentu")
	}
	var used, mine, orders int
	if err := q.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE r.customer_id=$2),
			(SELECT count(*) FROM orders WHERE customer_id=$2)
		FROM voucher_redemptions r JOIN orders o ON o.id=r.order_id AND o.status<>'cancelled' WHERE r.voucher_id=$1`, v.ID, customerID).Scan(&used, &mine, &orders); err != nil {
		return err
	}
	switch {
	case v.Quota != nil && used >= *v.Quota:
		return invalid("kuota voucher sudah habis")
	case mine >= v.PerCustomerLimit:
		return invalid("batas pemakaian voucher sudah tercapai")
	case v.Audience == "first_order" && orders > 0:
		return invalid("voucher hanya untuk pembelian pertama")
	}
	return nil
}

func randomDigits(n int64) int64 {
	v, err := rand.Int(rand.Reader, big.NewInt(n))
	if err != nil {
		panic(err)
	}
	return v.Int64()
}

// placeOrder: hitung ulang, simpan pesanan, tahan stok, buat percobaan bayar. Satu transaksi.
func (s *Server) placeOrder(ctx context.Context, tx pgx.Tx, customerID string, in checkoutInput) (string, error) {
	now := s.now()
	st, err := loadSettings(ctx, tx)
	if err != nil {
		return "", err
	}
	if st.MaintenanceMode {
		return "", fail(503, "maintenance", "toko sedang ditutup sementara")
	}
	if in.PaymentMethod, err = paymentMethodFor(in.PaymentMethod, in.PaymentChannel); err != nil {
		return "", err
	}
	var open bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM payment_methods WHERE code::text=$1 AND is_active)`, in.PaymentMethod).Scan(&open); err != nil {
		return "", err
	}
	if !open {
		return "", invalid("metode pembayaran tidak tersedia")
	}
	if in.CustomerNote != nil && len(*in.CustomerNote) > 1000 {
		return "", invalid("customerNote terlalu panjang")
	}
	q, err := s.price(ctx, tx, customerID, in, now, st)
	if err != nil {
		return "", err
	}

	var number string
	for {
		number = fmt.Sprintf("LMA-%s-%06d", now.Format("20060102"), randomDigits(1_000_000))
		var taken bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM orders WHERE order_number=$1)`, number).Scan(&taken); err != nil {
			return "", err
		}
		if !taken {
			break
		}
	}
	address, err := json.Marshal(q.address)
	if err != nil {
		return "", err
	}
	id, expires := newID(), now.Add(time.Duration(st.PaymentDeadlineHours)*time.Hour)
	if _, err := tx.Exec(ctx, `INSERT INTO orders (id,order_number,customer_id,items_subtotal,voucher_id,voucher_discount,member_discount,shipping_fee,shipping_discount,grand_total,
		shipping_address,customer_note,placed_at,payment_expires_at,created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$13)`,
		id, number, customerID, q.ItemsSubtotal, q.VoucherID, q.VoucherDiscount, q.MemberDiscount, q.ShippingFee, q.ShippingDiscount, q.GrandTotal,
		string(address), in.CustomerNote, now, expires); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO order_checkouts (order_id,shipping_method_id,weight_gram) VALUES ($1,$2,$3)`, id, in.ShippingMethodID, q.WeightGram); err != nil {
		return "", err
	}
	for _, l := range q.Items {
		if _, err := tx.Exec(ctx, `INSERT INTO order_items (id,order_id,variant_id,product_id,product_name,sku,size,color,unit_price,discount_percent,final_unit_price,quantity,line_total,created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
			newID(), id, l.VariantID, l.ProductID, l.ProductName, l.SKU, l.Size, l.Color, l.UnitPrice, l.DiscountPercent, l.FinalUnitPrice, l.Quantity, l.LineTotal, now); err != nil {
			return "", err
		}
		if err := s.moveStock(ctx, tx, movement{variantID: l.VariantID, kind: "reservation", reserved: l.Quantity, orderID: id, reason: number}); err != nil {
			return "", err
		}
	}
	if q.VoucherID != nil {
		amount := q.VoucherDiscount
		if amount == 0 {
			amount = q.ShippingDiscount
		}
		if _, err := tx.Exec(ctx, `INSERT INTO voucher_redemptions (id,voucher_id,customer_id,order_id,amount,created_at) VALUES ($1,$2,$3,$4,$5,$6)`,
			newID(), *q.VoucherID, customerID, id, amount, now); err != nil {
			return "", err
		}
	}
	paymentID, err := s.newPayment(ctx, tx, id, in.PaymentMethod, q.GrandTotal, expires)
	if err != nil {
		return "", err
	}
	// Total nol tidak perlu menunggu penyedia pembayaran.
	if q.GrandTotal == 0 {
		return id, s.markPaid(ctx, tx, id, paymentID)
	}
	return id, nil
}

// newPayment membuat percobaan bayar. provider_reference = nomor pesanan + akhiran unik (maks. 50 karakter,
// dipakai sebagai order_id Midtrans yang hanya boleh dipakai sekali).
func (s *Server) newPayment(ctx context.Context, tx pgx.Tx, orderID, method string, amount int64, expires time.Time) (string, error) {
	id := newID()
	_, err := tx.Exec(ctx, `INSERT INTO payments (id,order_id,method,provider,provider_reference,amount,expires_at,created_at)
		SELECT $1,o.id,$3,$4,o.order_number || '-' || $5,$6,$7,$8 FROM orders o WHERE o.id=$2`,
		id, orderID, method, s.provider(), strings.ToUpper(id[len(id)-12:]), amount, expires, s.now())
	return id, err
}
