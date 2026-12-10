package api

// CRUD generik untuk backoffice. Setiap resource memetakan satu entitas kontrak;
// aturan lintas field diperiksa di hook check, di dalam transaksi yang sama.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"lumora/internal/auth"
	"lumora/internal/database"
)

type resource struct {
	path, table string
	read        []string // cukup salah satu izin
	write       string   // kosong: hanya baca
	ops         string   // gabungan "c", "u", "d"
	readonly    []string // field yang tidak boleh dikirim klien
	order       string
	softDelete  bool
	// check dijalankan setelah tulis; galat membatalkan transaksi.
	check func(ctx context.Context, tx pgx.Tx, st staff, id string) error
	// prepare boleh mengubah body sebelum divalidasi dan ditulis.
	prepare func(ctx context.Context, tx pgx.Tx, st staff, id string, body map[string]json.RawMessage) error
	// beforeDelete boleh menolak penghapusan; afterDelete berjalan setelah commit.
	beforeDelete func(ctx context.Context, tx pgx.Tx, id string) error
	afterDelete  func(s *Server, before json.RawMessage)
}

func read(p ...string) []string { return p }

func resources() []resource {
	crud := func(path, perm string) resource {
		return resource{path: path, table: strings.ReplaceAll(path, "-", "_"), read: read(perm), write: perm, ops: "cud", order: "t.created_at DESC, t.id"}
	}
	view := func(path string, perms ...string) resource {
		return resource{path: path, table: strings.ReplaceAll(path, "-", "_"), read: perms, order: "t.created_at DESC, t.id"}
	}
	with := func(r resource, fn func(*resource)) resource { fn(&r); return r }
	sorted := func(r *resource) { r.order = "t.sort_order, t.created_at" }

	list := []resource{
		with(crud("categories", "products.write"), func(r *resource) { r.read = read("products.read"); r.check = checkCategory; sorted(r) }),
		with(crud("collections", "products.write"), func(r *resource) { r.read = read("products.read"); sorted(r) }),
		with(crud("products", "products.write"), func(r *resource) {
			r.read, r.softDelete, r.readonly = read("products.read"), true, []string{"deletedAt"}
		}),
		with(crud("product-variants", "products.write"), func(r *resource) {
			r.read = read("products.read", "inventory.write")
			r.readonly = []string{"stockOnHand", "stockReserved"} // hanya lewat buku besar
		}),
		with(crud("size-guides", "products.write"), func(r *resource) { r.read = read("products.read") }),
		view("stock-movements", "products.read", "inventory.write"),
		crud("flash-sales", "promotions.write"),
		with(crud("vouchers", "promotions.write"), func(r *resource) { r.prepare, r.check = prepareVoucher, checkVoucher }),
		view("voucher-redemptions", "promotions.write"),
		crud("gift-cards", "promotions.write"),
		with(crud("banners", "content.write"), sorted),
		with(crud("hero-slides", "content.write"), sorted),
		crud("editorials", "content.write"),
		with(crud("ticker-messages", "content.write"), sorted),
		crud("popups", "content.write"),
		with(crud("home-sections", "content.write"), sorted),
		crud("pages", "content.write"),
		with(crud("faqs", "content.write"), sorted),
		with(crud("stores", "content.write"), sorted),
		// Baris media dibuat lewat unggah (media.go); fakta tentang berkas tidak bisa diubah.
		with(crud("media-assets", "content.write"), func(r *resource) {
			r.ops, r.readonly = "ud", []string{"path", "mimeType", "width", "height", "sizeBytes"}
			r.beforeDelete, r.afterDelete = mediaNotInUse, removeDeletedMedia
		}),
		with(crud("notification-campaigns", "content.write"), func(r *resource) {
			r.readonly = []string{"sentAt", "createdById"}
			r.prepare = func(_ context.Context, _ pgx.Tx, st staff, id string, b map[string]json.RawMessage) error {
				if id == "" {
					b["createdById"] = quoted(st.ID)
				}
				return nil
			}
		}),
		crud("shipping-methods", "settings.manage"),
		crud("shipping-zones", "settings.manage"),
		crud("shipping-rates", "settings.manage"),
		with(crud("payment-methods", "settings.manage"), sorted),
		with(crud("member-tiers", "settings.manage"), sorted),
		with(crud("store-settings", "settings.manage"), func(r *resource) { r.ops = "u" }),
		with(crud("staff-roles", "users.manage"), func(r *resource) { r.check = checkRole }),
		with(crud("staff-users", "users.manage"), func(r *resource) {
			r.ops, r.readonly = "cu", []string{"lastLoginAt"}
			r.prepare, r.check = prepareStaff, checkStaff
		}),
		view("audit-logs", "audit.read"),
		with(view("customers", "customers.read"), func(r *resource) {
			r.write, r.ops, r.softDelete = "customers.write", "ud", true
			r.readonly = []string{"tierId", "storeCreditBalance", "lastLoginAt", "deletedAt", "email"}
		}),
		view("customer-addresses", "customers.read"),
		view("store-credit-transactions", "customers.read"),
		view("newsletter-subscribers", "customers.read"),
		with(view("orders", "orders.read"), func(r *resource) { r.order = "t.placed_at DESC" }),
		view("order-items", "orders.read"),
		view("payments", "orders.read"),
		view("shipments", "orders.read"),
		view("return-requests", "orders.read", "returns.write"),
		view("refunds", "orders.read", "returns.write"),
		with(view("reviews", "reviews.moderate"), func(r *resource) {
			r.write, r.ops = "reviews.moderate", "u"
			r.readonly = []string{"productId", "customerId", "orderItemId", "rating", "comment", "repliedAt"}
			r.check = func(ctx context.Context, tx pgx.Tx, _ staff, id string) error {
				_, err := tx.Exec(ctx, `UPDATE reviews SET replied_at = CASE WHEN reply IS NULL THEN NULL ELSE coalesce(replied_at, now()) END WHERE id=$1`, id)
				return err
			}
		}),
		with(view("support-tickets", "support.write"), func(r *resource) {
			r.write, r.ops = "support.write", "u"
			r.readonly = []string{"ticketNumber", "customerId", "orderId", "subject", "message"}
		}),
	}
	return list
}

