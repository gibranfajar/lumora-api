package api

// Tes integrasi. Butuh TEST_DATABASE_URL ke database berakhiran "_test"; isinya DIHAPUS tiap tes.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"lumora/internal/auth"
	"lumora/internal/database"
)

const password = "rahasia-tes-123"

type app struct {
	t     *testing.T
	s     *Server
	mu    sync.Mutex
	clock time.Time
}

func (a *app) now() time.Time { a.mu.Lock(); defer a.mu.Unlock(); return a.clock }
func (a *app) advance(d time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.clock = a.clock.Add(d)
}

func newApp(t *testing.T) *app {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL kosong")
	}
	ctx := context.Background()
	pool, err := database.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var name string
	if err := pool.QueryRow(ctx, `SELECT current_database()`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(name, "_test") {
		t.Fatalf("menolak menghapus database %q: nama harus berakhiran _test", name)
	}
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatal(err)
	}
	pool.Reset()
	if err := database.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	hash, _ := auth.HashPassword(password)
	if _, err := database.Seed(ctx, pool, hash); err != nil {
		t.Fatal(err)
	}
	a := &app{t: t, clock: time.Date(2026, 12, 9, 3, 0, 0, 0, time.UTC)}
	a.s, err = New(ctx, pool, Config{JWTSecret: []byte(strings.Repeat("j", 32)), WebhookSecret: []byte(strings.Repeat("w", 32)), Now: a.now, MediaDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

type result struct {
	status int
	data   json.RawMessage
	raw    string
}

func (r result) get(t *testing.T, out any) {
	t.Helper()
	if err := json.Unmarshal(r.data, out); err != nil {
		t.Fatalf("decode: %v dari %s", err, r.raw)
	}
}

func (a *app) send(method, path, token string, body []byte, header map[string]string) result {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	a.s.ServeHTTP(rec, req)
	var env struct{ Data json.RawMessage }
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	return result{rec.Code, env.Data, rec.Body.String()}
}

// call mengirim permintaan dan memastikan statusnya.
func (a *app) call(want int, method, path, token string, body any) result {
	a.t.Helper()
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	r := a.send(method, path, token, b, nil)
	if r.status != want {
		a.t.Fatalf("%s %s: status %d want %d: %s", method, path, r.status, want, r.raw)
	}
	return r
}

func (a *app) webhook(want int, reference, status string, amount int64) {
	a.t.Helper()
	body, _ := json.Marshal(map[string]any{"providerReference": reference, "status": status, "amount": amount})
	r := a.send("POST", "/v1/webhooks/payments", "", body, map[string]string{SignatureHeader: auth.HMACHex(a.s.cfg.WebhookSecret, body)})
	if r.status != want {
		a.t.Fatalf("webhook: status %d want %d: %s", r.status, want, r.raw)
	}
}

func (a *app) login(path, email string) string {
	a.t.Helper()
	var out struct{ Token string }
	a.call(200, "POST", path, "", map[string]string{"email": email, "password": password}).get(a.t, &out)
	return out.Token
}
func (a *app) staff(role string) string { return a.login("/v1/staff/auth/login", role+"@example.com") }

type obj = map[string]any

type orderOut struct {
	ID, Status                                   string
	GrandTotal, ItemsSubtotal, ShippingDiscount  int64
	VoucherDiscount, MemberDiscount, ShippingFee int64
	Items                                        []struct {
		ID, ProductID             string
		Quantity, DiscountPercent int
	}
	Payments []struct {
		ProviderReference, Status string
		Amount                    int64
	}
	Shipment       *struct{ Status string }
	ReturnRequests []struct{ ID, Status string }
	Refunds        []struct {
		ID, Status, Destination string
		Amount                  int64
	}
}

func order_(t *testing.T, r result) (o orderOut) { t.Helper(); r.get(t, &o); return o }

type buyer struct {
	token, address, method string
}

func (a *app) newBuyer(email string) buyer {
	a.t.Helper()
	var tok struct{ Token string }
	a.call(201, "POST", "/v1/auth/register", "", obj{"email": email, "password": password, "firstName": "Uji", "lastName": "Coba", "phone": "0812", "birthDate": "2000-01-01"}).get(a.t, &tok)
	var addr struct{ ID string }
	a.call(201, "POST", "/v1/me/addresses", tok.Token, obj{"label": "Rumah", "recipientName": "Uji", "phone": "0812", "street": "Jl. Uji 1", "district": "Beji", "city": "Depok", "province": "Jawa Barat", "postalCode": "16424"}).get(a.t, &addr)
	var methods []struct{ ID string }
	a.call(200, "GET", "/v1/shipping-methods", "", nil).get(a.t, &methods)
	return buyer{tok.Token, addr.ID, methods[0].ID}
}

// variant mencari varian berdasarkan slug produk dan ukuran.
func (a *app) variant(slug, size string) (id string, available int) {
	a.t.Helper()
	var p struct {
		Variants []struct {
			ID, Size  string
			Available int
		}
	}
	a.call(200, "GET", "/v1/products/"+slug, "", nil).get(a.t, &p)
	for _, v := range p.Variants {
		if v.Size == size {
			return v.ID, v.Available
		}
	}
	a.t.Fatalf("varian %s %s tidak ada", slug, size)
	return "", 0
}

func (b buyer) cart(variant string, qty int) obj {
	return obj{"items": []obj{{"variantId": variant, "quantity": qty}}, "addressId": b.address, "shippingMethodId": b.method, "paymentMethod": "qris"}
}

// invariants: aturan yang harus selalu benar setelah alur apa pun.
func (a *app) invariants() {
	a.t.Helper()
	checks := map[string]string{
		"stok ≠ buku besar": `SELECT count(*) FROM product_variants v WHERE
			stock_on_hand <> (SELECT coalesce(sum(on_hand_delta),0) FROM stock_movements m WHERE m.variant_id=v.id)
			OR stock_reserved <> (SELECT coalesce(sum(reserved_delta),0) FROM stock_movements m WHERE m.variant_id=v.id)`,
		"kredit ≠ buku besar":                  `SELECT count(*) FROM customers c WHERE store_credit_balance <> (SELECT coalesce(sum(amount),0) FROM store_credit_transactions t WHERE t.customer_id=c.id)`,
		"pengiriman tidak cocok dengan status": `SELECT count(*) FROM orders o WHERE (o.status IN ('packed','shipped','completed','return_requested','refunded')) <> EXISTS(SELECT 1 FROM shipments s WHERE s.order_id=o.id)`,
		"itemsSubtotal ≠ barang":               `SELECT count(*) FROM orders o WHERE items_subtotal <> (SELECT sum(line_total) FROM order_items i WHERE i.order_id=o.id)`,
	}
	for name, sql := range checks {
		var n int
		if err := a.s.db.QueryRow(context.Background(), sql).Scan(&n); err != nil {
			a.t.Fatal(err)
		}
		if n != 0 {
			a.t.Errorf("%s: %d baris", name, n)
		}
	}
}

// Setiap daftar staf dan toko harus sesuai skema JSON kontrak.
func TestResponsesMatchContractSchemas(t *testing.T) {
	a := newApp(t)
	admin := a.staff("superadmin")
	check := func(entity, path, token string) {
		var rows []map[string]any
		a.call(200, "GET", path, token, nil).get(t, &rows)
		schema, err := loadSchema(entity)
		if err != nil {
			t.Fatal(err)
		}
		resolved, err := schema.Resolve(nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if err := resolved.Validate(row); err != nil {
				t.Errorf("%s %s: %v", entity, path, err)
				return
			}
		}
	}
	seen := 0
	for _, res := range resources() {
		if res.table == "product_collections" {
			continue
		}
		check(camel(res.table), "/v1/staff/"+res.path+"?limit=200", admin)
		seen++
	}
	if seen < 40 {
		t.Errorf("hanya %d resource diperiksa", seen)
	}
	for _, c := range storefront {
		check(camel(c.table), "/v1/"+c.path, "")
	}
	r := a.call(200, "GET", "/v1/products?category=men&limit=100", "", nil)
	if strings.Contains(r.raw, `"cost"`) || strings.Contains(r.raw, "passwordHash") {
		t.Error("data internal bocor di katalog")
	}
	for _, path := range []string{"/v1/products?collection=linen&q=tee&featured=false&sort=price_asc", "/v1/settings", "/v1/pages/about", "/v1/products/heart-print-tee/reviews", "/health"} {
		a.call(200, "GET", path, "", nil)
	}
	for _, path := range []string{"/v1/staff/dashboard", "/v1/staff/reports/sales?from=2026-06-01&to=2026-12-31", "/v1/staff/me"} {
		a.call(200, "GET", path, admin, nil)
	}
	a.invariants()
}

func TestOrderLifecycle(t *testing.T) {
	a := newApp(t)
	b := a.newBuyer("beli@example.com")
	warehouse, finance := a.staff("warehouse"), a.staff("cs")
	vid, before := a.variant("utility-chore-jacket", "M")

	// Flash sale 15% untuk jaket ini sedang aktif.
	q := order_(t, a.call(200, "POST", "/v1/me/checkout/quote", b.token, b.cart(vid, 1)))
	if q.ItemsSubtotal != 585650 {
		t.Fatalf("flash sale: subtotal %d", q.ItemsSubtotal)
	}
	vid, before = a.variant("archive-patch-hoodie", "M")
	o := order_(t, a.call(201, "POST", "/v1/me/orders", b.token, b.cart(vid, 2)))
	if o.Status != "pending_payment" || o.ItemsSubtotal != 1_098_000 || o.ShippingDiscount != o.ShippingFee || o.GrandTotal != 1_098_000 {
		t.Fatalf("pesanan baru: %+v", o)
	}
	if _, now := a.variant("archive-patch-hoodie", "M"); now != before-2 {
		t.Fatalf("stok tidak ditahan: %d -> %d", before, now)
	}
	pay := o.Payments[0]
	a.webhook(422, pay.ProviderReference, "paid", pay.Amount-1)
	a.webhook(200, pay.ProviderReference, "paid", pay.Amount)
	a.webhook(200, pay.ProviderReference, "paid", pay.Amount) // idempoten
	a.send("POST", "/v1/webhooks/payments", "", []byte(`{}`), nil)

	base := "/v1/staff/orders/" + o.ID
	a.call(403, "POST", base+"/ship", finance, obj{"trackingNumber": "X1"})
	a.call(401, "POST", base+"/ship", b.token, obj{"trackingNumber": "X1"})
	a.call(409, "POST", base+"/complete", warehouse, nil)
	a.call(200, "POST", base+"/ship", warehouse, obj{"trackingNumber": "X1"})
	a.call(409, "POST", "/v1/me/orders/"+o.ID+"/cancel", b.token, nil)
	a.call(200, "POST", base+"/deliver", warehouse, nil)
	a.advance(25 * time.Hour)
	warehouse, finance = a.staff("warehouse"), a.staff("cs")
	b.token = a.login("/v1/auth/login", "beli@example.com")
	if err := a.s.CompleteDelivered(context.Background()); err != nil {
		t.Fatal(err)
	}
	o = order_(t, a.call(200, "GET", "/v1/me/orders/"+o.ID, b.token, nil))
	if o.Status != "completed" || o.Shipment.Status != "delivered" {
		t.Fatalf("setelah selesai: %+v", o)
	}

	// Belanja 1.098.000 menaikkan level ke silver (5%).
	q = order_(t, a.call(200, "POST", "/v1/me/checkout/quote", b.token, b.cart(vid, 1)))
	if q.MemberDiscount != 27450 {
		t.Fatalf("diskon member %d", q.MemberDiscount)
	}

	a.call(201, "POST", "/v1/me/reviews", b.token, obj{"orderItemId": o.Items[0].ID, "rating": 5, "comment": "Bagus"})
	a.call(409, "POST", "/v1/me/reviews", b.token, obj{"orderItemId": o.Items[0].ID, "rating": 4, "comment": "Lagi"})
	a.call(201, "POST", "/v1/me/tickets", b.token, obj{"subject": "Tanya", "message": "Halo", "orderId": o.ID})

	o = order_(t, a.call(201, "POST", "/v1/me/orders/"+o.ID+"/returns", b.token, obj{"reason": "Ukuran", "resolution": "exchange"}))
	ret := o.ReturnRequests[0].ID
	a.call(422, "POST", "/v1/staff/returns/"+ret+"/decide", finance, obj{"approve": true})
	a.call(409, "POST", "/v1/staff/returns/"+ret+"/receive", finance, nil)
	a.call(200, "POST", "/v1/staff/returns/"+ret+"/decide", finance, obj{"approve": true, "resolution": "store_credit"})
	o = order_(t, a.call(200, "POST", "/v1/staff/returns/"+ret+"/receive", finance, nil))
	if o.Status != "refunded" || o.Refunds[0].Amount != 1_098_000 || o.Refunds[0].Status != "paid" {
		t.Fatalf("retur: %+v", o)
	}
	var me struct{ StoreCreditBalance int64 }
	a.call(200, "GET", "/v1/me", b.token, nil).get(t, &me)
	if me.StoreCreditBalance != 1_098_000 {
		t.Fatalf("kredit toko %d", me.StoreCreditBalance)
	}
	a.invariants()

	// Kredit toko hangus setelah masa berlaku.
	a.advance(200 * 24 * time.Hour)
	for range 2 {
		if err := a.s.ExpireStoreCredit(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	b.token = a.login("/v1/auth/login", "beli@example.com")
	a.call(200, "GET", "/v1/me", b.token, nil).get(t, &me)
	if me.StoreCreditBalance != 0 {
		t.Fatalf("kredit belum hangus: %d", me.StoreCreditBalance)
	}
	a.invariants()
}

func TestCancelExpireAndVoucher(t *testing.T) {
	a := newApp(t)
	b := a.newBuyer("batal@example.com")
	finance := a.staff("cs")
	vid, before := a.variant("raglan-boxy-crop-tee", "S")

	cart := b.cart(vid, 1)
	cart["voucherCode"] = "dv-f140"
	o := order_(t, a.call(201, "POST", "/v1/me/orders", b.token, cart))
	if o.VoucherDiscount != 49750 {
		t.Fatalf("voucher %d", o.VoucherDiscount)
	}
	a.call(422, "POST", "/v1/me/orders", b.token, cart) // bukan pembelian pertama lagi

	// Dibayar lalu dibatalkan: refund penuh, stok kembali.
	a.webhook(200, o.Payments[0].ProviderReference, "paid", o.GrandTotal)
	o = order_(t, a.call(200, "POST", "/v1/me/orders/"+o.ID+"/cancel", b.token, nil))
	if o.Status != "cancelled" || o.Payments[0].Status != "refunded" || o.Refunds[0].Amount != o.GrandTotal || o.Shipment != nil {
		t.Fatalf("batal setelah bayar: %+v", o)
	}
	a.call(200, "POST", "/v1/staff/refunds/"+o.Refunds[0].ID+"/process", finance, obj{"status": "paid"})
	a.call(409, "POST", "/v1/staff/refunds/"+o.Refunds[0].ID+"/process", finance, obj{"status": "paid"})

	// Percobaan bayar kedua, lalu kedaluwarsa.
	o = order_(t, a.call(201, "POST", "/v1/me/orders", b.token, b.cart(vid, 3)))
	a.webhook(200, o.Payments[0].ProviderReference, "failed", o.GrandTotal)
	o = order_(t, a.call(201, "POST", "/v1/me/orders/"+o.ID+"/payments", b.token, obj{"paymentMethod": "card"}))
	if len(o.Payments) != 2 {
		t.Fatalf("pembayaran: %+v", o.Payments)
	}
	a.advance(25 * time.Hour)
	if err := a.s.ExpireOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	b.token = a.login("/v1/auth/login", "batal@example.com")
	last := o.Payments[1]
	o = order_(t, a.call(200, "GET", "/v1/me/orders/"+o.ID, b.token, nil))
	if o.Status != "cancelled" {
		t.Fatalf("tidak kedaluwarsa: %s", o.Status)
	}
	if _, now := a.variant("raglan-boxy-crop-tee", "S"); now != before {
		t.Fatalf("stok tidak kembali: %d -> %d", before, now)
	}
	// Uang yang masuk terlambat dikembalikan.
	a.webhook(200, last.ProviderReference, "paid", last.Amount)
	o = order_(t, a.call(200, "GET", "/v1/me/orders/"+o.ID, b.token, nil))
	if o.Status != "cancelled" || len(o.Refunds) != 1 {
		t.Fatalf("pembayaran terlambat: %+v", o)
	}
	// Orang lain tidak bisa melihat pesanan ini.
	other := a.newBuyer("lain@example.com")
	a.call(404, "GET", "/v1/me/orders/"+o.ID, other.token, nil)
	a.call(404, "POST", "/v1/me/orders/"+o.ID+"/cancel", other.token, nil)
	a.invariants()

	// Pesanan contoh yang menunggu bayar (tanpa order_checkouts) tetap bisa dibayar.
	rows, err := jsonRows(context.Background(), a.s.db, `SELECT jsonb_build_object('ref',p.provider_reference,'amount',p.amount) FROM payments p
		JOIN orders o ON o.id=p.order_id WHERE o.status='pending_payment' AND p.status='pending'`)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		var p struct {
			Ref    string
			Amount int64
		}
		_ = json.Unmarshal(row, &p)
		a.webhook(200, p.Ref, "paid", p.Amount)
	}
	a.invariants()
}

func TestNoOversellUnderConcurrency(t *testing.T) {
	a := newApp(t)
	vid, available := a.variant("washed-cropped-trucker", "XS")
	warehouse := a.staff("warehouse")
	a.call(201, "POST", "/v1/staff/inventory/movements", warehouse, obj{"variantId": vid, "type": "adjustment", "quantity": 1 - available, "reason": "tes"})
	buyers := make([]buyer, 8)
	for i := range buyers {
		buyers[i] = a.newBuyer(fmt.Sprintf("rebut%d@example.com", i))
	}
	var wg sync.WaitGroup
	status := make(chan int, len(buyers))
	for _, b := range buyers {
		wg.Go(func() {
			body, _ := json.Marshal(b.cart(vid, 1))
			status <- a.send("POST", "/v1/me/orders", b.token, body, nil).status
		})
	}
	wg.Wait()
	close(status)
	got := map[int]int{}
	for s := range status {
		got[s]++
	}
	if got[201] != 1 || got[409] != len(buyers)-1 {
		t.Fatalf("hasil: %v", got)
	}
	a.invariants()
}

func TestBackofficeCRUDAndPermissions(t *testing.T) {
	a := newApp(t)
	admin, warehouse := a.staff("superadmin"), a.staff("warehouse")
	var cats []struct {
		ID       string
		ParentID *string
	}
	a.call(200, "GET", "/v1/staff/categories", admin, nil).get(t, &cats)
	var sub string
	for _, c := range cats {
		if c.ParentID != nil {
			sub = c.ID
		}
	}
	product := obj{"sku": "NEW1", "slug": "baru", "name": "Baru", "categoryId": sub, "color": "Hitam", "description": obj{"id": "a", "en": "b"},
		"price": 100000, "weightGram": 100, "imagePrimary": "x.webp", "status": "active"}
	a.call(403, "POST", "/v1/staff/products", warehouse, product)
	var p struct{ ID string }
	a.call(201, "POST", "/v1/staff/products", admin, product).get(t, &p)
	a.call(409, "POST", "/v1/staff/products", admin, product)
	a.call(200, "PATCH", "/v1/staff/products/"+p.ID, admin, obj{"discountPercent": 20})
	a.call(422, "PATCH", "/v1/staff/products/"+p.ID, admin, obj{"discountPercent": 101})
	a.call(422, "PATCH", "/v1/staff/products/"+p.ID, admin, obj{"description": obj{"id": "tanpa en"}})
	a.call(400, "PATCH", "/v1/staff/products/"+p.ID, admin, obj{"id": p.ID})
	a.call(400, "PATCH", "/v1/staff/products/"+p.ID, admin, obj{"tidakAda": 1})
	var v struct{ ID string }
	a.call(400, "POST", "/v1/staff/product-variants", admin, obj{"productId": p.ID, "size": "M", "sku": "NEW1-M", "stockOnHand": 99})
	a.call(201, "POST", "/v1/staff/product-variants", admin, obj{"productId": p.ID, "size": "M", "sku": "NEW1-M"}).get(t, &v)
	a.call(201, "POST", "/v1/staff/inventory/movements", warehouse, obj{"variantId": v.ID, "type": "receipt", "quantity": 5, "reason": "masuk"})
	a.call(409, "POST", "/v1/staff/inventory/movements", warehouse, obj{"variantId": v.ID, "type": "damage", "quantity": 6, "reason": "rusak"})
	a.call(204, "DELETE", "/v1/staff/products/"+p.ID, admin, nil)
	a.call(404, "GET", "/v1/products/baru", "", nil)

	a.call(422, "POST", "/v1/staff/vouchers", admin, obj{"code": "x", "title": obj{"id": "a", "en": "b"}, "discountType": "percent", "value": 200, "startsAt": "2026-01-01T00:00:00Z", "endsAt": "2027-01-01T00:00:00Z"})

	var roles []struct{ ID, Code string }
	a.call(200, "GET", "/v1/staff/staff-roles", admin, nil).get(t, &roles)
	var cs string
	for _, r := range roles {
		switch r.Code {
		case "cs":
			cs = r.ID
		}
	}
	var u struct{ ID string }
	r := a.call(201, "POST", "/v1/staff/staff-users", admin, obj{"email": "Baru@Example.com", "name": "Baru", "roleId": cs, "password": password})
	r.get(t, &u)
	if strings.Contains(r.raw, "passwordHash") {
		t.Error("hash bocor")
	}
	baru := a.login("/v1/staff/auth/login", "baru@example.com")
	a.call(200, "GET", "/v1/staff/orders", baru, nil)
	a.call(200, "PATCH", "/v1/staff/staff-users/"+u.ID, admin, obj{"isActive": false})
	a.call(401, "GET", "/v1/staff/orders", baru, nil) // pencabutan berlaku seketika
	var me struct{ User struct{ ID string } }
	a.call(200, "GET", "/v1/staff/me", admin, nil).get(t, &me)
	a.call(409, "PATCH", "/v1/staff/staff-users/"+me.User.ID, admin, obj{"isActive": false})
	a.call(409, "PATCH", "/v1/staff/staff-users/"+me.User.ID, admin, obj{"roleId": cs})

	var logs []struct{ Action, Entity string }
	a.call(200, "GET", "/v1/staff/audit-logs?entity=products&limit=50", admin, nil).get(t, &logs)
	if len(logs) < 3 {
		t.Errorf("audit log produk: %d", len(logs))
	}
	for i := range 11 {
		want := 401
		if i == 10 {
			want = 429
		}
		a.call(want, "POST", "/v1/auth/login", "", obj{"email": "tebak@example.com", "password": "salah-salah"})
	}
	a.invariants()
}

func TestMyVouchers(t *testing.T) {
	a := newApp(t)
	b := a.newBuyer("voucher@example.com")
	a.call(401, "GET", "/v1/me/vouchers", "", nil)

	codes := func() []string {
		var rows []struct{ Code string }
		a.call(200, "GET", "/v1/me/vouchers", b.token, nil).get(t, &rows)
		out := make([]string, len(rows))
		for i, r := range rows {
			out[i] = r.Code
		}
		return out
	}
	if got := codes(); !slices.Contains(got, "DV-F140") {
		t.Fatalf("pelanggan baru harus melihat voucher pembelian pertama: %v", got)
	}

	// Setelah punya pesanan, voucher khusus pembelian pertama tidak lagi ditawarkan.
	vid, _ := a.variant("raglan-boxy-crop-tee", "S")
	a.call(201, "POST", "/v1/me/orders", b.token, b.cart(vid, 1))
	if got := codes(); slices.Contains(got, "DV-F140") {
		t.Fatalf("DV-F140 seharusnya hilang: %v", got)
	}
}
