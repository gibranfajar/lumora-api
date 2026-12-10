package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
)

// audit menulis jejak aktivitas staf. entityID kosong berarti NULL.
func audit(ctx context.Context, q querier, actorID, action, entity, entityID, summary string, meta any) error {
	var metadata *string
	if meta != nil {
		b, err := json.Marshal(meta)
		if err != nil {
			return err
		}
		s := string(b)
		metadata = &s
	}
	_, err := q.Exec(ctx, `INSERT INTO audit_logs (id,actor_id,action,entity,entity_id,summary,metadata) VALUES ($1,nullif($2,'')::uuid,$3,$4,nullif($5,'')::uuid,$6,$7)`,
		newID(), actorID, action, entity, entityID, summary, metadata)
	return err
}

func (s *Server) staffRoutes() {
	s.staffOnly("GET /v1/staff/me", func(w http.ResponseWriter, r *http.Request, st staff) error {
		user, err := s.getRow(r.Context(), s.db, s.tables["staff_users"], st.ID)
		if err != nil {
			return err
		}
		return reply(w, 200, map[string]any{"user": user, "permissions": st.Permissions})
	})

	// Barang masuk, koreksi opname, dan barang rusak. Stok hanya berubah lewat buku besar.
	s.staffOnly("POST /v1/staff/inventory/movements", func(w http.ResponseWriter, r *http.Request, st staff) error {
		var in struct {
			VariantID string `json:"variantId"`
			Type      string `json:"type"`
			Quantity  int    `json:"quantity"`
			Reason    string `json:"reason"`
		}
		if err := decode(w, r, &in); err != nil {
			return err
		}
		if err := required(map[string]*string{"variantId": &in.VariantID, "type": &in.Type, "reason": &in.Reason}); err != nil {
			return err
		}
		if in.Quantity == 0 || in.Quantity > 100_000 || in.Quantity < -100_000 {
			return invalid("quantity tidak boleh 0 dan maksimal 100000")
		}
		delta := in.Quantity
		switch in.Type {
		case "receipt", "damage":
			if delta < 0 {
				return invalid("quantity %s harus positif", in.Type)
			}
			if in.Type == "damage" {
				delta = -delta
			}
		case "adjustment":
		default:
			return invalid("type harus receipt, adjustment, atau damage")
		}
		var out json.RawMessage
		err := s.tx(r.Context(), func(tx pgx.Tx) error {
			ctx := r.Context()
			if _, err := tx.Exec(ctx, `SELECT 1 FROM product_variants WHERE id=$1 FOR UPDATE`, in.VariantID); err != nil {
				return err
			}
			if err := s.moveStock(ctx, tx, movement{variantID: in.VariantID, kind: in.Type, onHand: delta, reason: in.Reason, actorID: st.ID}); err != nil {
				return err
			}
			if err := audit(ctx, tx, st.ID, "update", "product_variants", in.VariantID, "Gerakan stok "+in.Type, in); err != nil {
				return err
			}
			var err error
			out, err = s.getRow(ctx, tx, s.tables["product_variants"], in.VariantID)
			return err
		})
		if err != nil {
			return err
		}
		return reply(w, 201, out)
	}, "inventory.write")

	// Relasi produk dan koleksi memakai kunci gabungan, jadi tidak lewat CRUD generik.
	link := func(w http.ResponseWriter, r *http.Request, st staff, fn func(tx pgx.Tx, product, collection string) error) error {
		pid, err := pathID(r, "productId")
		if err != nil {
			return err
		}
		cid, err := pathID(r, "collectionId")
		if err != nil {
			return err
		}
		err = s.tx(r.Context(), func(tx pgx.Tx) error {
			if err := fn(tx, pid, cid); err != nil {
				return err
			}
			return audit(r.Context(), tx, st.ID, "update", "product_collections", pid, r.Method+" koleksi produk", map[string]string{"collectionId": cid})
		})
		if err != nil {
			return err
		}
		w.WriteHeader(204)
		return nil
	}
	s.staffOnly("GET /v1/staff/product-collections", func(w http.ResponseWriter, r *http.Request, _ staff) error {
		rows, err := jsonRows(r.Context(), s.db, `SELECT jsonb_build_object('productId',product_id,'collectionId',collection_id,'sortOrder',sort_order)
			FROM product_collections ORDER BY collection_id, sort_order, product_id`)
		if err != nil {
			return err
		}
		return reply(w, 200, rows)
	}, "products.read")
	s.staffOnly("PUT /v1/staff/products/{productId}/collections/{collectionId}", func(w http.ResponseWriter, r *http.Request, st staff) error {
		var in struct {
			SortOrder int `json:"sortOrder"`
		}
		if r.ContentLength != 0 {
			if err := decode(w, r, &in); err != nil {
				return err
			}
		}
		return link(w, r, st, func(tx pgx.Tx, p, c string) error {
			_, err := tx.Exec(r.Context(), `INSERT INTO product_collections (product_id,collection_id,sort_order) VALUES ($1,$2,$3)
				ON CONFLICT (product_id,collection_id) DO UPDATE SET sort_order=excluded.sort_order`, p, c, in.SortOrder)
			return err
		})
	}, "products.write")
	s.staffOnly("DELETE /v1/staff/products/{productId}/collections/{collectionId}", func(w http.ResponseWriter, r *http.Request, st staff) error {
		return link(w, r, st, func(tx pgx.Tx, p, c string) error {
			_, err := tx.Exec(r.Context(), `DELETE FROM product_collections WHERE product_id=$1 AND collection_id=$2`, p, c)
			return err
		})
	}, "products.write")

	s.staffOnly("GET /v1/staff/dashboard", func(w http.ResponseWriter, r *http.Request, _ staff) error {
		out, err := jsonRow(r.Context(), s.db, `SELECT jsonb_build_object(
			'ordersByStatus', (SELECT coalesce(jsonb_object_agg(status, n),'{}') FROM (SELECT status, count(*) n FROM orders GROUP BY status) x),
			'revenue30Days', (SELECT coalesce(sum(grand_total),0) FROM orders WHERE status IN ('packed','shipped','completed','return_requested') AND placed_at >= $1::timestamptz - interval '30 days'),
			'lowStock', (SELECT coalesce(jsonb_agg(jsonb_build_object('variantId',v.id,'sku',v.sku,'productName',p.name,'available',v.stock_on_hand-v.stock_reserved) ORDER BY v.stock_on_hand-v.stock_reserved, v.sku),'[]')
				FROM product_variants v JOIN products p ON p.id=v.product_id AND p.status='active' AND p.deleted_at IS NULL
				WHERE v.stock_on_hand-v.stock_reserved <= (SELECT low_stock_threshold FROM store_settings)),
			'pendingReviews', (SELECT count(*) FROM reviews WHERE status='pending'),
			'openTickets', (SELECT count(*) FROM support_tickets WHERE status<>'closed'),
			'pendingReturns', (SELECT count(*) FROM return_requests WHERE status='requested'))`, s.now())
		if err != nil {
			return err
		}
		return reply(w, 200, out)
	}, "dashboard.read")

	// Laporan penjualan per hari (WIB). ?from=YYYY-MM-DD&to=YYYY-MM-DD, default 30 hari terakhir.
	s.staffOnly("GET /v1/staff/reports/sales", func(w http.ResponseWriter, r *http.Request, _ staff) error {
		to := s.now().Add(7 * time.Hour).Format(time.DateOnly)
		from := s.now().AddDate(0, 0, -29).Format(time.DateOnly)
		for key, dst := range map[string]*string{"from": &from, "to": &to} {
			if v := r.URL.Query().Get(key); v != "" {
				if _, err := time.Parse(time.DateOnly, v); err != nil {
					return badRequest("%s harus berformat YYYY-MM-DD", key)
				}
				*dst = v
			}
		}
		out, err := jsonRow(r.Context(), s.db, `WITH paid AS (SELECT id, grand_total, (placed_at AT TIME ZONE 'Asia/Jakarta')::date AS day FROM orders
				WHERE status IN ('packed','shipped','completed','return_requested') AND (placed_at AT TIME ZONE 'Asia/Jakarta')::date BETWEEN $1::date AND $2::date)
			SELECT jsonb_build_object('from',$1::text,'to',$2::text,
				'orders', (SELECT count(*) FROM paid), 'revenue', (SELECT coalesce(sum(grand_total),0) FROM paid),
				'daily', (SELECT coalesce(jsonb_agg(jsonb_build_object('date',day,'orders',n,'revenue',total) ORDER BY day),'[]')
					FROM (SELECT day, count(*) n, sum(grand_total) total FROM paid GROUP BY day) d),
				'topProducts', (SELECT coalesce(jsonb_agg(jsonb_build_object('productId',product_id,'productName',name,'quantity',qty,'total',total) ORDER BY qty DESC, name),'[]')
					FROM (SELECT i.product_id, min(i.product_name) name, sum(i.quantity) qty, sum(i.line_total) total
						FROM order_items i JOIN paid ON paid.id=i.order_id GROUP BY i.product_id ORDER BY sum(i.quantity) DESC LIMIT 10) t))`, from, to)
		if err != nil {
			return err
		}
		return reply(w, 200, out)
	}, "reports.read")
}