func quoted(s string) json.RawMessage { b, _ := json.Marshal(s); return b }

func str(body map[string]json.RawMessage, key string) (string, bool) {
	var s string
	raw, ok := body[key]
	if !ok || json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

func checkCategory(ctx context.Context, tx pgx.Tx, _ staff, id string) error {
	var deep bool
	// Dilanggar bila kategori ini bertingkat tiga, atau punya anak padahal punya induk.
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM categories c JOIN categories p ON p.id=c.parent_id
		WHERE p.parent_id IS NOT NULL OR c.id=c.parent_id)`).Scan(&deep); err != nil {
		return err
	}
	if deep {
		return invalid("kategori maksimal 2 tingkat")
	}
	return nil
}

func prepareVoucher(_ context.Context, _ pgx.Tx, _ staff, _ string, b map[string]json.RawMessage) error {
	if code, ok := str(b, "code"); ok {
		b["code"] = quoted(strings.ToUpper(strings.TrimSpace(code)))
	}
	return nil
}

func checkVoucher(ctx context.Context, tx pgx.Tx, _ staff, id string) error {
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT value >= 0 AND (discount_type <> 'percent' OR value <= 100) AND (audience <> 'tier' OR tier_id IS NOT NULL)
		FROM vouchers WHERE id=$1`, id).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return invalid("value tidak boleh negatif (persen maksimal 100) dan audience tier wajib tierId")
	}
	return nil
}

// permissions adalah daftar izin yang dikenal (docs/permissions.md).
var permissions = []string{"dashboard.read", "reports.read", "orders.read", "orders.write", "returns.write", "products.read", "products.write",
	"inventory.write", "customers.read", "customers.write", "reviews.moderate", "support.write", "promotions.write", "content.write",
	"users.manage", "settings.manage", "audit.read"}

