package api

// Perpindahan status pesanan dan efeknya; lihat docs/order-lifecycle.md.
// Semua fungsi dipanggil di dalam transaksi setelah baris pesanan dikunci (lockOrder).

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"lumora/internal/rules"
)

type order struct {
	ID, Number, CustomerID, Status string
	Subtotal, VoucherDiscount      int64
	MemberDiscount, ShippingFee    int64
	GrandTotal                     int64
	PlacedAt                       time.Time
	PaymentExpiresAt               *time.Time
}

const orderCols = `id, order_number, customer_id, status, items_subtotal, voucher_discount, member_discount, shipping_fee, grand_total, placed_at, payment_expires_at`

func lockOrder(ctx context.Context, tx pgx.Tx, id string) (*order, error) {
	rows, err := tx.Query(ctx, `SELECT `+orderCols+` FROM orders WHERE id=$1 FOR UPDATE`, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectExactlyOneRow(rows, pgx.RowToAddrOfStructByPos[order])
}

func (o *order) want(status ...string) error {
	for _, st := range status {
		if o.Status == st {
			return nil
		}
	}
	return conflict("tidak bisa dilakukan pada pesanan berstatus %s", o.Status)
}

type movement struct {
	variantID, kind  string
	onHand, reserved int
	orderID, reason  string
	actorID          string
}

// moveStock menulis buku besar dan memperbarui cache stok sekaligus.
func (s *Server) moveStock(ctx context.Context, tx pgx.Tx, m movement) error {
	tag, err := tx.Exec(ctx, `UPDATE product_variants SET stock_on_hand=stock_on_hand+$2, stock_reserved=stock_reserved+$3
		WHERE id=$1 AND stock_on_hand+$2 >= 0 AND stock_reserved+$3 >= 0 AND stock_reserved+$3 <= stock_on_hand+$2`, m.variantID, m.onHand, m.reserved)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return conflict("stok tidak mencukupi")
	}
	_, err = tx.Exec(ctx, `INSERT INTO stock_movements (id,variant_id,type,on_hand_delta,reserved_delta,order_id,reason,actor_id,created_at)
		VALUES ($1,$2,$3,$4,$5,nullif($6,'')::uuid,nullif($7,''),nullif($8,'')::uuid,$9)`,
		newID(), m.variantID, m.kind, m.onHand, m.reserved, m.orderID, m.reason, m.actorID, s.now())
	return err
}

// moveItems mencatat gerakan stok untuk semua barang pesanan; onHand dan reserved adalah pengali quantity.
func (s *Server) moveItems(ctx context.Context, tx pgx.Tx, o *order, kind string, onHand, reserved int, actorID string) error {
	rows, err := tx.Query(ctx, `SELECT variant_id, sum(quantity)::int FROM order_items WHERE order_id=$1 GROUP BY variant_id ORDER BY variant_id`, o.ID)
	if err != nil {
		return err
	}
	type line struct {
		Variant  string
		Quantity int
	}
	lines, err := pgx.CollectRows(rows, pgx.RowToStructByPos[line])
	if err != nil {
		return err
	}
	for _, l := range lines {
		if err := s.moveStock(ctx, tx, movement{l.Variant, kind, onHand * l.Quantity, reserved * l.Quantity, o.ID, o.Number, actorID}); err != nil {
			return err
		}
	}
	return nil
}

