package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/mail"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"lumora/internal/auth"
	"lumora/internal/rules"
)

func cleanEmail(raw string) (string, error) {
	email := strings.ToLower(strings.TrimSpace(raw))
	a, err := mail.ParseAddress(email)
	if err != nil || a.Address != email || len(email) > 254 {
		return "", invalid("email tidak valid")
	}
	return email, nil
}

func required(fields map[string]*string) error {
	for name, v := range fields {
		*v = strings.TrimSpace(*v)
		if *v == "" {
			return invalid("%s wajib diisi", name)
		}
		if len(*v) > 4000 {
			return invalid("%s terlalu panjang", name)
		}
	}
	return nil
}

// checkAge menerapkan usia minimal dari storeSettings bila tanggal lahir diisi.
func (s *Server) checkAge(ctx context.Context, birthDate *string) error {
	if birthDate == nil {
		return nil
	}
	born, err := time.Parse(time.DateOnly, *birthDate)
	if err != nil {
		return invalid("birthDate harus berformat YYYY-MM-DD")
	}
	var minAge int
	if err := s.db.QueryRow(ctx, `SELECT min_age FROM store_settings`).Scan(&minAge); err != nil {
		return err
	}
	if born.AddDate(minAge, 0, 0).After(s.now()) {
		return invalid("usia minimal %d tahun", minAge)
	}
	return nil
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Email          string  `json:"email"`
		Password       string  `json:"password"`
		FirstName      string  `json:"firstName"`
		LastName       string  `json:"lastName"`
		Phone          string  `json:"phone"`
		BirthDate      *string `json:"birthDate"`
		MarketingOptIn bool    `json:"marketingOptIn"`
	}
	if err := decode(w, r, &in); err != nil {
		return err
	}
	if !s.logins.allow("register|"+s.clientIP(r), s.now()) {
		return fail(429, "too_many_requests", "terlalu banyak percobaan, coba lagi nanti")
	}
	email, err := cleanEmail(in.Email)
	if err != nil {
		return err
	}
	if err := required(map[string]*string{"firstName": &in.FirstName, "lastName": &in.LastName, "phone": &in.Phone}); err != nil {
		return err
	}
	if err := s.checkAge(r.Context(), in.BirthDate); err != nil {
		return err
	}
	hash, err := auth.HashPassword(in.Password)
	if err != nil {
		return invalid("%s", err)
	}
	id := newID()
	tag, err := s.db.Exec(r.Context(), `INSERT INTO customers (id,email,first_name,last_name,phone,birth_date,password_hash,tier_id,marketing_opt_in,last_login_at)
		SELECT $1,$2,$3,$4,$5,$6::date,$7,t.id,$8,$9 FROM member_tiers t ORDER BY t.min_spend LIMIT 1
		ON CONFLICT (email) DO NOTHING`, id, email, in.FirstName, in.LastName, in.Phone, in.BirthDate, hash, in.MarketingOptIn, s.now())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return conflict("email sudah terdaftar")
	}
	return reply(w, 201, s.token(auth.KindCustomer, id))
}

func (s *Server) login(kind, query, table string) handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		var in struct {
			Email    string `json:"email"`
			Password string `json:"password"`
		}
		if err := decode(w, r, &in); err != nil {
			return err
		}
		email := strings.ToLower(strings.TrimSpace(in.Email))
		if !s.logins.allow(s.clientIP(r)+"|"+email, s.now()) {
			return fail(429, "too_many_requests", "terlalu banyak percobaan, coba lagi nanti")
		}
		var id, hash string
		if err := s.db.QueryRow(r.Context(), query, email).Scan(&id, &hash); err != nil && err != pgx.ErrNoRows {
			return err
		}
		if !auth.CheckPassword(hash, in.Password) {
			return fail(401, "invalid_credentials", "email atau kata sandi salah")
		}
		if _, err := s.db.Exec(r.Context(), `UPDATE `+table+` SET last_login_at=$2 WHERE id=$1`, id, s.now()); err != nil {
			return err
		}
		if kind == auth.KindStaff {
			if err := audit(r.Context(), s.db, id, "login", "staff_users", id, "Login berhasil", nil); err != nil {
				return err
			}
		}
		return reply(w, 200, s.token(kind, id))
	}
}

var postalCode = regexp.MustCompile(`^[0-9]{5}$`)

type addressInput struct {
	Label         string `json:"label"`
	RecipientName string `json:"recipientName"`
	Phone         string `json:"phone"`
	Street        string `json:"street"`
	District      string `json:"district"`
	City          string `json:"city"`
	Province      string `json:"province"`
	PostalCode    string `json:"postalCode"`
	Country       string `json:"country"`
	IsDefault     bool   `json:"isDefault"`
}

