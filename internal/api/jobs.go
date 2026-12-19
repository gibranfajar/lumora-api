package api

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
)

// RunJobs menjalankan tugas berkala sampai ctx selesai.
func (s *Server) RunJobs(ctx context.Context) {
	minute := time.NewTicker(time.Minute)
	hour := time.NewTicker(time.Hour)
	defer minute.Stop()
	defer hour.Stop()
	run := func(name string, fn func(context.Context) error) {
		if err := fn(ctx); err != nil && ctx.Err() == nil {
			slog.Error("tugas gagal", "tugas", name, "err", err)
		}
	}
	frequent := func() {
		run("tutup halaman bayar lama", s.CloseStalePayments)
		run("kedaluwarsa pembayaran", s.ExpireOrders)
		run("kampanye push", s.SendCampaigns)
		run("pengumuman promo", s.AnnouncePromos)
		run("penyelesaian otomatis", s.CompleteDelivered)
	}
	daily := func() {
		run("level member", s.RefreshTiers)
		run("kredit toko kedaluwarsa", s.ExpireStoreCredit)
	}
	reconcile := time.NewTicker(5 * time.Minute)
	defer reconcile.Stop()
	if s.cfg.Push != nil {
		go s.runPush(ctx)
	}
	run("cek status pembayaran", s.ReconcilePayments)
	frequent()
	daily()
	for {
		select {
		case <-ctx.Done():
			return
		case <-minute.C:
			frequent()
		case <-reconcile.C:
			run("cek status pembayaran", s.ReconcilePayments)
		case <-hour.C:
			daily()
		}
	}
}

// eachOrder menjalankan fn pada setiap pesanan hasil query, masing-masing dalam transaksi sendiri.
// Kondisi diperiksa ulang setelah baris dikunci.
func (s *Server) eachOrder(ctx context.Context, query string, arg time.Time, before func(context.Context, string) error, fn func(pgx.Tx, *order) error) error {
	rows, err := s.db.Query(ctx, query, arg)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range ids {
		if before != nil {
			if err := before(ctx, id); err != nil {
				slog.Error("tugas ditunda untuk pesanan", "id", id, "err", err)
				continue
			}
		}
		err := s.tx(ctx, func(tx pgx.Tx) error {
			o, err := lockOrder(ctx, tx, id)
			if err != nil {
				return err
			}
			return fn(tx, o)
		})
		if err != nil {
			slog.Error("tugas gagal untuk pesanan", "id", id, "err", err)
		}
	}
	return nil
}

// ExpireOrders membatalkan pesanan yang lewat batas bayar dan melepas stoknya.
func (s *Server) ExpireOrders(ctx context.Context) error {
	return s.eachOrder(ctx, `SELECT id FROM orders WHERE status='pending_payment' AND payment_expires_at < $1`, s.now(), s.syncOrder, func(tx pgx.Tx, o *order) error {
		if o.Status != "pending_payment" {
			return nil
		}
		if err := s.cancel(ctx, tx, o, "Pembayaran kedaluwarsa", ""); err != nil {
			return err
		}
		return s.notifyOrder(ctx, tx, o.ID, "Pesanan dibatalkan", "Batas pembayaran pesanan {no} sudah lewat.")
	})
}

// CompleteDelivered menyelesaikan pesanan sehari setelah diterima.
func (s *Server) CompleteDelivered(ctx context.Context) error {
	return s.eachOrder(ctx, `SELECT o.id FROM orders o JOIN shipments sh ON sh.order_id=o.id WHERE o.status='shipped' AND sh.delivered_at <= $1`,
		s.now().Add(-24*time.Hour), nil, func(tx pgx.Tx, o *order) error {
			if o.Status != "shipped" {
				return nil
			}
			return s.complete(ctx, tx, o)
		})
}

// RefreshTiers menghitung ulang level semua pelanggan (belanja bisa keluar dari jendela 12 bulan).
func (s *Server) RefreshTiers(ctx context.Context) error {
	_, err := s.db.Exec(ctx, tierSQL, s.now(), nil)
	return err
}

// ExpireStoreCredit menulis baris 'expired' untuk kredit masuk yang lewat masa berlaku dan belum terpakai.
func (s *Server) ExpireStoreCredit(ctx context.Context) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		now := s.now()
		if _, err := tx.Exec(ctx, `SELECT 1 FROM customers WHERE store_credit_balance > 0 ORDER BY id FOR UPDATE`); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT c.id, least(c.store_credit_balance,
				coalesce(sum(t.amount) FILTER (WHERE t.amount > 0 AND t.expires_at <= $1),0) + coalesce(sum(t.amount) FILTER (WHERE t.amount < 0),0))::bigint
			FROM customers c JOIN store_credit_transactions t ON t.customer_id=c.id WHERE c.store_credit_balance > 0 GROUP BY c.id`, now)
		if err != nil {
			return err
		}
		type due struct {
			Customer string
			Amount   int64
		}
		list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[due])
		if err != nil {
			return err
		}
		for _, d := range list {
			if d.Amount <= 0 {
				continue
			}
			if _, err := tx.Exec(ctx, `INSERT INTO store_credit_transactions (id,customer_id,amount,reason,created_at) VALUES ($1,$2,$3,'expired',$4)`, newID(), d.Customer, -d.Amount, now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE customers SET store_credit_balance=store_credit_balance-$2 WHERE id=$1`, d.Customer, d.Amount); err != nil {
				return err
			}
		}
		return nil
	})
}
