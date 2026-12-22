package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// orderView mengembalikan pesanan beserta barang, pembayaran, pengiriman, retur, dan refund.
// forCustomer menyembunyikan catatan dan identitas staf.
func (s *Server) orderView(ctx context.Context, q querier, id string, forCustomer bool) (json.RawMessage, error) {
	var hideOrder, hideReturn, hideRefund []string
	if forCustomer {
		hideOrder, hideReturn, hideRefund = []string{"internalNote"}, []string{"decidedById", "note"}, []string{"processedById"}
	}
	t := s.tables
	return jsonRow(ctx, q, `SELECT `+t["orders"].object("o", hideOrder...)+` || jsonb_build_object(
		'paymentPage', (SELECT jsonb_build_object('token',m.snap_token,'redirectUrl',m.redirect_url) FROM midtrans_transactions m
			JOIN payments p ON p.id=m.payment_id WHERE p.order_id=o.id AND p.status='pending' AND o.status='pending_payment' AND m.channel IS NULL ORDER BY p.created_at DESC LIMIT 1),
		'paymentInstruction', (SELECT m.instruction || jsonb_build_object('amount',p.amount,'expiresAt',p.expires_at) FROM midtrans_transactions m
			JOIN payments p ON p.id=m.payment_id WHERE p.order_id=o.id AND p.status='pending' AND o.status='pending_payment' AND m.channel IS NOT NULL ORDER BY p.created_at DESC LIMIT 1),
		'items', coalesce((SELECT jsonb_agg(`+t["order_items"].object("i")+` ORDER BY i.id) FROM order_items i WHERE i.order_id=o.id),'[]'),
		'payments', coalesce((SELECT jsonb_agg(`+t["payments"].object("p")+` ORDER BY p.created_at, p.id) FROM payments p WHERE p.order_id=o.id),'[]'),
		'shipment', (SELECT `+t["shipments"].object("sh")+` FROM shipments sh WHERE sh.order_id=o.id),
		'returnRequests', coalesce((SELECT jsonb_agg(`+t["return_requests"].object("rr", hideReturn...)+` ORDER BY rr.created_at) FROM return_requests rr WHERE rr.order_id=o.id),'[]'),
		'refunds', coalesce((SELECT jsonb_agg(`+t["refunds"].object("rf", hideRefund...)+` ORDER BY rf.created_at) FROM refunds rf WHERE rf.order_id=o.id),'[]'))
		FROM orders o WHERE o.id=$1`, id)
}

// myOrder mengunci pesanan milik pelanggan, menjalankan fn, lalu mengembalikan tampilan terbaru.
func (s *Server) myOrder(w http.ResponseWriter, r *http.Request, customerID string, status int, fn func(pgx.Tx, *order) error) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	var out json.RawMessage
	err = s.tx(r.Context(), func(tx pgx.Tx) error {
		o, err := lockOrder(r.Context(), tx, id)
		if err != nil {
			return err
		}
		if o.CustomerID != customerID {
			return errNotFound
		}
		if err := fn(tx, o); err != nil {
			return err
		}
		out, err = s.orderView(r.Context(), tx, id, true)
		return err
	})
	if err != nil {
		return err
	}
	return reply(w, status, out)
}

// staffOrder sama seperti myOrder untuk staf, plus catatan audit.
func (s *Server) staffOrder(w http.ResponseWriter, r *http.Request, st staff, orderID, summary string, meta any, fn func(pgx.Tx, *order) error) error {
	var out json.RawMessage
	err := s.tx(r.Context(), func(tx pgx.Tx) error {
		o, err := lockOrder(r.Context(), tx, orderID)
		if err != nil {
			return err
		}
		if err := fn(tx, o); err != nil {
			return err
		}
		if err := audit(r.Context(), tx, st.ID, "update", "orders", o.ID, summary+" "+o.Number, meta); err != nil {
			return err
		}
		out, err = s.orderView(r.Context(), tx, o.ID, false)
		return err
	})
	if err != nil {
		return err
	}
	return reply(w, 200, out)
}