func (a *addressInput) check() error {
	if a.Country == "" {
		a.Country = "Indonesia"
	}
	if err := required(map[string]*string{"label": &a.Label, "recipientName": &a.RecipientName, "phone": &a.Phone, "street": &a.Street,
		"district": &a.District, "city": &a.City, "province": &a.Province, "postalCode": &a.PostalCode}); err != nil {
		return err
	}
	if !postalCode.MatchString(a.PostalCode) {
		return invalid("postalCode harus 5 digit")
	}
	return nil
}

// saveAddress membuat (id kosong) atau mengganti alamat; tepat satu alamat utama per pelanggan.
func (s *Server) saveAddress(w http.ResponseWriter, r *http.Request, customerID, id string) error {
	var in addressInput
	if err := decode(w, r, &in); err != nil {
		return err
	}
	if err := in.check(); err != nil {
		return err
	}
	status := 200
	var out []byte
	err := s.tx(r.Context(), func(tx pgx.Tx) error {
		ctx := r.Context()
		if _, err := tx.Exec(ctx, `SELECT 1 FROM customers WHERE id=$1 FOR UPDATE`, customerID); err != nil {
			return err
		}
		var others int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM customer_addresses WHERE customer_id=$1 AND id IS DISTINCT FROM nullif($2,'')::uuid AND is_default`, customerID, id).Scan(&others); err != nil {
			return err
		}
		isDefault := in.IsDefault || others == 0
		if isDefault {
			if _, err := tx.Exec(ctx, `UPDATE customer_addresses SET is_default=false WHERE customer_id=$1 AND is_default`, customerID); err != nil {
				return err
			}
		}
		args := []any{customerID, in.Label, in.RecipientName, in.Phone, in.Street, in.District, in.City, in.Province, in.PostalCode, in.Country, isDefault}
		if id == "" {
			id, status = newID(), 201
			if _, err := tx.Exec(ctx, `INSERT INTO customer_addresses (customer_id,label,recipient_name,phone,street,district,city,province,postal_code,country,is_default,id)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, append(args, id)...); err != nil {
				return err
			}
		} else {
			tag, err := tx.Exec(ctx, `UPDATE customer_addresses SET label=$2,recipient_name=$3,phone=$4,street=$5,district=$6,city=$7,province=$8,postal_code=$9,country=$10,is_default=$11
				WHERE customer_id=$1 AND id=$12`, append(args, id)...)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return errNotFound
			}
		}
		var err error
		out, err = jsonRow(ctx, tx, "SELECT "+s.tables["customer_addresses"].object("t")+" FROM customer_addresses t WHERE t.id=$1", id)
		return err
	})
	if err != nil {
		return err
	}
	return reply(w, status, json.RawMessage(out))
}

// mine mendaftarkan GET daftar milik pelanggan.
func (s *Server) mine(path, table, order string, hide ...string) {
	t := s.tables[table]
	s.customer("GET /v1/me/"+path, func(w http.ResponseWriter, r *http.Request, id string) error {
		limit, offset := page(r)
		rows, err := jsonRows(r.Context(), s.db, "SELECT "+t.object("t", hide...)+" FROM "+t.name+" t WHERE t.customer_id=$1 ORDER BY "+order+" LIMIT $2 OFFSET $3", id, limit, offset)
		if err != nil {
			return err
		}
		return reply(w, 200, rows)
	})
}