// markPaid: pending_payment -> packed.
func (s *Server) markPaid(ctx context.Context, tx pgx.Tx, orderID, paymentID string) error {
	o, err := lockOrder(ctx, tx, orderID)
	if err != nil {
		return err
	}
	if err := o.want("pending_payment"); err != nil {
		return err
	}
	now := s.now()
	if _, err := tx.Exec(ctx, `UPDATE payments SET status='paid', paid_at=$2 WHERE id=$1`, paymentID, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE payments SET status='failed' WHERE order_id=$1 AND id<>$2 AND status='pending'`, orderID, paymentID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE orders SET status='packed' WHERE id=$1`, orderID); err != nil {
		return err
	}
	if err := s.moveItems(ctx, tx, o, "sale", -1, -1, ""); err != nil {
		return err
	}

	var method string
	var weight int
	err = tx.QueryRow(ctx, `SELECT shipping_method_id, weight_gram FROM order_checkouts WHERE order_id=$1`, orderID).Scan(&method, &weight)
	if err == pgx.ErrNoRows {
		// Pesanan dari data contoh tidak punya order_checkouts: cari layanan yang tarifnya cocok.
		method, weight, err = guessShipping(ctx, tx, o)
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO shipments (id,order_id,method_id,fee,weight_gram,created_at) VALUES ($1,$2,$3,$4,$5,$6)`, newID(), orderID, method, o.ShippingFee, weight, now); err != nil {
		return err
	}
	return s.notifyOrder(ctx, tx, orderID, "Pembayaran diterima", "Pesanan {no} sedang dikemas.")
}

func guessShipping(ctx context.Context, tx pgx.Tx, o *order) (string, int, error) {
	var weight int
	var province string
	if err := tx.QueryRow(ctx, `SELECT (SELECT sum(p.weight_gram*i.quantity)::int FROM order_items i JOIN products p ON p.id=i.product_id WHERE i.order_id=o.id),
		o.shipping_address->>'province' FROM orders o WHERE o.id=$1`, o.ID).Scan(&weight, &province); err != nil {
		return "", 0, err
	}
	rows, err := tx.Query(ctx, `SELECT r.method_id, r.base_fee, r.per_kg_fee FROM shipping_rates r JOIN shipping_zones z ON z.id=r.zone_id
		WHERE $1 = ANY(z.provinces) ORDER BY r.method_id`, province)
	if err != nil {
		return "", 0, err
	}
	type rate struct {
		Method      string
		Base, PerKg int64
	}
	rates, err := pgx.CollectRows(rows, pgx.RowToStructByPos[rate])
	if err != nil {
		return "", 0, err
	}
	if len(rates) == 0 {
		return "", 0, conflict("tidak ada tarif kirim ke %s", province)
	}
	for _, r := range rates {
		if rules.ShippingFee(r.Base, r.PerKg, weight) == o.ShippingFee {
			return r.Method, weight, nil
		}
	}
	return rates[0].Method, weight, nil
}

// cancel: pending_payment -> cancelled (stok dilepas) atau packed -> cancelled (refund penuh).
func (s *Server) cancel(ctx context.Context, tx pgx.Tx, o *order, reason, actorID string) error {
	if err := o.want("pending_payment", "packed"); err != nil {
		return err
	}
	now := s.now()
	if o.Status == "pending_payment" {
		if _, err := tx.Exec(ctx, `UPDATE payments SET status='expired' WHERE order_id=$1 AND status IN ('pending','failed')`, o.ID); err != nil {
			return err
		}
		if err := s.moveItems(ctx, tx, o, "release", 0, -1, actorID); err != nil {
			return err
		}
	} else {
		var paymentID string
		var amount int64
		if err := tx.QueryRow(ctx, `UPDATE payments SET status='refunded' WHERE order_id=$1 AND status='paid' RETURNING id, amount`, o.ID).Scan(&paymentID, &amount); err != nil {
			return err
		}
		if amount > 0 {
			if err := s.newRefund(ctx, tx, o.ID, paymentID, nil, amount, "original_payment", "requested", ""); err != nil {
				return err
			}
		}
		if err := s.moveItems(ctx, tx, o, "return", 1, 0, actorID); err != nil {
			return err
		}
		// Pesanan batal tidak punya pengiriman.
		if _, err := tx.Exec(ctx, `DELETE FROM shipments WHERE order_id=$1 AND status='pending'`, o.ID); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `UPDATE orders SET status='cancelled', cancelled_at=$2, cancel_reason=$3 WHERE id=$1`, o.ID, now, reason)
	return err
}

func (s *Server) newRefund(ctx context.Context, tx pgx.Tx, orderID, paymentID string, returnID *string, amount int64, destination, status, actorID string) error {
	now := s.now()
	var processed *time.Time
	if status == "paid" {
		processed = &now
	}
	_, err := tx.Exec(ctx, `INSERT INTO refunds (id,order_id,payment_id,return_request_id,amount,destination,status,processed_at,processed_by_id,created_at)
		VALUES ($1,$2,nullif($3,'')::uuid,$4,$5,$6,$7,$8,nullif($9,'')::uuid,$10)`,
		newID(), orderID, paymentID, returnID, amount, destination, status, processed, actorID, now)
	return err
}

// ship: packed -> shipped.
func (s *Server) ship(ctx context.Context, tx pgx.Tx, o *order, tracking string) error {
	if err := o.want("packed"); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE shipments SET status='shipped', tracking_number=$2, shipped_at=$3 WHERE order_id=$1`, o.ID, tracking, s.now())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return conflict("pesanan belum punya data pengiriman")
	}
	if _, err := tx.Exec(ctx, `UPDATE orders SET status='shipped' WHERE id=$1`, o.ID); err != nil {
		return err
	}
	return s.notifyOrder(ctx, tx, o.ID, "Pesanan dikirim", "Pesanan {no} dalam perjalanan. Resi: "+tracking)
}

func (s *Server) deliver(ctx context.Context, tx pgx.Tx, o *order) error {
	if err := o.want("shipped"); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE shipments SET status='delivered', delivered_at=coalesce(delivered_at,$2) WHERE order_id=$1`, o.ID, s.now())
	return err
}

// complete: shipped -> completed.
func (s *Server) complete(ctx context.Context, tx pgx.Tx, o *order) error {
	if err := s.deliver(ctx, tx, o); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE orders SET status='completed', completed_at=$2 WHERE id=$1`, o.ID, s.now()); err != nil {
		return err
	}
	return s.refreshTier(ctx, tx, o.CustomerID)
}

