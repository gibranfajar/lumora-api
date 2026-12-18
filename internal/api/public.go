package api

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"lumora/internal/auth"

	"github.com/jackc/pgx/v5"

	"lumora/internal/midtrans"
)

// productSQL menghasilkan produk untuk toko: tanpa cost, dengan diskon efektif, harga akhir, dan varian.
// $1 = waktu sekarang.
func (s *Server) productSQL() string {
	return fmt.Sprintf(`SELECT %s - 'cost' - 'deletedAt' || jsonb_build_object(
		'effectiveDiscountPercent', d.pct,
		'finalPrice', (p.price * (100 - d.pct) + 50) / 100,
		'flashSale', CASE WHEN f.id IS NULL OR f.discount_percent < p.discount_percent THEN NULL
			ELSE jsonb_build_object('id',f.id,'name',f.name,'discountPercent',f.discount_percent,'endsAt',f.ends_at) END,
		'variants', coalesce((SELECT jsonb_agg(jsonb_build_object('id',v.id,'size',v.size,'sku',v.sku,'available',v.stock_on_hand-v.stock_reserved) ORDER BY v.size)
			FROM product_variants v WHERE v.product_id=p.id), '[]'))
	FROM products p
	LEFT JOIN LATERAL (SELECT * FROM flash_sales f WHERE f.product_id=p.id AND f.is_active AND $1 BETWEEN f.starts_at AND f.ends_at
		AND f.stock_limit > (SELECT coalesce(sum(i.quantity),0) FROM order_items i JOIN orders o ON o.id=i.order_id
			WHERE i.product_id=f.product_id AND i.discount_percent=f.discount_percent AND o.status<>'cancelled' AND o.placed_at BETWEEN f.starts_at AND f.ends_at)
		ORDER BY f.discount_percent DESC LIMIT 1) f ON true
	CROSS JOIN LATERAL (SELECT greatest(p.discount_percent, coalesce(f.discount_percent,0))::int AS pct) d
	WHERE p.status='active' AND p.deleted_at IS NULL`, s.tables["products"].object("p"))
}

// storefront: daftar isi toko yang boleh dibaca tanpa login.
var storefront = []struct{ path, table, where, order string }{
	{"categories", "categories", "t.is_active", "t.sort_order"},
	{"collections", "collections", "t.is_active", "t.sort_order"},
	{"size-guides", "size_guides", "true", "t.category_id, t.size"},
	{"banners", "banners", "t.is_active AND $1 BETWEEN t.starts_at AND t.ends_at", "t.sort_order"},
	{"hero-slides", "hero_slides", "t.is_active", "t.sort_order"},
	{"editorials", "editorials", "t.is_active AND t.published_at <= $1", "t.published_at DESC"},
	{"ticker-messages", "ticker_messages", "t.is_active", "t.sort_order"},
	{"popups", "popups", "t.is_active AND $1 BETWEEN t.starts_at AND t.ends_at", "t.starts_at"},
	{"home-sections", "home_sections", "t.is_active", "t.sort_order"},
	{"pages", "pages", "t.is_active", "t.slug"},
	{"faqs", "faqs", "t.is_active", "t.sort_order"},
	{"stores", "stores", "t.is_active", "t.sort_order"},
	{"shipping-methods", "shipping_methods", "t.is_active", "t.courier_code, t.service_code"},
	{"payment-methods", "payment_methods", "t.is_active", "t.sort_order"},
	{"member-tiers", "member_tiers", "true", "t.sort_order"},
	{"media-assets", "media_assets", "true", "t.path"},
}