func (s *Server) orderRoutes() {
	s.customer("POST /v1/me/checkout/quote", func(w http.ResponseWriter, r *http.Request, cid string) error {
		var in checkoutInput
		if err := decode(w, r, &in); err != nil {
			return err
		}
		in.live = s.liveRates(r.Context(), cid, in)
		var q *quote
		err := s.tx(r.Context(), func(tx pgx.Tx) error {
			st, err := loadSettings(r.Context(), tx)
			if err != nil {
				return err
			}
			q, err = s.price(r.Context(), tx, cid, in, s.now(), st)
			return err
		})
		if err != nil {
			return err
		}
		return reply(w, 200, q)
	})

	s.customer("POST /v1/me/orders", func(w http.ResponseWriter, r *http.Request, cid string) error {
		var in checkoutInput
		if err := decode(w, r, &in); err != nil {
			return err
		}
		in.live = s.liveRates(r.Context(), cid, in)
		var id string
		if err := s.tx(r.Context(), func(tx pgx.Tx) error {
			var err error
			id, err = s.placeOrder(r.Context(), tx, cid, in)
			return err
		}); err != nil {
			return err
		}
		// Pesanan sudah tersimpan. Bila Midtrans gagal, paymentPage/paymentInstruction kosong dan klien
		// bisa meminta lagi lewat POST /v1/me/orders/{id}/payments.
		if err := s.openPayment(r.Context(), id, in.PaymentChannel); err != nil {
			slog.Error("halaman bayar belum dibuat", "order", id, "err", err)
		}
		out, err := s.orderView(r.Context(), s.db, id, true)
		if err != nil {
			return err
		}
		return reply(w, 201, out)
	})

	s.mine("orders", "orders", "t.placed_at DESC", "internalNote")
	s.customer("GET /v1/me/orders/{id}", func(w http.ResponseWriter, r *http.Request, cid string) error {
		id, err := pathID(r, "id")
		if err != nil {
			return err
		}
		var owner bool
		if err := s.db.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM orders WHERE id=$1 AND customer_id=$2)`, id, cid).Scan(&owner); err != nil {
			return err
		}
		if !owner {
			return errNotFound
		}
		out, err := s.orderView(r.Context(), s.db, id, true)
		if err != nil {
			return err
		}
		return reply(w, 200, out)
	})

	s.customer("POST /v1/me/orders/{id}/cancel", func(w http.ResponseWriter, r *http.Request, cid string) error {
		return s.myOrder(w, r, cid, 200, func(tx pgx.Tx, o *order) error {
			st, err := loadSettings(r.Context(), tx)
			if err != nil {
				return err
			}
			if s.now().After(o.PlacedAt.Add(time.Duration(st.CancelWindowHours) * time.Hour)) {
				return conflict("batas pembatalan %d jam sudah lewat", st.CancelWindowHours)
			}
			return s.cancel(r.Context(), tx, o, "Dibatalkan pembeli", "")
		})
	})

	// Mengembalikan halaman/instruksi bayar yang masih berlaku, atau membuat percobaan baru.
	s.customer("POST /v1/me/orders/{id}/payments", func(w http.ResponseWriter, r *http.Request, cid string) error {
		var in struct {
			PaymentMethod  string `json:"paymentMethod"`
			PaymentChannel string `json:"paymentChannel"`
		}
		if err := decode(w, r, &in); err != nil {
			return err
		}
		id, err := pathID(r, "id")
		if err != nil {
			return err
		}
		if in.PaymentMethod, err = paymentMethodFor(in.PaymentMethod, in.PaymentChannel); err != nil {
			return err
		}
		ctx := r.Context()
		err = s.tx(ctx, func(tx pgx.Tx) error {
			o, err := lockOrder(ctx, tx, id)
			if err != nil {
				return err
			}
			if o.CustomerID != cid {
				return errNotFound
			}
			if err := o.want("pending_payment"); err != nil {
				return err
			}
			if o.PaymentExpiresAt == nil || !s.now().Before(*o.PaymentExpiresAt) {
				return conflict("batas pembayaran sudah lewat")
			}
			var open, reusable bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM payment_methods WHERE code::text=$2 AND is_active),
				EXISTS(SELECT 1 FROM payments p JOIN midtrans_transactions m ON m.payment_id=p.id
					WHERE p.order_id=$1 AND p.status='pending' AND p.method::text=$2 AND p.provider=$3
					AND coalesce(m.channel,'')=$4)`, o.ID, in.PaymentMethod, s.provider(), in.PaymentChannel).Scan(&open, &reusable); err != nil {
				return err
			}
			if !open {
				return invalid("metode pembayaran tidak tersedia")
			}
			if reusable {
				return nil
			}
			if _, err := tx.Exec(ctx, `UPDATE payments SET status='failed' WHERE order_id=$1 AND status='pending'`, o.ID); err != nil {
				return err
			}
			_, err = s.newPayment(ctx, tx, o.ID, in.PaymentMethod, o.GrandTotal, *o.PaymentExpiresAt)
			return err
		})
		if err != nil {
			return err
		}
		if err := s.openPayment(ctx, id, in.PaymentChannel); err != nil {
			return err
		}
		out, err := s.orderView(ctx, s.db, id, true)
		if err != nil {
			return err
		}
		return reply(w, 201, out)
	})

	// Dipanggil klien setelah pembeli kembali dari halaman bayar, tanpa menunggu notifikasi.
	s.customer("POST /v1/me/orders/{id}/sync-payment", func(w http.ResponseWriter, r *http.Request, cid string) error {
		id, err := pathID(r, "id")
		if err != nil {
			return err
		}
		var owner bool
		if err := s.db.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM orders WHERE id=$1 AND customer_id=$2)`, id, cid).Scan(&owner); err != nil {
			return err
		}
		if !owner {
			return errNotFound
		}
		if !s.logins.allow("sync|"+id, s.now()) {
			return fail(429, "too_many_requests", "terlalu sering, coba lagi nanti")
		}
		if err := s.syncOrder(r.Context(), id); err != nil {
			slog.Error("gagal cek status pembayaran", "order", id, "err", err)
			return fail(502, "payment_gateway", "status pembayaran belum bisa dicek, coba lagi")
		}
		out, err := s.orderView(r.Context(), s.db, id, true)
		if err != nil {
			return err
		}
		return reply(w, 200, out)
	})

	s.customer("POST /v1/me/orders/{id}/confirm-received", func(w http.ResponseWriter, r *http.Request, cid string) error {
		return s.myOrder(w, r, cid, 200, func(tx pgx.Tx, o *order) error { return s.complete(r.Context(), tx, o) })
	})

	s.customer("POST /v1/me/orders/{id}/returns", func(w http.ResponseWriter, r *http.Request, cid string) error {
		var in struct {
			Reason     string `json:"reason"`
			Resolution string `json:"resolution"`
		}
		if err := decode(w, r, &in); err != nil {
			return err
		}
		if err := required(map[string]*string{"reason": &in.Reason, "resolution": &in.Resolution}); err != nil {
			return err
		}
		if !slices.Contains([]string{"refund", "store_credit", "exchange"}, in.Resolution) {
			return invalid("resolution harus refund, store_credit, atau exchange")
		}
		return s.myOrder(w, r, cid, 201, func(tx pgx.Tx, o *order) error {
			return s.requestReturn(r.Context(), tx, o, in.Reason, in.Resolution)
		})
	})

	// ───────── Staf ─────────

	s.staffOnly("GET /v1/staff/orders/{id}", func(w http.ResponseWriter, r *http.Request, _ staff) error {
		id, err := pathID(r, "id")
		if err != nil {
			return err
		}
		out, err := s.orderView(r.Context(), s.db, id, false)
		if err != nil {
			return err
		}
		return reply(w, 200, out)
	}, "orders.read")

	action := func(name, summary string, fn func(context.Context, pgx.Tx, *order, string) error) {
		s.staffOnly("POST /v1/staff/orders/{id}/"+name, func(w http.ResponseWriter, r *http.Request, st staff) error {
			id, err := pathID(r, "id")
			if err != nil {
				return err
			}
			return s.staffOrder(w, r, st, id, summary, nil, func(tx pgx.Tx, o *order) error { return fn(r.Context(), tx, o, st.ID) })
		}, "orders.write")
	}
	action("deliver", "Menandai diterima", func(ctx context.Context, tx pgx.Tx, o *order, _ string) error {
		if err := s.deliver(ctx, tx, o); err != nil {
			return err
		}
		return s.notifyOrder(ctx, tx, o.ID, "Pesanan sampai", "Pesanan {no} sudah sampai. Konfirmasi penerimaan di aplikasi.")
	})
	action("complete", "Menyelesaikan", func(ctx context.Context, tx pgx.Tx, o *order, _ string) error { return s.complete(ctx, tx, o) })

	s.staffOnly("POST /v1/staff/orders/{id}/ship", func(w http.ResponseWriter, r *http.Request, st staff) error {
		id, err := pathID(r, "id")
		if err != nil {
			return err
		}
		var in struct {
			TrackingNumber string `json:"trackingNumber"`
		}
		if err := decode(w, r, &in); err != nil {
			return err
		}
		if err := required(map[string]*string{"trackingNumber": &in.TrackingNumber}); err != nil {
			return err
		}
		return s.staffOrder(w, r, st, id, "Mengirim", in, func(tx pgx.Tx, o *order) error { return s.ship(r.Context(), tx, o, in.TrackingNumber) })
	}, "orders.write")

	s.staffOnly("POST /v1/staff/orders/{id}/cancel", func(w http.ResponseWriter, r *http.Request, st staff) error {
		id, err := pathID(r, "id")
		if err != nil {
			return err
		}
		var in struct {
			Reason string `json:"reason"`
		}
		if err := decode(w, r, &in); err != nil {
			return err
		}
		if err := required(map[string]*string{"reason": &in.Reason}); err != nil {
			return err
		}
		return s.staffOrder(w, r, st, id, "Membatalkan", in, func(tx pgx.Tx, o *order) error {
			if err := s.cancel(r.Context(), tx, o, in.Reason, st.ID); err != nil {
				return err
			}
			return s.notifyOrder(r.Context(), tx, o.ID, "Pesanan dibatalkan", "Pesanan {no} dibatalkan oleh toko.")
		})
	}, "orders.write")

	s.staffOnly("PUT /v1/staff/orders/{id}/note", func(w http.ResponseWriter, r *http.Request, st staff) error {
		id, err := pathID(r, "id")
		if err != nil {
			return err
		}
		var in struct {
			InternalNote string `json:"internalNote"`
		}
		if err := decode(w, r, &in); err != nil {
			return err
		}
		return s.staffOrder(w, r, st, id, "Mencatat", in, func(tx pgx.Tx, o *order) error {
			_, err := tx.Exec(r.Context(), `UPDATE orders SET internal_note=nullif($2,'') WHERE id=$1`, o.ID, strings.TrimSpace(in.InternalNote))
			return err
		})
	}, "orders.write")

	// returnAction mengunci pesanan retur lalu retur itu sendiri.
	returnAction := func(w http.ResponseWriter, r *http.Request, st staff, summary string, meta any, want string, fn func(pgx.Tx, *order, string, string) error) error {
		rid, err := pathID(r, "id")
		if err != nil {
			return err
		}
		var orderID string
		if err := s.db.QueryRow(r.Context(), `SELECT order_id FROM return_requests WHERE id=$1`, rid).Scan(&orderID); err != nil {
			return err
		}
		return s.staffOrder(w, r, st, orderID, summary, meta, func(tx pgx.Tx, o *order) error {
			var status, resolution string
			if err := tx.QueryRow(r.Context(), `SELECT status, resolution FROM return_requests WHERE id=$1 FOR UPDATE`, rid).Scan(&status, &resolution); err != nil {
				return err
			}
			if status != want {
				return conflict("retur berstatus %s", status)
			}
			return fn(tx, o, rid, resolution)
		})
	}

	s.staffOnly("POST /v1/staff/returns/{id}/decide", func(w http.ResponseWriter, r *http.Request, st staff) error {
		var in struct {
			Approve    bool    `json:"approve"`
			Resolution string  `json:"resolution"`
			Note       *string `json:"note"`
		}
		if err := decode(w, r, &in); err != nil {
			return err
		}
		return returnAction(w, r, st, "Memutus retur", in, "requested", func(tx pgx.Tx, o *order, rid, requested string) error {
			ctx, status := r.Context(), "rejected"
			resolution := requested
			if in.Approve {
				status = "approved"
				if in.Resolution != "" {
					resolution = in.Resolution
				}
				// Tukar barang belum dimodelkan di kontrak.
				if resolution != "refund" && resolution != "store_credit" {
					return invalid("pilih resolution refund atau store_credit")
				}
			} else if _, err := tx.Exec(ctx, `UPDATE orders SET status='completed' WHERE id=$1`, o.ID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE return_requests SET status=$2, resolution=$3, note=$4, decided_by_id=$5, decided_at=$6 WHERE id=$1`,
				rid, status, resolution, in.Note, st.ID, s.now())
			if err != nil {
				return err
			}
			if in.Approve {
				return s.notifyOrder(ctx, tx, o.ID, "Retur disetujui", "Pengajuan retur pesanan {no} disetujui. Silakan kirim barangnya.")
			}
			if err := s.refreshTier(ctx, tx, o.CustomerID); err != nil {
				return err
			}
			return s.notifyOrder(ctx, tx, o.ID, "Retur ditolak", "Pengajuan retur pesanan {no} belum bisa kami setujui.")
		})
	}, "returns.write")

	s.staffOnly("POST /v1/staff/returns/{id}/receive", func(w http.ResponseWriter, r *http.Request, st staff) error {
		return returnAction(w, r, st, "Menerima barang retur", nil, "approved", func(tx pgx.Tx, o *order, rid, resolution string) error {
			return s.receiveReturn(r.Context(), tx, o, rid, resolution, st.ID)
		})
	}, "returns.write")

	// Finance menandai refund ke metode asal sudah dibayar atau gagal.
	s.staffOnly("POST /v1/staff/refunds/{id}/process", func(w http.ResponseWriter, r *http.Request, st staff) error {
		rid, err := pathID(r, "id")
		if err != nil {
			return err
		}
		var in struct {
			Status string `json:"status"`
		}
		if err := decode(w, r, &in); err != nil {
			return err
		}
		if in.Status != "paid" && in.Status != "failed" {
			return invalid("status harus paid atau failed")
		}
		var orderID string
		if err := s.db.QueryRow(r.Context(), `SELECT order_id FROM refunds WHERE id=$1`, rid).Scan(&orderID); err != nil {
			return err
		}
		return s.staffOrder(w, r, st, orderID, "Memproses refund", in, func(tx pgx.Tx, o *order) error {
			return s.completeRefund(r.Context(), tx, rid, in.Status, st.ID)
		})
	}, "returns.write")

	if s.cfg.Midtrans == nil {
		return
	}
	// Refund otomatis lewat Midtrans (kartu, QRIS, e-wallet).
	s.staffOnly("POST /v1/staff/refunds/{id}/gateway", func(w http.ResponseWriter, r *http.Request, st staff) error {
		rid, err := pathID(r, "id")
		if err != nil {
			return err
		}
		var orderID string
		if err := s.db.QueryRow(r.Context(), `SELECT order_id FROM refunds WHERE id=$1`, rid).Scan(&orderID); err != nil {
			return err
		}
		return s.staffOrder(w, r, st, orderID, "Refund via Midtrans", map[string]string{"refundId": rid}, func(tx pgx.Tx, o *order) error {
			return s.gatewayRefund(r.Context(), tx, o, rid, st.ID)
		})
	}, "returns.write")
}
