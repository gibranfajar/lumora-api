package api

// Tes push notification memakai server Expo tiruan.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"lumora/internal/expo"
)

type fakeExpo struct {
	mu       sync.Mutex
	sent     []expo.Message
	dead     map[string]bool // token -> ditolak di tiket
	receipts map[string]string
	down     bool
}

func (f *fakeExpo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		w.WriteHeader(500)
		return
	}
	if r.URL.Path == "/getReceipts" {
		var in struct{ IDs []string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		out := map[string]any{}
		for _, id := range in.IDs {
			if code := f.receipts[id]; code != "" {
				out[id] = map[string]any{"status": "error", "details": map[string]string{"error": code}}
			} else {
				out[id] = map[string]any{"status": "ok"}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": out})
		return
	}
	var in []expo.Message
	_ = json.NewDecoder(r.Body).Decode(&in)
	var out []any
	for _, m := range in {
		if f.dead[m.To] {
			out = append(out, map[string]any{"status": "error", "details": map[string]string{"error": expo.DeviceNotRegistered}})
			continue
		}
		f.sent = append(f.sent, m)
		out = append(out, map[string]any{"status": "ok", "id": fmt.Sprintf("tiket-%d", len(f.sent))})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": out})
}

type inbox struct {
	ID, Title, Body string
	Data            map[string]any
	ReadAt          *time.Time
}

func TestPushNotifications(t *testing.T) {
	a := newApp(t)
	fake := &fakeExpo{dead: map[string]bool{}, receipts: map[string]string{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	a.s.cfg.Push = expo.New("")
	a.s.cfg.Push.URL = server.URL
	ctx := context.Background()

	count := func(sql string, args ...any) (n int) {
		t.Helper()
		if err := a.s.db.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// send mengosongkan antrean lalu mengembalikan judul yang baru diterima Expo.
	send := func() (titles []string) {
		t.Helper()
		before := len(fake.sent)
		if err := a.s.SendPush(ctx); err != nil {
			t.Fatal(err)
		}
		for _, m := range fake.sent[before:] {
			titles = append(titles, m.Title)
		}
		return titles
	}

	b := a.newBuyer("push@example.com")
	const phone, tablet = "ExponentPushToken[hp]", "ExpoPushToken[tablet]"
	register := func(want int, token, who, platform string) {
		t.Helper()
		a.call(want, "PUT", "/v1/me/push-tokens", who, obj{"token": token, "platform": platform})
	}
	register(401, phone, "", "android")
	register(422, "bukan-token", b.token, "android")
	register(422, phone, b.token, "web")
	register(204, phone, b.token, "android")
	register(204, phone, b.token, "android") // aman diulang
	register(204, tablet, b.token, "ios")

	vid, _ := a.variant("raglan-boxy-crop-tee", "S")
	o := order_(t, a.call(201, "POST", "/v1/me/orders", b.token, b.cart(vid, 1)))
	if got := send(); len(got) != 0 {
		t.Fatalf("belum dibayar sudah ada notifikasi: %v", got)
	}
	a.webhook(200, o.Payments[0].ProviderReference, "paid", o.GrandTotal)
	if got := send(); !slices.Equal(got, []string{"Pembayaran diterima", "Pembayaran diterima"}) {
		t.Fatalf("setelah bayar: %v", got)
	}
	msg := fake.sent[0]
	if msg.Data["type"] != "order" || msg.Data["orderId"] != o.ID || msg.Data["notificationId"] == nil || msg.Sound != "default" || !strings.Contains(msg.Body, "LMA-") {
		t.Fatalf("isi pesan: %+v", msg)
	}

	// Receipt baru diambil setelah 15 menit; perangkat yang hilang dibuang.
	fake.receipts["tiket-2"] = expo.DeviceNotRegistered
	if err := a.s.CheckPushReceipts(ctx); err != nil || count(`SELECT count(*) FROM push_queue`) != 2 {
		t.Fatalf("receipt terlalu cepat: %v", err)
	}
	a.advance(pushReceiptWait)
	if err := a.s.CheckPushReceipts(ctx); err != nil {
		t.Fatal(err)
	}
	if count(`SELECT count(*) FROM push_queue`) != 0 || count(`SELECT count(*) FROM push_tokens`) != 1 {
		t.Fatal("receipt tidak diproses")
	}

	// Expo gangguan: antrean dicoba lagi setelah jeda.
	warehouse := a.staff("warehouse")
	a.call(200, "POST", "/v1/staff/orders/"+o.ID+"/ship", warehouse, obj{"trackingNumber": "RESI-1"})
	fake.down = true
	if err := a.s.SendPush(ctx); err == nil {
		t.Fatal("gangguan harus dilaporkan")
	}
	fake.down = false
	if got := send(); len(got) != 0 {
		t.Fatalf("belum waktunya diulang: %v", got)
	}
	a.advance(time.Minute)
	if got := send(); !slices.Equal(got, []string{"Pesanan dikirim"}) {
		t.Fatalf("ulang: %v", got)
	}
	a.call(200, "POST", "/v1/staff/orders/"+o.ID+"/deliver", warehouse, nil)
	if got := send(); !slices.Equal(got, []string{"Pesanan sampai"}) {
		t.Fatalf("sampai: %v", got)
	}
	a.call(200, "POST", "/v1/me/orders/"+o.ID+"/confirm-received", b.token, nil)
	if got := send(); len(got) != 0 {
		t.Fatalf("aksi pembeli sendiri tidak perlu notifikasi: %v", got)
	}

	// Batal oleh pembeli tidak dikabari; kedaluwarsa dikabari.
	mine := order_(t, a.call(201, "POST", "/v1/me/orders", b.token, b.cart(vid, 1)))
	a.call(200, "POST", "/v1/me/orders/"+mine.ID+"/cancel", b.token, nil)
	a.call(201, "POST", "/v1/me/orders", b.token, b.cart(vid, 1))
	a.advance(25 * time.Hour)
	if err := a.s.ExpireOrders(ctx); err != nil {
		t.Fatal(err)
	}
	if got := send(); !slices.Equal(got, []string{"Pesanan dibatalkan"}) {
		t.Fatalf("kedaluwarsa: %v", got)
	}
	b.token = a.login("/v1/auth/login", "push@example.com")

	// Riwayat untuk layar notifikasi.
	var list []inbox
	r := a.call(200, "GET", "/v1/me/notifications", b.token, nil)
	r.get(t, &list)
	if len(list) != 4 || list[0].Title != "Pesanan dibatalkan" || list[0].ReadAt != nil || !strings.Contains(r.raw, `"unread":4`) {
		t.Fatalf("riwayat: %s", r.raw)
	}
	a.call(204, "POST", "/v1/me/notifications/read", b.token, nil)
	if r := a.call(200, "GET", "/v1/me/notifications", b.token, nil); !strings.Contains(r.raw, `"unread":0`) {
		t.Fatalf("belum terbaca: %s", r.raw)
	}

	// Perangkat pindah akun: antrean lama ikut dibuang. Logout menghapus token sendiri saja.
	other := a.newBuyer("lain@example.com")
	if _, err := a.s.db.Exec(ctx, `UPDATE push_queue SET next_attempt_at=created_at`); err != nil {
		t.Fatal(err)
	}
	a.call(201, "POST", "/v1/me/orders", b.token, b.cart(vid, 1))
	a.advance(25 * time.Hour)
	if err := a.s.ExpireOrders(ctx); err != nil {
		t.Fatal(err)
	}
	b.token = a.login("/v1/auth/login", "push@example.com")
	other.token = a.login("/v1/auth/login", "lain@example.com")
	register(204, phone, other.token, "android")
	if got := send(); len(got) != 0 {
		t.Fatalf("notifikasi pemilik lama terkirim: %v", got)
	}
	a.call(204, "DELETE", "/v1/me/push-tokens", b.token, obj{"token": phone})
	if count(`SELECT count(*) FROM push_tokens`) != 1 {
		t.Fatal("token orang lain terhapus")
	}

	// Kampanye: hanya yang setuju promosi, sekali saja, dan jadwal basi tidak dikirim.
	if _, err := a.s.db.Exec(ctx, `UPDATE customers SET marketing_opt_in = (email='lain@example.com')`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.Exec(ctx, `UPDATE notification_campaigns SET status='cancelled' WHERE status='scheduled'`); err != nil {
		t.Fatal(err)
	}
	staff := a.staff("superadmin")
	campaign := func(title, audience string, at time.Time) {
		t.Helper()
		a.call(201, "POST", "/v1/staff/notification-campaigns", staff, obj{"title": title, "message": "Isi", "channel": "push", "audience": audience, "scheduledAt": at.Format(time.RFC3339), "status": "scheduled"})
	}
	campaign("Promo baru", "all", a.now().Add(-time.Minute))
	campaign("Promo basi", "all", a.now().Add(-25*time.Hour))
	campaign("Promo nanti", "all", a.now().Add(time.Hour))
	campaign("Khusus Gold", "gold_plus", a.now())
	campaign("Lama tak belanja", "inactive_90d", a.now())
	for range 2 {
		if err := a.s.SendCampaigns(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := send(); !slices.Equal(got, []string{"Promo baru"}) {
		t.Fatalf("kampanye: %v", got)
	}
	if n := count(`SELECT count(*) FROM notification_campaigns WHERE title IN ('Promo baru','Khusus Gold','Lama tak belanja') AND status='sent'`); n != 3 {
		t.Fatalf("status kampanye: %d", n)
	}

	// Token yang ditolak saat kirim langsung dibuang.
	fake.dead[phone] = true
	campaign("Lagi", "members", a.now())
	if err := a.s.SendCampaigns(ctx); err != nil {
		t.Fatal(err)
	}
	send()
	if count(`SELECT count(*) FROM push_tokens`) != 0 {
		t.Fatal("token mati tidak dibuang")
	}
	a.invariants()
}

func TestRupiah(t *testing.T) {
	for n, want := range map[int64]string{0: "Rp0", 999: "Rp999", 1000: "Rp1.000", 1250000: "Rp1.250.000"} {
		if got := rupiah(n); got != want {
			t.Errorf("%d = %s want %s", n, got, want)
		}
	}
}

func TestPromoNotifications(t *testing.T) {
	a := newApp(t) // jam tes: 10.00 WIB
	a.s.cfg.Push = expo.New("")
	ctx := context.Background()

	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := a.s.db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	announce := func() {
		t.Helper()
		if err := a.s.AnnouncePromos(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// settle melewati masa tunggu sejak promo dibuat.
	settle := func() {
		exec(`UPDATE flash_sales SET created_at=now()-interval '10 minutes'`)
		exec(`UPDATE vouchers SET created_at=now()-interval '10 minutes'`)
	}
	titles := func(who buyer) (out []string) {
		t.Helper()
		var rows []inbox
		a.call(200, "GET", "/v1/me/notifications", who.token, nil).get(t, &rows)
		for _, n := range rows {
			out = append(out, n.Title+" | "+n.Body)
		}
		slices.Sort(out)
		return out
	}
	announce() // promo data contoh diumumkan selagi belum ada penerima

	plain, gold, silent := a.newBuyer("promo@example.com"), a.newBuyer("gold@example.com"), a.newBuyer("diam@example.com")
	for _, who := range []buyer{plain, gold} {
		a.call(200, "PATCH", "/v1/me", who.token, obj{"marketingOptIn": true})
	}
	exec(`UPDATE customers SET tier_id=(SELECT id FROM member_tiers WHERE name='Gold') WHERE email='gold@example.com'`)

	var products []string
	rows, err := a.s.db.Query(ctx, `SELECT id::text FROM products WHERE status='active' AND deleted_at IS NULL AND discount_percent<50 ORDER BY slug LIMIT 2`)
	if err != nil {
		t.Fatal(err)
	}
	if products, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil || len(products) != 2 {
		t.Fatalf("produk: %v %v", products, err)
	}
	var goldTier string
	if err := a.s.db.QueryRow(ctx, `SELECT id::text FROM member_tiers WHERE name='Gold'`).Scan(&goldTier); err != nil {
		t.Fatal(err)
	}

	manager := a.staff("manager")
	at := func(d time.Duration) string { return a.now().Add(d).Format(time.RFC3339) }
	name := obj{"id": "Akhir Tahun", "en": "Year End"}
	for _, p := range products {
		a.call(201, "POST", "/v1/staff/flash-sales", manager, obj{"name": name, "productId": p, "discountPercent": 50, "stockLimit": 10, "startsAt": at(-time.Hour), "endsAt": at(48 * time.Hour)})
	}
	voucher := func(code, audience string, tier any, starts time.Duration) {
		t.Helper()
		a.call(201, "POST", "/v1/staff/vouchers", manager, obj{"code": code, "title": obj{"id": "Hemat " + code, "en": code}, "discountType": "percent", "value": 10,
			"audience": audience, "tierId": tier, "startsAt": at(starts), "endsAt": at(72 * time.Hour)})
	}
	voucher("UMUM", "all", nil, -time.Hour)
	voucher("EMAS", "tier", goldTier, -time.Hour)
	voucher("BESOK", "all", nil, 24*time.Hour)

	announce()
	if got := titles(plain); len(got) != 0 {
		t.Fatalf("belum lewat masa tunggu: %v", got)
	}
	settle()
	announce()
	announce() // tidak boleh dobel
	got := titles(plain)
	if len(got) != 2 || !strings.HasPrefix(got[0], "Flash sale dimulai | 2 produk diskon sampai 50%") || !strings.Contains(got[1], "kode UMUM") {
		t.Fatalf("notifikasi pelanggan biasa: %v", got)
	}
	if got := titles(gold); len(got) != 3 || !strings.Contains(got[1]+got[2], "kode EMAS") {
		t.Fatalf("notifikasi pelanggan Gold: %v", got)
	}
	if got := titles(silent); len(got) != 0 {
		t.Fatalf("tidak setuju promosi: %v", got)
	}

	a.advance(36 * time.Hour)                                    // 22.00 WIB: voucher BESOK sudah berlaku, tetapi di luar jam kirim
	plain.token = a.login("/v1/auth/login", "promo@example.com") // sesi 12 jam sudah habis
	announce()
	if got := titles(plain); len(got) != 2 {
		t.Fatalf("terkirim malam hari: %v", got)
	}
	a.advance(12 * time.Hour)
	plain.token = a.login("/v1/auth/login", "promo@example.com")
	announce()
	if got := titles(plain); len(got) != 3 {
		t.Fatalf("voucher terjadwal: %v", got)
	}
}