func (s *Server) accountRoutes() {
	profile := func(w http.ResponseWriter, r *http.Request, id string) error {
		row, err := jsonRow(r.Context(), s.db, "SELECT "+s.tables["customers"].object("t")+" FROM customers t WHERE t.id=$1", id)
		if err != nil {
			return err
		}
		return reply(w, 200, row)
	}
	s.customer("GET /v1/me", profile)
	s.customer("PATCH /v1/me", func(w http.ResponseWriter, r *http.Request, id string) error {
		var in struct {
			FirstName      *string `json:"firstName"`
			LastName       *string `json:"lastName"`
			Phone          *string `json:"phone"`
			BirthDate      *string `json:"birthDate"`
			MarketingOptIn *bool   `json:"marketingOptIn"`
		}
		if err := decode(w, r, &in); err != nil {
			return err
		}
		for name, v := range map[string]*string{"firstName": in.FirstName, "lastName": in.LastName, "phone": in.Phone} {
			if v != nil && strings.TrimSpace(*v) == "" {
				return invalid("%s tidak boleh kosong", name)
			}
		}
		if err := s.checkAge(r.Context(), in.BirthDate); err != nil {
			return err
		}
		if _, err := s.db.Exec(r.Context(), `UPDATE customers SET first_name=coalesce($2,first_name), last_name=coalesce($3,last_name), phone=coalesce($4,phone),
			birth_date=coalesce($5::date,birth_date), marketing_opt_in=coalesce($6,marketing_opt_in) WHERE id=$1`,
			id, in.FirstName, in.LastName, in.Phone, in.BirthDate, in.MarketingOptIn); err != nil {
			return err
		}
		return profile(w, r, id)
	})
	s.customer("PUT /v1/me/password", func(w http.ResponseWriter, r *http.Request, id string) error {
		var in struct {
			CurrentPassword string `json:"currentPassword"`
			NewPassword     string `json:"newPassword"`
		}
		if err := decode(w, r, &in); err != nil {
			return err
		}
		if !s.logins.allow("password|"+id, s.now()) {
			return fail(429, "too_many_requests", "terlalu banyak percobaan, coba lagi nanti")
		}
		var hash string
		if err := s.db.QueryRow(r.Context(), `SELECT coalesce(password_hash,'') FROM customers WHERE id=$1`, id).Scan(&hash); err != nil {
			return err
		}
		if !auth.CheckPassword(hash, in.CurrentPassword) {
			return invalid("kata sandi lama salah")
		}
		newHash, err := auth.HashPassword(in.NewPassword)
		if err != nil {
			return invalid("%s", err)
		}
		if _, err := s.db.Exec(r.Context(), `UPDATE customers SET password_hash=$2 WHERE id=$1`, id, newHash); err != nil {
			return err
		}
		// Kode reset yang belum dipakai tidak boleh menimpa kata sandi baru.
		if _, err := s.db.Exec(r.Context(), `UPDATE password_resets SET expires_at=sent_at WHERE customer_id=$1`, id); err != nil {
			return err
		}
		w.WriteHeader(204)
		return nil
	})

	s.mine("addresses", "customer_addresses", "t.is_default DESC, t.created_at")
	s.customer("POST /v1/me/addresses", func(w http.ResponseWriter, r *http.Request, cid string) error {
		return s.saveAddress(w, r, cid, "")
	})
	s.customer("PUT /v1/me/addresses/{id}", func(w http.ResponseWriter, r *http.Request, cid string) error {
		id, err := pathID(r, "id")
		if err != nil {
			return err
		}
		return s.saveAddress(w, r, cid, id)
	})
	s.customer("DELETE /v1/me/addresses/{id}", func(w http.ResponseWriter, r *http.Request, cid string) error {
		id, err := pathID(r, "id")
		if err != nil {
			return err
		}
		err = s.tx(r.Context(), func(tx pgx.Tx) error {
			var wasDefault bool
			if err := tx.QueryRow(r.Context(), `DELETE FROM customer_addresses WHERE id=$1 AND customer_id=$2 RETURNING is_default`, id, cid).Scan(&wasDefault); err != nil {
				return err
			}
			if wasDefault {
				_, err := tx.Exec(r.Context(), `UPDATE customer_addresses SET is_default=true WHERE id=(SELECT id FROM customer_addresses WHERE customer_id=$1 ORDER BY created_at LIMIT 1)`, cid)
				return err
			}
			return nil
		})
		if err != nil {
			return err
		}
		w.WriteHeader(204)
		return nil
	})

	s.mine("wishlist", "wishlist_items", "t.created_at DESC")
	s.customer("PUT /v1/me/wishlist/{productId}", func(w http.ResponseWriter, r *http.Request, cid string) error {
		pid, err := pathID(r, "productId")
		if err != nil {
			return err
		}
		var found bool
		if err := s.db.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM products WHERE id=$1 AND status='active' AND deleted_at IS NULL)`, pid).Scan(&found); err != nil {
			return err
		}
		if !found {
			return errNotFound
		}
		if _, err := s.db.Exec(r.Context(), `INSERT INTO wishlist_items (customer_id,product_id) VALUES ($1,$2) ON CONFLICT DO NOTHING`, cid, pid); err != nil {
			return err
		}
		w.WriteHeader(204)
		return nil
	})
	s.customer("DELETE /v1/me/wishlist/{productId}", func(w http.ResponseWriter, r *http.Request, cid string) error {
		pid, err := pathID(r, "productId")
		if err != nil {
			return err
		}
		if _, err := s.db.Exec(r.Context(), `DELETE FROM wishlist_items WHERE customer_id=$1 AND product_id=$2`, cid, pid); err != nil {
			return err
		}
		w.WriteHeader(204)
		return nil
	})

	s.mine("store-credit", "store_credit_transactions", "t.created_at DESC")
	// Voucher yang masih bisa dipakai pelanggan ini: aktif, dalam periode, kuota tersisa,
	// batas per pelanggan belum tercapai, dan sesuai audiens (semua / pembelian pertama / level member).
	s.customer("GET /v1/me/vouchers", func(w http.ResponseWriter, r *http.Request, id string) error {
		ctx := r.Context()
		tiers, err := memberTiers(ctx, s.db)
		if err != nil {
			return err
		}
		var spend int64
		if err := s.db.QueryRow(ctx, spendSQL, id, time.Now()).Scan(&spend); err != nil {
			return err
		}
		tier := rules.TierFor(spend, tiers)
		t := s.tables["vouchers"]
		rows, err := jsonRows(ctx, s.db, `SELECT `+t.object("t")+` FROM vouchers t
			WHERE t.is_active AND now() BETWEEN t.starts_at AND t.ends_at
			AND (t.audience='all'
				OR (t.audience='tier' AND t.tier_id=$2)
				OR (t.audience='first_order' AND NOT EXISTS (SELECT 1 FROM orders WHERE customer_id=$1)))
			AND (t.quota IS NULL OR t.quota > (SELECT count(*) FROM voucher_redemptions r JOIN orders o ON o.id=r.order_id AND o.status<>'cancelled' WHERE r.voucher_id=t.id))
			AND t.per_customer_limit > (SELECT count(*) FROM voucher_redemptions r JOIN orders o ON o.id=r.order_id AND o.status<>'cancelled' WHERE r.voucher_id=t.id AND r.customer_id=$1)
			ORDER BY t.ends_at`, id, tier.ID)
		if err != nil {
			return err
		}
		return reply(w, 200, rows)
	})
	s.mine("reviews", "reviews", "t.created_at DESC")
	s.mine("tickets", "support_tickets", "t.created_at DESC", "assignedToId")

	s.customer("POST /v1/me/reviews", func(w http.ResponseWriter, r *http.Request, cid string) error {
		var in struct {
			OrderItemID string `json:"orderItemId"`
			Rating      int    `json:"rating"`
			Comment     string `json:"comment"`
		}
		if err := decode(w, r, &in); err != nil {
			return err
		}
		if err := required(map[string]*string{"orderItemId": &in.OrderItemID, "comment": &in.Comment}); err != nil {
			return err
		}
		if in.Rating < 1 || in.Rating > 5 {
			return invalid("rating harus 1 sampai 5")
		}
		var out []byte
		err := s.tx(r.Context(), func(tx pgx.Tx) error {
			var productID string
			var done, reviewed bool
			err := tx.QueryRow(r.Context(), `SELECT i.product_id, o.status='completed', EXISTS(SELECT 1 FROM reviews WHERE order_item_id=i.id)
				FROM order_items i JOIN orders o ON o.id=i.order_id WHERE i.id=$1 AND o.customer_id=$2 FOR UPDATE OF i`, in.OrderItemID, cid).Scan(&productID, &done, &reviewed)
			if err != nil {
				return err
			}
			if !done {
				return conflict("ulasan hanya untuk barang di pesanan yang sudah selesai")
			}
			if reviewed {
				return conflict("barang ini sudah diulas")
			}
			t := s.tables["reviews"]
			out, err = jsonRow(r.Context(), tx, "INSERT INTO reviews AS t (id,product_id,customer_id,order_item_id,rating,comment) VALUES ($1,$2,$3,$4,$5,$6) RETURNING "+t.object("t"),
				newID(), productID, cid, in.OrderItemID, in.Rating, in.Comment)
			return err
		})
		if err != nil {
			return err
		}
		return reply(w, 201, json.RawMessage(out))
	})

	s.customer("POST /v1/me/tickets", func(w http.ResponseWriter, r *http.Request, cid string) error {
		var in struct {
			Subject string  `json:"subject"`
			Message string  `json:"message"`
			OrderID *string `json:"orderId"`
		}
		if err := decode(w, r, &in); err != nil {
			return err
		}
		if err := required(map[string]*string{"subject": &in.Subject, "message": &in.Message}); err != nil {
			return err
		}
		var out []byte
		err := s.tx(r.Context(), func(tx pgx.Tx) error {
			ctx := r.Context()
			if in.OrderID != nil {
				var ok bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM orders WHERE id=$1 AND customer_id=$2)`, *in.OrderID, cid).Scan(&ok); err != nil {
					return err
				}
				if !ok {
					return errNotFound
				}
			}
			// Kunci agar nomor tiket tidak ganda.
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7002)`); err != nil {
				return err
			}
			t := s.tables["support_tickets"]
			var err error
			out, err = jsonRow(ctx, tx, `INSERT INTO support_tickets AS t (id,ticket_number,customer_id,order_id,subject,message)
				SELECT $1, 'TK-' || (coalesce(max(substring(ticket_number from '[0-9]+')::bigint),1000)+1), $2, $3, $4, $5 FROM support_tickets
				RETURNING `+t.object("t"), newID(), cid, in.OrderID, in.Subject, in.Message)
			return err
		})
		if err != nil {
			return err
		}
		return reply(w, 201, json.RawMessage(out))
	})
}