// tierSQL menghitung ulang customers.tier_id dari belanja 12 bulan; $1 = sekarang, $2 = pelanggan (NULL untuk semua).
const tierSQL = `UPDATE customers c SET tier_id = x.tier_id FROM (
	SELECT c2.id, (SELECT t.id FROM member_tiers t WHERE t.min_spend <= coalesce((SELECT sum(o.items_subtotal) FROM orders o
		WHERE o.customer_id=c2.id AND o.status='completed' AND o.placed_at <= $1 AND o.placed_at > $1::timestamptz - interval '365 days'),0)
		ORDER BY t.min_spend DESC LIMIT 1) AS tier_id
	FROM customers c2 WHERE $2::uuid IS NULL OR c2.id=$2::uuid) x
	WHERE c.id=x.id AND x.tier_id IS NOT NULL AND c.tier_id IS DISTINCT FROM x.tier_id`

func (s *Server) refreshTier(ctx context.Context, q querier, customerID string) error {
	_, err := q.Exec(ctx, tierSQL, s.now(), customerID)
	return err
}

// requestReturn: completed -> return_requested.
func (s *Server) requestReturn(ctx context.Context, tx pgx.Tx, o *order, reason, resolution string) error {
	if err := o.want("completed"); err != nil {
		return err
	}
	st, err := loadSettings(ctx, tx)
	if err != nil {
		return err
	}
	var delivered *time.Time
	var discounted, requested bool
	if err := tx.QueryRow(ctx, `SELECT (SELECT delivered_at FROM shipments WHERE order_id=$1),
		EXISTS(SELECT 1 FROM order_items WHERE order_id=$1 AND discount_percent > 0),
		EXISTS(SELECT 1 FROM return_requests WHERE order_id=$1)`, o.ID).Scan(&delivered, &discounted, &requested); err != nil {
		return err
	}
	switch {
	case requested:
		return conflict("retur untuk pesanan ini sudah pernah diajukan")
	case delivered == nil || s.now().After(delivered.AddDate(0, 0, st.ReturnWindowDays)):
		return conflict("batas retur %d hari sejak diterima sudah lewat", st.ReturnWindowDays)
	case discounted:
		return conflict("barang yang dibeli dengan diskon tidak dapat diretur")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO return_requests (id,order_id,reason,resolution,created_at) VALUES ($1,$2,$3,$4,$5)`, newID(), o.ID, reason, resolution, s.now()); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE orders SET status='return_requested' WHERE id=$1`, o.ID)
	return err
}

// receiveReturn: barang retur yang disetujui sudah kembali; return_requested -> refunded.
func (s *Server) receiveReturn(ctx context.Context, tx pgx.Tx, o *order, returnID, resolution, actorID string) error {
	if err := o.want("return_requested"); err != nil {
		return err
	}
	// Pelanggan dikunci sebelum varian (urutan yang sama dengan checkout).
	if _, err := tx.Exec(ctx, `SELECT 1 FROM customers WHERE id=$1 FOR UPDATE`, o.CustomerID); err != nil {
		return err
	}
	if err := s.moveItems(ctx, tx, o, "return", 1, 0, actorID); err != nil {
		return err
	}
	var paymentID string
	if err := tx.QueryRow(ctx, `SELECT id FROM payments WHERE order_id=$1 AND status='paid' LIMIT 1`, o.ID).Scan(&paymentID); err != nil {
		return err
	}
	amount := o.Subtotal - o.VoucherDiscount - o.MemberDiscount
	status := "completed"
	switch {
	case amount <= 0:
	case resolution == "store_credit":
		st, err := loadSettings(ctx, tx)
		if err != nil {
			return err
		}
		now := s.now()
		if _, err := tx.Exec(ctx, `INSERT INTO store_credit_transactions (id,customer_id,amount,reason,order_id,expires_at,created_at) VALUES ($1,$2,$3,'return',$4,$5,$6)`,
			newID(), o.CustomerID, amount, o.ID, now.AddDate(0, st.StoreCreditValidMonths, 0), now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE customers SET store_credit_balance=store_credit_balance+$2 WHERE id=$1`, o.CustomerID, amount); err != nil {
			return err
		}
		if err := s.newRefund(ctx, tx, o.ID, paymentID, &returnID, amount, "store_credit", "paid", actorID); err != nil {
			return err
		}
	default:
		// Menunggu finance menandai refund dibayar.
		status = "received"
		if err := s.newRefund(ctx, tx, o.ID, paymentID, &returnID, amount, "original_payment", "requested", ""); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE return_requests SET status=$2 WHERE id=$1`, returnID, status); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE orders SET status='refunded' WHERE id=$1`, o.ID); err != nil {
		return err
	}
	message := "Barang retur pesanan {no} sudah kami terima. Refund sedang diproses."
	switch {
	case amount <= 0:
		message = "Barang retur pesanan {no} sudah kami terima."
	case resolution == "store_credit":
		message = "Kredit toko " + rupiah(amount) + " dari retur pesanan {no} sudah ditambahkan."
	}
	if err := s.notifyOrder(ctx, tx, o.ID, "Retur diterima", message); err != nil {
		return err
	}
	return s.refreshTier(ctx, tx, o.CustomerID)
}
