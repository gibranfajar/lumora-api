package api

// Pengumuman otomatis flash sale dan voucher yang baru berlaku.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Promo ditunggu sebentar sejak dibuat, agar salah ketik masih bisa dibetulkan dan beberapa produk
// flash sale yang dimasukkan berurutan menjadi satu notifikasi.
const promoDelay = "5 minutes"

// Notifikasi promo hanya dikirim pada jam ini (WIB); yang mulai di luar jam itu menunggu pagi.
const promoFromHour, promoUntilHour = 9, 21

var wib = time.FixedZone("WIB", 7*3600)

// AnnouncePromos memberi tahu pelanggan yang setuju menerima promosi tentang flash sale dan voucher
// yang sudah berlaku dan belum pernah diumumkan.
func (s *Server) AnnouncePromos(ctx context.Context) error {
	if s.cfg.Push == nil {
		return nil
	}
	now := s.now()
	if hour := now.In(wib).Hour(); hour < promoFromHour || hour >= promoUntilHour {
		return nil
	}
	return s.tx(ctx, func(tx pgx.Tx) error {
		if err := s.announceFlashSales(ctx, tx, now); err != nil {
			return err
		}
		return s.announceVouchers(ctx, tx, now)
	})
}

// Semua flash sale yang mulai bersamaan dirangkum menjadi satu notifikasi.
func (s *Server) announceFlashSales(ctx context.Context, tx pgx.Tx, now time.Time) error {
	rows, err := tx.Query(ctx, `WITH claimed AS (
			INSERT INTO promo_notifications (kind, ref_id, sent_at)
			SELECT 'flash_sale', f.id, $1::timestamptz FROM flash_sales f JOIN products p ON p.id=f.product_id
			WHERE f.is_active AND f.starts_at <= $1 AND f.ends_at > $1 AND f.created_at <= now() - $2::interval
				AND f.stock_limit > 0 AND f.discount_percent > 0 AND f.discount_percent >= p.discount_percent
				AND p.status='active' AND p.deleted_at IS NULL
			ON CONFLICT DO NOTHING RETURNING ref_id)
		SELECT f.id, f.product_id, p.name, f.discount_percent::int, f.ends_at
		FROM claimed c JOIN flash_sales f ON f.id=c.ref_id JOIN products p ON p.id=f.product_id
		ORDER BY f.discount_percent DESC, f.ends_at, f.id`, now, promoDelay)
	if err != nil {
		return err
	}
	type sale struct {
		ID, ProductID, Product string
		Percent                int
		Ends                   time.Time
	}
	sales, err := pgx.CollectRows(rows, pgx.RowToStructByPos[sale])
	if err != nil || len(sales) == 0 {
		return err
	}
	top := sales[0]
	products := map[string]bool{}
	for _, f := range sales {
		products[f.ProductID] = true
	}
	body := fmt.Sprintf("%s diskon %d%% sampai %s.", top.Product, top.Percent, promoTime(top.Ends))
	if len(products) > 1 {
		body = fmt.Sprintf("%d produk diskon sampai %d%%. Stok terbatas!", len(products), top.Percent)
	}
	return s.broadcast(ctx, tx, "Flash sale dimulai", body, map[string]any{"type": "promo", "flashSaleId": top.ID}, "true")
}

// Voucher hanya diumumkan ke pelanggan yang boleh memakainya.
func (s *Server) announceVouchers(ctx context.Context, tx pgx.Tx, now time.Time) error {
	rows, err := tx.Query(ctx, `WITH claimed AS (
			INSERT INTO promo_notifications (kind, ref_id, sent_at)
			SELECT 'voucher', v.id, $1::timestamptz FROM vouchers v
			WHERE v.is_active AND v.starts_at <= $1 AND v.ends_at > $1 AND v.created_at <= now() - $2::interval
				AND (v.quota IS NULL OR v.quota > 0)
			ON CONFLICT DO NOTHING RETURNING ref_id)
		SELECT v.id, v.code, v.title->>'id', v.audience::text, coalesce(v.tier_id::text,''), v.ends_at
		FROM claimed c JOIN vouchers v ON v.id=c.ref_id ORDER BY v.ends_at, v.id`, now, promoDelay)
	if err != nil {
		return err
	}
	type voucher struct {
		ID, Code, Title, Audience, TierID string
		Ends                              time.Time
	}
	vouchers, err := pgx.CollectRows(rows, pgx.RowToStructByPos[voucher])
	if err != nil {
		return err
	}
	for _, v := range vouchers {
		condition, args := "true", []any{}
		switch v.Audience {
		case "tier":
			condition, args = `c.tier_id=$5`, []any{v.TierID}
		case "first_order":
			condition = `NOT EXISTS(SELECT 1 FROM orders o WHERE o.customer_id=c.id)`
		}
		body := fmt.Sprintf("%s. Pakai kode %s, berlaku sampai %s.", strings.TrimRight(v.Title, ".!"), v.Code, promoTime(v.Ends))
		if err := s.broadcast(ctx, tx, "Voucher baru untuk Anda", body, map[string]any{"type": "promo", "voucherId": v.ID}, condition, args...); err != nil {
			return err
		}
	}
	return nil
}

// promoTime menulis batas promo, misalnya "31/12 23.59 WIB".
func promoTime(t time.Time) string {
	return t.In(wib).Format("02/01 15.04") + " WIB"
}