// requireManager mencegah toko kehilangan semua akun yang bisa mengelola pengguna.
func requireManager(ctx context.Context, tx pgx.Tx) error {
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM staff_users u JOIN staff_roles r ON r.id=u.role_id
		WHERE u.is_active AND 'users.manage' = ANY(r.permissions))`).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return conflict("harus tersisa minimal satu staf aktif dengan izin users.manage")
	}
	return nil
}

func checkRole(ctx context.Context, tx pgx.Tx, _ staff, id string) error {
	var perms []string
	if err := tx.QueryRow(ctx, `SELECT permissions FROM staff_roles WHERE id=$1`, id).Scan(&perms); err != nil {
		return err
	}
	for _, p := range perms {
		if !slices.Contains(permissions, p) {
			return invalid("izin %q tidak dikenal", p)
		}
	}
	return requireManager(ctx, tx)
}

// prepareStaff mengubah field "password" menjadi passwordHash.
func prepareStaff(ctx context.Context, tx pgx.Tx, _ staff, id string, b map[string]json.RawMessage) error {
	if email, ok := str(b, "email"); ok {
		clean, err := cleanEmail(email)
		if err != nil {
			return err
		}
		b["email"] = quoted(clean)
	}
	pw, ok := str(b, "password")
	if _, sent := b["password"]; !sent {
		if id == "" {
			return invalid("password wajib diisi")
		}
		return nil
	}
	if !ok {
		return invalid("password harus berupa teks")
	}
	hash, err := auth.HashPassword(pw)
	if err != nil {
		return invalid("%s", err)
	}
	delete(b, "password")
	b["passwordHash"] = quoted(hash)
	return nil
}

func checkStaff(ctx context.Context, tx pgx.Tx, _ staff, _ string) error {
	return requireManager(ctx, tx)
}

// body membaca objek JSON dan menolak field yang tidak dikenal atau hanya-baca.
func (s *Server) body(w http.ResponseWriter, r *http.Request, res resource) (map[string]json.RawMessage, error) {
	var in map[string]json.RawMessage
	if err := decode(w, r, &in); err != nil {
		return nil, err
	}
	if len(in) == 0 {
		return nil, badRequest("body kosong")
	}
	t := s.tables[res.table]
	for k := range in {
		if k == "password" && res.table == "staff_users" {
			continue
		}
		col := database.Snake(k)
		if !t.has(col) || camel(col) != k || k == "id" || k == "createdAt" || k == "updatedAt" || slices.Contains(res.readonly, k) {
			return nil, badRequest("field %q tidak boleh dikirim", k)
		}
	}
	return in, nil
}

// write menyisipkan (insert=true) atau memperbarui hanya kolom yang dikirim. Konversi tipe dilakukan PostgreSQL.
func writeRow(ctx context.Context, tx pgx.Tx, table, id string, insert bool, body map[string]json.RawMessage) error {
	row := map[string]json.RawMessage{}
	var cols []string
	for k, v := range body {
		col := database.Snake(k)
		row[col] = v
		cols = append(cols, pgx.Identifier{col}.Sanitize())
	}
	slices.Sort(cols)
	payload, err := json.Marshal(row)
	if err != nil {
		return err
	}
	var sql string
	if insert {
		list := strings.Join(cols, ",")
		sql = fmt.Sprintf(`INSERT INTO %s (id,%s) SELECT $1::uuid,%s FROM jsonb_populate_record(NULL::%s,$2::jsonb)`, table, list, list, table)
	} else {
		set := make([]string, len(cols))
		for i, c := range cols {
			set[i] = c + "=r." + c
		}
		sql = fmt.Sprintf(`UPDATE %s t SET %s FROM jsonb_populate_record(NULL::%s,$2::jsonb) r WHERE t.id=$1`, table, strings.Join(set, ","), table)
	}
	tag, err := tx.Exec(ctx, sql, id, string(payload))
	if err == nil && tag.RowsAffected() == 0 {
		return errNotFound
	}
	return err
}

func (s *Server) getRow(ctx context.Context, q querier, t *table, id string) (json.RawMessage, error) {
	return jsonRow(ctx, q, "SELECT "+t.object("t")+" FROM "+t.name+" t WHERE t.id=$1", id)
}

// save menjalankan prepare, validasi, tulis, check, dan audit dalam satu transaksi.
func (s *Server) save(w http.ResponseWriter, r *http.Request, st staff, res resource, id string) error {
	body, err := s.body(w, r, res)
	if err != nil {
		return err
	}
	insert := id == ""
	t := s.tables[res.table]
	var out json.RawMessage
	err = s.tx(r.Context(), func(tx pgx.Tx) error {
		ctx := r.Context()
		if res.prepare != nil {
			if err := res.prepare(ctx, tx, st, id, body); err != nil {
				return err
			}
		}
		if err := t.validate(body); err != nil {
			return err
		}
		var before json.RawMessage
		action, rowID := "create", id
		if insert {
			rowID = newID()
		} else {
			action = "update"
			if before, err = jsonRow(ctx, tx, "SELECT "+t.object("t")+" FROM "+t.name+" t WHERE t.id=$1 FOR UPDATE", rowID); err != nil {
				return err
			}
		}
		if err := writeRow(ctx, tx, t.name, rowID, insert, body); err != nil {
			return err
		}
		if res.check != nil {
			if err := res.check(ctx, tx, st, rowID); err != nil {
				return err
			}
		}
		if out, err = s.getRow(ctx, tx, t, rowID); err != nil {
			return err
		}
		return audit(ctx, tx, st.ID, action, t.name, rowID, action+" "+res.path, map[string]any{"before": before, "after": out})
	})
	if err != nil {
		return err
	}
	status := 200
	if insert {
		status = 201
	}
	return reply(w, status, out)
}

func (s *Server) list(w http.ResponseWriter, r *http.Request, res resource) error {
	t := s.tables[res.table]
	where, args := []string{"true"}, []any{}
	// ?namaField=nilai menyaring dengan kesamaan.
	for k, v := range r.URL.Query() {
		if k == "limit" || k == "offset" {
			continue
		}
		col := database.Snake(k)
		if !t.has(col) || camel(col) != k {
			return badRequest("filter %q tidak dikenal", k)
		}
		args = append(args, v[0])
		where = append(where, "t."+pgx.Identifier{col}.Sanitize()+"::text=$"+strconv.Itoa(len(args)))
	}
	cond := strings.Join(where, " AND ")
	var total int
	if err := s.db.QueryRow(r.Context(), "SELECT count(*) FROM "+t.name+" t WHERE "+cond, args...).Scan(&total); err != nil {
		return err
	}
	limit, offset := page(r)
	rows, err := jsonRows(r.Context(), s.db, fmt.Sprintf("SELECT %s FROM %s t WHERE %s ORDER BY %s LIMIT %d OFFSET %d", t.object("t"), t.name, cond, res.order, limit, offset), args...)
	if err != nil {
		return err
	}
	return writeJSON(w, 200, map[string]any{"data": rows, "total": total})
}

func (s *Server) resourceRoutes() {
	for _, res := range resources() {
		base := "/v1/staff/" + res.path
		t := s.tables[res.table]
		s.staffOnly("GET "+base, func(w http.ResponseWriter, r *http.Request, _ staff) error { return s.list(w, r, res) }, res.read...)
		// Pesanan punya tampilan detail sendiri (orders.go).
		if res.table != "orders" {
			s.staffOnly("GET "+base+"/{id}", func(w http.ResponseWriter, r *http.Request, _ staff) error {
				id, err := pathID(r, "id")
				if err != nil {
					return err
				}
				out, err := s.getRow(r.Context(), s.db, t, id)
				if err != nil {
					return err
				}
				return reply(w, 200, out)
			}, res.read...)
		}
		if strings.Contains(res.ops, "c") {
			s.staffOnly("POST "+base, func(w http.ResponseWriter, r *http.Request, st staff) error { return s.save(w, r, st, res, "") }, res.write)
		}
		if strings.Contains(res.ops, "u") {
			s.staffOnly("PATCH "+base+"/{id}", func(w http.ResponseWriter, r *http.Request, st staff) error {
				id, err := pathID(r, "id")
				if err != nil {
					return err
				}
				return s.save(w, r, st, res, id)
			}, res.write)
		}
		if strings.Contains(res.ops, "d") {
			s.staffOnly("DELETE "+base+"/{id}", func(w http.ResponseWriter, r *http.Request, st staff) error {
				id, err := pathID(r, "id")
				if err != nil {
					return err
				}
				var before json.RawMessage
				err = s.tx(r.Context(), func(tx pgx.Tx) error {
					ctx := r.Context()
					if res.beforeDelete != nil {
						if err := res.beforeDelete(ctx, tx, id); err != nil {
							return err
						}
					}
					if before, err = s.getRow(ctx, tx, t, id); err != nil {
						return err
					}
					sql := "DELETE FROM " + t.name + " WHERE id=$1"
					if res.softDelete {
						sql = "UPDATE " + t.name + " SET deleted_at=now() WHERE id=$1 AND deleted_at IS NULL"
					}
					tag, err := tx.Exec(ctx, sql, id)
					if err != nil {
						return err
					}
					if tag.RowsAffected() == 0 {
						return errNotFound
					}
					if res.check != nil && res.table == "staff_roles" {
						if err := requireManager(ctx, tx); err != nil {
							return err
						}
					}
					return audit(ctx, tx, st.ID, "delete", t.name, id, "delete "+res.path, map[string]any{"before": before})
				})
				if err != nil {
					return err
				}
				if res.afterDelete != nil {
					res.afterDelete(s, before)
				}
				w.WriteHeader(204)
				return nil
			}, res.write)
		}
	}
}