func (s *Server) publicRoutes() {
	s.handle("GET /health", func(w http.ResponseWriter, r *http.Request) error {
		if err := s.db.Ping(r.Context()); err != nil {
			return fail(503, "unavailable", "database tidak tersambung")
		}
		return reply(w, 200, map[string]string{"status": "ok"})
	})

	for _, c := range storefront {
		t := s.tables[c.table]
		where := c.where
		// $1 selalu dipakai agar jumlah argumen sama untuk semua daftar.
		where += " AND $1::timestamptz IS NOT NULL"
		s.handle("GET /v1/"+c.path, func(w http.ResponseWriter, r *http.Request) error {
			q := where
			args := []any{s.now()}
			if t.has("channel") {
				if ch := r.URL.Query().Get("channel"); ch != "" {
					args = append(args, ch)
					q += " AND t.channel::text IN ('all', $2)"
				}
			}
			rows, err := jsonRows(r.Context(), s.db, "SELECT "+t.object("t")+" FROM "+t.name+" t WHERE "+q+" ORDER BY "+c.order, args...)
			if err != nil {
				return err
			}
			return reply(w, 200, rows)
		})
	}

	s.handle("GET /v1/pages/{slug}", func(w http.ResponseWriter, r *http.Request) error {
		row, err := jsonRow(r.Context(), s.db, "SELECT "+s.tables["pages"].object("t")+" FROM pages t WHERE t.slug=$1 AND t.is_active", r.PathValue("slug"))
		if err != nil {
			return err
		}
		return reply(w, 200, row)
	})

	s.handle("GET /v1/settings", func(w http.ResponseWriter, r *http.Request) error {
		row, err := jsonRow(r.Context(), s.db, "SELECT "+s.tables["store_settings"].object("t")+" FROM store_settings t")
		if err != nil {
			return err
		}
		return reply(w, 200, row)
	})

	s.handle("GET /v1/products", func(w http.ResponseWriter, r *http.Request) error {
		sql, args := s.productSQL(), []any{s.now()}
		q := r.URL.Query()
		add := func(cond string, v any) {
			args = append(args, v)
			sql += " AND " + strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(args)))
		}
		if v := q.Get("category"); v != "" {
			add(`p.category_id IN (SELECT c.id FROM categories c LEFT JOIN categories up ON up.id=c.parent_id WHERE c.slug=? OR up.slug=?)`, v)
		}
		if v := q.Get("collection"); v != "" {
			add(`p.id IN (SELECT pc.product_id FROM product_collections pc JOIN collections c ON c.id=pc.collection_id WHERE c.slug=? AND c.is_active)`, v)
		}
		if v := q.Get("q"); v != "" {
			add(`(strpos(lower(p.name), lower(?)) > 0 OR strpos(lower(p.sku), lower(?)) > 0)`, v)
		}
		if q.Get("featured") == "true" {
			sql += " AND p.is_featured"
		}
		order := map[string]string{"price_asc": "p.price", "price_desc": "p.price DESC", "name": "p.name"}[q.Get("sort")]
		if order == "" {
			order = "p.created_at DESC"
		}
		limit, offset := page(r)
		sql += fmt.Sprintf(" ORDER BY %s, p.sku LIMIT %d OFFSET %d", order, limit, offset)
		rows, err := jsonRows(r.Context(), s.db, sql, args...)
		if err != nil {
			return err
		}
		return reply(w, 200, rows)
	})

	s.handle("GET /v1/products/{slug}", func(w http.ResponseWriter, r *http.Request) error {
		row, err := jsonRow(r.Context(), s.db, s.productSQL()+" AND p.slug=$2", s.now(), r.PathValue("slug"))
		if err != nil {
			return err
		}
		return reply(w, 200, row)
	})

	s.handle("GET /v1/products/{slug}/reviews", func(w http.ResponseWriter, r *http.Request) error {
		limit, offset := page(r)
		rows, err := jsonRows(r.Context(), s.db, `SELECT jsonb_build_object('id',rv.id,'rating',rv.rating,'comment',rv.comment,'reply',rv.reply,
				'repliedAt',rv.replied_at,'createdAt',rv.created_at,'authorName',c.first_name)
			FROM reviews rv JOIN products p ON p.id=rv.product_id JOIN customers c ON c.id=rv.customer_id
			WHERE p.slug=$1 AND p.status='active' AND p.deleted_at IS NULL AND rv.status='published'
			ORDER BY rv.created_at DESC LIMIT $2 OFFSET $3`, r.PathValue("slug"), limit, offset)
		if err != nil {
			return err
		}
		return reply(w, 200, rows)
	})

	s.handle("POST /v1/newsletter", func(w http.ResponseWriter, r *http.Request) error {
		var in struct {
			Email string `json:"email"`
		}
		if err := decode(w, r, &in); err != nil {
			return err
		}
		email, err := cleanEmail(in.Email)
		if err != nil {
			return err
		}
		if _, err := s.db.Exec(r.Context(), `INSERT INTO newsletter_subscribers (id,email) VALUES ($1,$2)
			ON CONFLICT (email) DO UPDATE SET is_active=true`, newID(), email); err != nil {
			return err
		}
		return reply(w, 200, map[string]bool{"subscribed": true})
	})

	// Simulator hanya ada bila Midtrans tidak dipakai, agar tidak bisa dipakai memalsukan pembayaran.
	if s.cfg.Midtrans != nil {
		s.handle("POST /v1/webhooks/midtrans", s.midtransNotification)
	} else {
		s.handle("POST /v1/webhooks/payments", s.paymentWebhook)
	}

	// Kanal Core API untuk aplikasi mobile; ikut mati bila metodenya dimatikan di backoffice.
	s.handle("GET /v1/payment-channels", func(w http.ResponseWriter, r *http.Request) error {
		rows, err := s.db.Query(r.Context(), `SELECT code::text FROM payment_methods WHERE is_active`)
		if err != nil {
			return err
		}
		active, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		list := []midtrans.Channel{}
		for _, c := range midtrans.Channels() {
			if method, err := paymentMethodFor("", c.Code); err == nil && slices.Contains(active, method) {
				list = append(list, c)
			}
		}
		return reply(w, 200, list)
	})

	s.handle("POST /v1/auth/register", s.register)
	s.handle("POST /v1/auth/forgot-password", s.forgotPassword)
	s.handle("POST /v1/auth/reset-password", s.resetPassword)
	s.handle("POST /v1/auth/login", s.login(auth.KindCustomer, `SELECT id, coalesce(password_hash,'') FROM customers WHERE email=$1 AND is_active AND deleted_at IS NULL`, "customers"))
	s.handle("POST /v1/staff/auth/login", s.login(auth.KindStaff, `SELECT id, coalesce(password_hash,'') FROM staff_users WHERE email=$1 AND is_active`, "staff_users"))
}
