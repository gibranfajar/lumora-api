package api

// Penerimaan pembayaran (dipakai simulator dan Midtrans) serta integrasi Midtrans.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"lumora/internal/midtrans"
)

const (
	providerSandbox  = "sandbox"
	providerMidtrans = "midtrans"
)

func (s *Server) provider() string {
	if s.cfg.Midtrans != nil {
		return providerMidtrans
	}
	return providerSandbox
}

// enabledPayments memetakan metode kontrak ke kode Snap.
var enabledPayments = map[string][]string{
	"card":            {"credit_card"},
	"virtual_account": {"bca_va", "bni_va", "bri_va", "permata_va", "echannel", "cimb_va", "other_va"},
	// GoPay di layar desktop tampil sebagai kode QRIS.
	"qris":    {"other_qris", "gopay"},
	"ewallet": {"gopay", "shopeepay", "dana", "ovo"},
}

var (
	errGateway = fail(http.StatusBadGateway, "payment_gateway", "pembayaran belum bisa dibuat, coba lagi")
	errChannel = fail(http.StatusUnprocessableEntity, "payment_channel_unavailable", "metode pembayaran ini sedang tidak bisa dipakai, pilih metode lain")
)

// paymentMethodFor menentukan metode kontrak. Kontrak tidak punya metode "gerai",
// jadi gerai dicatat sebagai virtual_account: sama-sama bayar dengan kode dan refund-nya manual.
func paymentMethodFor(method, channel string) (string, error) {
	if channel == "" {
		return method, nil
	}
	c, ok := midtrans.ChannelByCode(channel)
	if !ok {
		return "", invalid("paymentChannel tidak dikenal")
	}
	want := "virtual_account"
	if c.Type == midtrans.TypeQRIS {
		want = "qris"
	}
	if method != "" && method != want {
		return "", invalid("paymentChannel %s tidak cocok dengan paymentMethod %s", channel, method)
	}
	return want, nil
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// gatewayTransaction menyusun permintaan Snap atau Core API dari pesanan. Jumlah item_details = grandTotal.
func (s *Server) gatewayTransaction(ctx context.Context, paymentID string) (midtrans.Transaction, error) {
	var t midtrans.Transaction
	var orderID, method string
	var expires time.Time
	var voucher, member, fee, discount int64
	var address []byte
	err := s.db.QueryRow(ctx, `SELECT p.provider_reference, p.method, p.amount, p.expires_at, o.id, o.voucher_discount, o.member_discount, o.shipping_fee, o.shipping_discount,
			o.shipping_address, c.first_name, c.last_name, c.email, c.phone
		FROM payments p JOIN orders o ON o.id=p.order_id JOIN customers c ON c.id=o.customer_id WHERE p.id=$1`, paymentID).Scan(
		&t.OrderID, &method, &t.Amount, &expires, &orderID, &voucher, &member, &fee, &discount, &address,
		&t.Customer.FirstName, &t.Customer.LastName, &t.Customer.Email, &t.Customer.Phone)
	if err != nil {
		return t, err
	}
	var a shippingAddress
	if err := json.Unmarshal(address, &a); err != nil {
		return t, err
	}
	t.Customer.FirstName, t.Customer.LastName = clip(t.Customer.FirstName, 30), clip(t.Customer.LastName, 30)
	t.Customer.ShippingAddress = &midtrans.Address{FirstName: clip(a.RecipientName, 30), Phone: a.Phone, Address: clip(a.Street+", "+a.District, 200),
		City: clip(a.City, 100), PostalCode: a.PostalCode, CountryCode: "IDN"}

	rows, err := s.db.Query(ctx, `SELECT sku, product_name || ' (' || size || ')', final_unit_price, quantity FROM order_items WHERE order_id=$1 ORDER BY id`, orderID)
	if err != nil {
		return t, err
	}
	t.Items, err = pgx.CollectRows(rows, pgx.RowToStructByPos[midtrans.Item])
	if err != nil {
		return t, err
	}
	for i := range t.Items {
		t.Items[i].ID, t.Items[i].Name = clip(t.Items[i].ID, 50), clip(t.Items[i].Name, 50)
	}
	for _, line := range []midtrans.Item{
		{ID: "SHIPPING", Name: "Ongkos kirim", Price: fee},
		{ID: "SHIPPING-DISC", Name: "Potongan ongkir", Price: -discount},
		{ID: "MEMBER-DISC", Name: "Diskon member", Price: -member},
		{ID: "VOUCHER", Name: "Voucher", Price: -voucher},
	} {
		if line.Price != 0 {
			line.Quantity = 1
			t.Items = append(t.Items, line)
		}
	}
	t.EnabledPayments = enabledPayments[method]
	t.Start = s.now()
	t.ExpiryMinutes = int(expires.Sub(t.Start) / time.Minute)
	if t.ExpiryMinutes < 1 {
		return t, conflict("batas pembayaran sudah lewat")
	}
	return t, nil
}

// openPayment membuat halaman bayar (channel kosong) atau charge Core API untuk percobaan pending
// terakhir yang belum punya. Dipanggil setelah transaksi database selesai agar tidak ada baris
// terkunci selama memanggil Midtrans.
func (s *Server) openPayment(ctx context.Context, orderID, channel string) error {
	if s.cfg.Midtrans == nil {
		return nil
	}
	var paymentID string
	err := s.db.QueryRow(ctx, `SELECT p.id FROM payments p WHERE p.order_id=$1 AND p.status='pending' AND p.provider=$2
		AND NOT EXISTS(SELECT 1 FROM midtrans_transactions m WHERE m.payment_id=p.id) ORDER BY p.created_at DESC LIMIT 1`, orderID, providerMidtrans).Scan(&paymentID)
	if err == pgx.ErrNoRows {
		return nil
	} else if err != nil {
		return err
	}
	t, err := s.gatewayTransaction(ctx, paymentID)
	if err != nil {
		return err
	}
	if channel == "" {
		pg, err := s.cfg.Midtrans.CreateTransaction(ctx, t)
		if err != nil {
			slog.Error("gagal membuat transaksi Snap", "reference", t.OrderID, "err", err)
			return errGateway
		}
		_, err = s.db.Exec(ctx, `INSERT INTO midtrans_transactions (payment_id,snap_token,redirect_url) VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`, paymentID, pg.Token, pg.RedirectURL)
		return err
	}
	instruction, err := s.cfg.Midtrans.Charge(ctx, t, channel)
	if err != nil {
		slog.Error("charge Midtrans gagal", "reference", t.OrderID, "channel", channel, "err", err)
		var rejected *midtrans.Error
		if errors.As(err, &rejected) {
			return errChannel
		}
		return errGateway
	}
	b, err := json.Marshal(instruction)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO midtrans_transactions (payment_id,channel,instruction) VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`, paymentID, channel, string(b))
	return err
}

// receivePayment: uang untuk satu percobaan bayar sudah diterima. Idempoten.
// Pesanan sudah dikunci oleh pemanggil.
func (s *Server) receivePayment(ctx context.Context, tx pgx.Tx, o *order, paymentID string, received int64) error {
	var status string
	var amount int64
	if err := tx.QueryRow(ctx, `SELECT status, amount FROM payments WHERE id=$1 FOR UPDATE`, paymentID).Scan(&status, &amount); err != nil {
		return err
	}
	if status != "pending" && status != "failed" && status != "expired" {
		return nil // sudah diproses
	}
	if received != amount {
		return invalid("jumlah pembayaran tidak cocok")
	}
	if o.Status == "pending_payment" {
		return s.markPaid(ctx, tx, o.ID, paymentID)
	}
	// Uang masuk setelah pesanan batal atau sudah dibayar lewat percobaan lain: kembalikan.
	slog.Warn("pembayaran terlambat atau ganda, refund dibuat", "order", o.Number)
	if _, err := tx.Exec(ctx, `UPDATE payments SET status='refunded', paid_at=$2 WHERE id=$1`, paymentID, s.now()); err != nil {
		return err
	}
	return s.newRefund(ctx, tx, o.ID, paymentID, nil, amount, "original_payment", "requested", "")
}

// failPayment menutup percobaan yang masih pending. Pesanan tetap bisa dibayar ulang sampai batas waktu.
// Bila percobaan sudah paid (pembalikan oleh bank, mis. settlement lalu deny), pesanan dibatalkan tanpa refund.
func (s *Server) failPayment(ctx context.Context, tx pgx.Tx, o *order, paymentID, to string) error {
	var status string
	if err := tx.QueryRow(ctx, `SELECT status FROM payments WHERE id=$1 FOR UPDATE`, paymentID).Scan(&status); err != nil {
		return err
	}
	if status != "paid" {
		_, err := tx.Exec(ctx, `UPDATE payments SET status=$2 WHERE id=$1 AND status='pending'`, paymentID, to)
		return err
	}
	slog.Error("pembayaran dibalik oleh penyedia", "order", o.Number, "statusPesanan", o.Status)
	if o.Status != "packed" {
		return audit(ctx, tx, "", "payment_reversed", "orders", o.ID, "PERIKSA: pembayaran dibalik setelah pesanan "+o.Status+" "+o.Number, nil)
	}
	if _, err := tx.Exec(ctx, `UPDATE payments SET status='failed' WHERE id=$1`, paymentID); err != nil {
		return err
	}
	if err := s.moveItems(ctx, tx, o, "return", 1, 0, ""); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM shipments WHERE order_id=$1 AND status='pending'`, o.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE orders SET status='cancelled', cancelled_at=$2, cancel_reason='Pembayaran dibatalkan oleh penyedia' WHERE id=$1`, o.ID, s.now()); err != nil {
		return err
	}
	if err := s.notifyOrder(ctx, tx, o.ID, "Pesanan dibatalkan", "Pembayaran pesanan {no} dibatalkan oleh penyedia pembayaran."); err != nil {
		return err
	}
	return audit(ctx, tx, "", "payment_reversed", "orders", o.ID, "Pesanan dibatalkan karena pembayaran dibalik "+o.Number, nil)
}

// completeRefund menandai refund ke metode asal selesai.
func (s *Server) completeRefund(ctx context.Context, tx pgx.Tx, refundID, status, actorID string) error {
	var returnID, paymentID *string
	var orderID string
	var amount int64
	err := tx.QueryRow(ctx, `UPDATE refunds SET status=$2, processed_at=$3, processed_by_id=nullif($4,'')::uuid
		WHERE id=$1 AND status<>'paid' AND destination='original_payment' RETURNING return_request_id, payment_id, order_id, amount`, refundID, status, s.now(), actorID).Scan(&returnID, &paymentID, &orderID, &amount)
	if err == pgx.ErrNoRows {
		return conflict("refund sudah diproses")
	} else if err != nil || status != "paid" {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE payments SET status='refunded' WHERE id=$1`, paymentID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE return_requests SET status='completed' WHERE id=$1`, returnID); err != nil {
		return err
	}
	return s.notifyOrder(ctx, tx, orderID, "Refund dikirim", "Refund "+rupiah(amount)+" untuk pesanan {no} sudah dikirim.")
}

// applyStatus menerapkan status resmi dari Midtrans ke percobaan bayar dan pesanannya.
func (s *Server) applyStatus(ctx context.Context, st midtrans.Status) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		var paymentID, orderID string
		if err := tx.QueryRow(ctx, `SELECT id, order_id FROM payments WHERE provider_reference=$1 AND provider=$2`, st.OrderID, providerMidtrans).Scan(&paymentID, &orderID); err != nil {
			return err
		}
		o, err := lockOrder(ctx, tx, orderID)
		if err != nil {
			return err
		}
		switch st.Outcome() {
		case midtrans.Paid:
			amount, err := st.Amount()
			if err != nil {
				return err
			}
			return s.receivePayment(ctx, tx, o, paymentID, amount)
		case midtrans.Failed:
			return s.failPayment(ctx, tx, o, paymentID, "failed")
		case midtrans.Expired:
			return s.failPayment(ctx, tx, o, paymentID, "expired")
		case midtrans.Refunded:
			// refund_key yang kita kirim = id baris refunds. Refund dari dashboard tidak punya pasangan.
			for _, r := range st.Refunds {
				var id string
				err := tx.QueryRow(ctx, `SELECT id FROM refunds WHERE id::text=$1 AND payment_id=$2 AND status<>'paid'`, r.Key, paymentID).Scan(&id)
				if err == pgx.ErrNoRows {
					continue
				} else if err != nil {
					return err
				}
				if err := s.completeRefund(ctx, tx, id, "paid", ""); err != nil {
					return err
				}
			}
		case midtrans.Chargeback:
			slog.Error("chargeback dari Midtrans", "order", o.Number)
			return audit(ctx, tx, "", "chargeback", "orders", o.ID, "PERIKSA: chargeback "+o.Number, nil)
		}
		return nil
	})
}

// syncOrder menanyakan status semua percobaan Midtrans yang belum lunas pada satu pesanan.
func (s *Server) syncOrder(ctx context.Context, orderID string) error {
	if s.cfg.Midtrans == nil {
		return nil
	}
	rows, err := s.db.Query(ctx, `SELECT provider_reference FROM payments WHERE order_id=$1 AND provider=$2 AND status IN ('pending','failed','expired')`, orderID, providerMidtrans)
	if err != nil {
		return err
	}
	refs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, ref := range refs {
		st, err := s.cfg.Midtrans.Status(ctx, ref)
		if errors.Is(err, midtrans.ErrNotFound) {
			continue
		} else if err != nil {
			return err
		}
		if err := s.applyStatus(ctx, st); err != nil {
			return err
		}
	}
	return nil
}

// ReconcilePayments menutup celah notifikasi yang tidak sampai.
func (s *Server) ReconcilePayments(ctx context.Context) error {
	if s.cfg.Midtrans == nil {
		return nil
	}
	rows, err := s.db.Query(ctx, `SELECT DISTINCT o.id FROM orders o JOIN payments p ON p.order_id=o.id
		WHERE o.status='pending_payment' AND p.provider=$1`, providerMidtrans)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.syncOrder(ctx, id); err != nil {
			slog.Error("gagal cek status pembayaran", "order", id, "err", err)
		}
	}
	return nil
}

// CloseStalePayments menutup halaman bayar yang tidak boleh dipakai lagi (pesanan batal, sudah lunas,
// atau percobaan diganti). Upaya terbaik: bila uang tetap masuk, receivePayment membuat refund.
func (s *Server) CloseStalePayments(ctx context.Context) error {
	if s.cfg.Midtrans == nil {
		return nil
	}
	rows, err := s.db.Query(ctx, `SELECT m.payment_id, p.provider_reference FROM midtrans_transactions m
		JOIN payments p ON p.id=m.payment_id JOIN orders o ON o.id=p.order_id
		WHERE m.closed_at IS NULL AND p.status IN ('failed','expired') AND p.expires_at > $1
		AND (o.status <> 'pending_payment' OR EXISTS(SELECT 1 FROM payments n WHERE n.order_id=o.id AND n.created_at > p.created_at))`, s.now())
	if err != nil {
		return err
	}
	type stale struct{ ID, Reference string }
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[stale])
	if err != nil {
		return err
	}
	for _, p := range list {
		err := s.cfg.Midtrans.Expire(ctx, p.Reference)
		// Penolakan Midtrans (belum ada transaksi, atau status tidak bisa diubah) tidak perlu diulang.
		var rejected *midtrans.Error
		if err != nil && !errors.Is(err, midtrans.ErrNotFound) && !errors.As(err, &rejected) {
			slog.Warn("gagal menutup transaksi Midtrans", "reference", p.Reference, "err", err)
			continue
		}
		if _, err := s.db.Exec(ctx, `UPDATE midtrans_transactions SET closed_at=$2 WHERE payment_id=$1`, p.ID, s.now()); err != nil {
			return err
		}
	}
	return nil
}

// midtransNotification menerima HTTP notification. Tanda tangan diperiksa, lalu statusnya
// dikonfirmasi ke Get Status; isi notifikasi sendiri tidak dipercaya untuk mengubah pesanan.
func (s *Server) midtransNotification(w http.ResponseWriter, r *http.Request) error {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return badRequest("body terlalu besar")
	}
	var n midtrans.Status
	if err := json.Unmarshal(body, &n); err != nil {
		return badRequest("body JSON tidak valid")
	}
	if !s.cfg.Midtrans.VerifySignature(n) {
		return fail(401, "invalid_signature", "tanda tangan tidak valid")
	}
	ctx := r.Context()
	st, err := s.cfg.Midtrans.Status(ctx, n.OrderID)
	if err == nil {
		err = s.applyStatus(ctx, st)
	}
	switch {
	case errors.Is(err, midtrans.ErrNotFound), errors.Is(err, pgx.ErrNoRows):
		// Mis. tombol uji notifikasi di dashboard.
		slog.Warn("notifikasi untuk transaksi yang tidak dikenal diabaikan", "reference", n.OrderID)
	case err != nil:
		if e := mapError(err); e != nil {
			return e
		}
		slog.Error("notifikasi Midtrans gagal diproses", "reference", n.OrderID, "err", err)
		return fail(503, "unavailable", "coba lagi nanti") // Midtrans mengirim ulang
	}
	return reply(w, 200, map[string]bool{"received": true})
}

// gatewayRefund mengembalikan dana lewat Midtrans. Hanya kartu, QRIS, dan e-wallet;
// virtual account harus ditransfer manual lalu ditandai lewat /process.
func (s *Server) gatewayRefund(ctx context.Context, tx pgx.Tx, o *order, refundID, actorID string) error {
	var reference, method, provider, status, destination string
	var amount, paid int64
	err := tx.QueryRow(ctx, `SELECT p.provider_reference, p.method, p.provider, r.status, r.destination, r.amount, p.amount
		FROM refunds r JOIN payments p ON p.id=r.payment_id WHERE r.id=$1 FOR UPDATE OF r`, refundID).
		Scan(&reference, &method, &provider, &status, &destination, &amount, &paid)
	switch {
	case err != nil:
		return err
	case status == "paid" || destination != "original_payment":
		return conflict("refund sudah diproses")
	case provider != providerMidtrans:
		return conflict("pembayaran ini tidak lewat Midtrans, proses manual")
	case method == "virtual_account":
		return conflict("virtual account tidak bisa di-refund otomatis, transfer manual lalu tandai lewat /process")
	}
	st, err := s.cfg.Midtrans.Status(ctx, reference)
	if err == nil {
		if strings.EqualFold(st.TransactionStatus, "capture") && amount == paid {
			// Kartu yang belum settlement dibatalkan, bukan di-refund.
			err = s.cfg.Midtrans.Cancel(ctx, reference)
		} else {
			// refund_key = id refund: pengiriman ulang tidak mengembalikan dana dua kali.
			err = s.cfg.Midtrans.Refund(ctx, reference, refundID, amount, "Refund pesanan "+o.Number)
		}
	}
	var rejected *midtrans.Error
	if errors.As(err, &rejected) {
		return conflict("Midtrans menolak refund (%s): %s", rejected.Code, rejected.Message)
	}
	if err != nil {
		slog.Error("refund Midtrans gagal", "refund", refundID, "amount", strconv.FormatInt(amount, 10), "err", err)
		return fail(502, "payment_gateway", "Midtrans tidak bisa dihubungi, coba lagi")
	}
	return s.completeRefund(ctx, tx, refundID, "paid", actorID)
}
