package api

// Tes integrasi Midtrans memakai server tiruan yang mengikuti bentuk API di dokumentasi Midtrans.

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

	"lumora/internal/midtrans"
)

const serverKey = "SB-Mid-server-tes"

type snapRequest struct {
	TransactionDetails struct {
		OrderID     string `json:"order_id"`
		GrossAmount int64  `json:"gross_amount"`
	} `json:"transaction_details"`
	ItemDetails     []midtrans.Item `json:"item_details"`
	EnabledPayments []string        `json:"enabled_payments"`
	Expiry          struct {
		Duration int
		Unit     string
	}
}

type fakeMidtrans struct {
	mu       sync.Mutex
	snaps    []snapRequest
	statuses map[string]midtrans.Status
	calls    []string // "refund <order>", "cancel <order>", "expire <order>"
	down     bool
	charges  []map[string]any
	reject   string // status_code penolakan charge
}

func (f *fakeMidtrans) set(orderID, status string, amount int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses[orderID] = midtrans.Status{StatusCode: "200", OrderID: orderID, TransactionStatus: status, FraudStatus: "accept", GrossAmount: fmt.Sprintf("%d.00", amount)}
}

func (f *fakeMidtrans) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if user, pass, _ := r.BasicAuth(); user != serverKey || pass != "" {
		w.WriteHeader(401)
		fmt.Fprint(w, `{"status_code":"401","error_messages":["unauthorized"]}`)
		return
	}
	if f.down {
		w.WriteHeader(500)
		fmt.Fprint(w, `{"status_code":"500","error_messages":["gangguan"]}`)
		return
	}
	if r.URL.Path == "/snap/v1/transactions" {
		var in snapRequest
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.snaps = append(f.snaps, in)
		w.WriteHeader(201)
		fmt.Fprintf(w, `{"token":"tok-%d","redirect_url":"https://example.test/pay/%d"}`, len(f.snaps), len(f.snaps))
		return
	}
	if r.URL.Path == "/v2/charge" {
		f.charge(w, r)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v2/"), "/")
	id, action := parts[0], parts[1]
	st, ok := f.statuses[id]
	if action != "status" {
		f.calls = append(f.calls, action+" "+id)
	}
	if !ok {
		fmt.Fprint(w, `{"status_code":"404","status_message":"Transaction doesn't exist."}`)
		return
	}
	switch action {
	case "status":
		_ = json.NewEncoder(w).Encode(st)
	case "expire":
		fmt.Fprint(w, `{"status_code":"407"}`)
	default:
		fmt.Fprint(w, `{"status_code":"200"}`)
	}
}

// charge meniru Core API, termasuk perilaku sandbox: bank_transfer yang tidak dikenal menjadi VA Permata.
func (f *fakeMidtrans) charge(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	f.charges = append(f.charges, in)
	if f.reject != "" {
		fmt.Fprintf(w, `{"status_code":"%s","status_message":"ditolak"}`, f.reject)
		return
	}
	id := in["transaction_details"].(map[string]any)["order_id"].(string)
	out := map[string]any{"status_code": "201", "order_id": id, "transaction_status": "pending"}
	switch in["payment_type"] {
	case "qris":
		out["qr_string"] = "000201-qr"
		out["actions"] = []map[string]string{{"name": "generate-qr-code", "url": "https://example.test/qr1"}, {"name": "generate-qr-code-v2", "url": "https://example.test/qr2"}}
	case "echannel":
		out["biller_code"], out["bill_key"] = "70012", "123456789012"
	case "cstore":
		out["payment_code"] = "KODE-GERAI"
	case "permata":
		out["permata_va_number"] = "9250000000000001"
	case "bank_transfer":
		bank := in["bank_transfer"].(map[string]any)["bank"].(string)
		if bank == "bsi" && f.statuses["__bsi_off"].OrderID != "" {
			out["permata_va_number"] = "9250000000000002"
		} else {
			out["va_numbers"] = []map[string]string{{"bank": bank, "va_number": "88-" + bank}}
		}
	}
	f.statuses[id] = midtrans.Status{StatusCode: "201", OrderID: id, TransactionStatus: "pending", GrossAmount: "0.00"}
	_ = json.NewEncoder(w).Encode(out)
}

func newMidtransApp(t *testing.T) (*app, *fakeMidtrans) {
	a := newApp(t)
	fake := &fakeMidtrans{statuses: map[string]midtrans.Status{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	client := midtrans.New(serverKey, false)
	client.SnapURL, client.APIURL = server.URL, server.URL
	cfg := a.s.cfg
	cfg.Midtrans = client
	s, err := New(context.Background(), a.s.db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	a.s = s
	return a, fake
}

// notify mengirim HTTP notification bertanda tangan benar untuk status yang diklaim.
func (a *app) notify(want int, orderID, status string, amount int64) {
	a.t.Helper()
	n := midtrans.Status{StatusCode: "200", OrderID: orderID, TransactionStatus: status, GrossAmount: fmt.Sprintf("%d.00", amount)}
	n.SignatureKey = a.s.cfg.Midtrans.Signature(n.OrderID, n.StatusCode, n.GrossAmount)
	body, _ := json.Marshal(n)
	if r := a.send("POST", "/v1/webhooks/midtrans", "", body, nil); r.status != want {
		a.t.Fatalf("notifikasi: status %d want %d: %s", r.status, want, r.raw)
	}
}

type paidOrder struct {
	orderOut
	PaymentPage *struct{ Token, RedirectURL string }
}

func parseOrder(t *testing.T, r result) (o paidOrder) { t.Helper(); r.get(t, &o); return o }

func TestSignatureAndOutcome(t *testing.T) {
	c := midtrans.New("kunci", false)
	// printf '%s' 'A-1200100.00kunci' | sha512sum
	const want = "1da03a9eb8907dc618737e5fb75293126f1d2fb33c243f99fa6b606a173d4d20fb44f8af4c2615ade2e72d8e0e2e88ab3cff95be88579d741871aa53615c627d"
	got := c.Signature("A-1", "200", "100.00")
	if got != want || !c.VerifySignature(midtrans.Status{OrderID: "A-1", StatusCode: "200", GrossAmount: "100.00", SignatureKey: got}) {
		t.Fatal("tanda tangan")
	}
	for _, tc := range []struct {
		status, fraud string
		want          midtrans.Outcome
	}{
		{"settlement", "", midtrans.Paid}, {"capture", "accept", midtrans.Paid}, {"capture", "challenge", midtrans.Pending},
		{"capture", "deny", midtrans.Failed}, {"PENDING", "", midtrans.Pending}, {"deny", "", midtrans.Failed},
		{"expire", "", midtrans.Expired}, {"partial_refund", "", midtrans.Refunded}, {"authorize", "", midtrans.Pending},
	} {
		if got := (midtrans.Status{TransactionStatus: tc.status, FraudStatus: tc.fraud}).Outcome(); got != tc.want {
			t.Errorf("%s/%s = %s want %s", tc.status, tc.fraud, got, tc.want)
		}
	}
}

func TestMidtransPaymentAndRefund(t *testing.T) {
	a, fake := newMidtransApp(t)
	b := a.newBuyer("snap@example.com")
	finance := a.staff("cs")
	vid, _ := a.variant("raglan-boxy-crop-tee", "S")
	cart := b.cart(vid, 2)
	cart["voucherCode"] = "DV-F140"

	// Simulator harus mati ketika Midtrans aktif.
	a.call(404, "POST", "/v1/webhooks/payments", "", obj{})

	o := parseOrder(t, a.call(201, "POST", "/v1/me/orders", b.token, cart))
	if o.PaymentPage == nil || o.PaymentPage.Token != "tok-1" {
		t.Fatalf("halaman bayar: %+v", o.PaymentPage)
	}
	snap := fake.snaps[0]
	var sum int64
	for _, it := range snap.ItemDetails {
		sum += it.Price * int64(it.Quantity)
		if len([]rune(it.Name)) > 50 {
			t.Errorf("nama terlalu panjang: %s", it.Name)
		}
	}
	ref := o.Payments[0].ProviderReference
	if sum != o.GrandTotal || snap.TransactionDetails.GrossAmount != o.GrandTotal || snap.TransactionDetails.OrderID != ref || len(ref) > 50 {
		t.Fatalf("permintaan Snap: jumlah item %d, total %d, %+v", sum, o.GrandTotal, snap.TransactionDetails)
	}
	if snap.EnabledPayments[0] != "other_qris" || snap.Expiry.Unit != "minute" || snap.Expiry.Duration != 24*60 {
		t.Fatalf("permintaan Snap: %+v %+v", snap.EnabledPayments, snap.Expiry)
	}

	// Metode sama: halaman lama dipakai lagi. Metode lain: percobaan baru.
	pay := "/v1/me/orders/" + o.ID + "/payments"
	if again := parseOrder(t, a.call(201, "POST", pay, b.token, obj{"paymentMethod": "qris"})); again.PaymentPage.Token != "tok-1" || len(fake.snaps) != 1 {
		t.Fatal("halaman bayar tidak dipakai ulang")
	}

	// Notifikasi bertanda tangan salah ditolak.
	a.call(401, "POST", "/v1/webhooks/midtrans", "", obj{"order_id": ref, "status_code": "200", "gross_amount": "1.00", "transaction_status": "settlement", "signature_key": "salah"})
	// Notifikasi "settlement" padahal Get Status masih pending: pesanan tidak berubah.
	fake.set(ref, "pending", o.GrandTotal)
	a.notify(200, ref, "settlement", o.GrandTotal)
	view := "/v1/me/orders/" + o.ID
	if got := parseOrder(t, a.call(200, "GET", view, b.token, nil)); got.Status != "pending_payment" {
		t.Fatalf("percaya pada notifikasi: %s", got.Status)
	}
	// Jumlah tidak cocok ditolak.
	fake.set(ref, "settlement", o.GrandTotal-1)
	a.notify(422, ref, "settlement", o.GrandTotal)
	// Midtrans tidak bisa dihubungi: 503 agar dikirim ulang.
	fake.down = true
	a.notify(503, ref, "settlement", o.GrandTotal)
	fake.down = false
	a.notify(200, "payment_notif_test_x", "settlement", 1)

	fake.set(ref, "settlement", o.GrandTotal)
	a.notify(200, ref, "settlement", o.GrandTotal)
	a.notify(200, ref, "settlement", o.GrandTotal)
	got := parseOrder(t, a.call(200, "GET", view, b.token, nil))
	if got.Status != "packed" || got.PaymentPage != nil || got.Shipment == nil {
		t.Fatalf("setelah settlement: %+v", got)
	}

	// Batal lalu refund otomatis.
	got = parseOrder(t, a.call(200, "POST", view+"/cancel", b.token, nil))
	refund := "/v1/staff/refunds/" + got.Refunds[0].ID + "/gateway"
	a.call(403, "POST", refund, a.staff("warehouse"), nil)
	fake.down = true
	a.call(502, "POST", refund, finance, nil)
	fake.down = false
	got = parseOrder(t, a.call(200, "POST", refund, finance, nil))
	if got.Refunds[0].Status != "paid" || fake.calls[len(fake.calls)-1] != "refund "+ref {
		t.Fatalf("refund: %+v %v", got.Refunds, fake.calls)
	}
	a.call(409, "POST", refund, finance, nil)
	a.invariants()
}

func TestMidtransRecovery(t *testing.T) {
	a, fake := newMidtransApp(t)
	ctx := context.Background()
	b := a.newBuyer("pulih@example.com")
	vid, stock := a.variant("raglan-boxy-crop-tee", "M")

	// Midtrans gangguan saat checkout: pesanan tetap ada, halaman bayar bisa diminta lagi.
	fake.down = true
	o := parseOrder(t, a.call(201, "POST", "/v1/me/orders", b.token, b.cart(vid, 1)))
	if o.PaymentPage != nil {
		t.Fatal("tidak boleh ada halaman bayar")
	}
	view := "/v1/me/orders/" + o.ID
	a.call(502, "POST", view+"/payments", b.token, obj{"paymentMethod": "qris"})
	fake.down = false
	o = parseOrder(t, a.call(201, "POST", view+"/payments", b.token, obj{"paymentMethod": "card"}))
	if o.PaymentPage == nil {
		t.Fatal("halaman bayar tidak dibuat")
	}
	ref := o.Payments[len(o.Payments)-1].ProviderReference

	// Notifikasi tidak pernah sampai: sync-payment menemukan pembayarannya.
	fake.set(ref, "capture", o.GrandTotal)
	got := parseOrder(t, a.call(200, "POST", view+"/sync-payment", b.token, nil))
	if got.Status != "packed" {
		t.Fatalf("sync: %s", got.Status)
	}
	// Dibalik oleh bank setelah dianggap lunas: pesanan batal, stok kembali, tanpa refund.
	fake.set(ref, "deny", o.GrandTotal)
	a.notify(200, ref, "deny", o.GrandTotal)
	got = parseOrder(t, a.call(200, "GET", view, b.token, nil))
	if _, now := a.variant("raglan-boxy-crop-tee", "M"); got.Status != "cancelled" || len(got.Refunds) != 0 || now != stock {
		t.Fatalf("pembalikan: %s refunds=%d stok %d want %d", got.Status, len(got.Refunds), now, stock)
	}

	// Lewat batas bayar: jangan batalkan selama status tidak bisa dicek; bila ternyata lunas, jangan batalkan.
	paid := parseOrder(t, a.call(201, "POST", "/v1/me/orders", b.token, b.cart(vid, 1)))
	unpaid := parseOrder(t, a.call(201, "POST", "/v1/me/orders", b.token, b.cart(vid, 1)))
	fake.set(paid.Payments[0].ProviderReference, "settlement", paid.GrandTotal)
	a.advance(25 * time.Hour)
	b.token = a.login("/v1/auth/login", "pulih@example.com")
	status := func(id string) string {
		return parseOrder(t, a.call(200, "GET", "/v1/me/orders/"+id, b.token, nil)).Status
	}
	fake.down = true
	if err := a.s.ExpireOrders(ctx); err != nil {
		t.Fatal(err)
	}
	if status(paid.ID) != "pending_payment" || status(unpaid.ID) != "pending_payment" {
		t.Fatal("dibatalkan saat Midtrans tidak bisa dihubungi")
	}
	fake.down = false
	if err := a.s.ExpireOrders(ctx); err != nil {
		t.Fatal(err)
	}
	if status(paid.ID) != "packed" || status(unpaid.ID) != "cancelled" {
		t.Fatalf("kedaluwarsa: %s %s", status(paid.ID), status(unpaid.ID))
	}
	a.invariants()
}

type coreOrder struct {
	orderOut
	PaymentPage        *struct{ Token string }
	PaymentInstruction *struct {
		midtrans.Instruction
		Amount    int64
		ExpiresAt time.Time
	}
}

func TestMidtransCoreAPI(t *testing.T) {
	a, fake := newMidtransApp(t)
	b := a.newBuyer("mobile@example.com")
	vid, _ := a.variant("raglan-boxy-crop-tee", "S")
	cart := b.cart(vid, 1)
	cart["voucherCode"] = "DV-F140"
	delete(cart, "paymentMethod")
	cart["paymentChannel"] = "bca_va"

	parse := func(r result) (o coreOrder) { t.Helper(); r.get(t, &o); return o }
	o := parse(a.call(201, "POST", "/v1/me/orders", b.token, cart))
	in := o.PaymentInstruction
	if in == nil || o.PaymentPage != nil || in.VANumber != "88-bca" || in.Amount != o.GrandTotal || in.ExpiresAt.IsZero() || len(fake.snaps) != 0 {
		t.Fatalf("instruksi: %+v", in)
	}
	first := o.Payments[0].ProviderReference

	// Item yang dikirim harus berjumlah sama dengan gross_amount.
	var sum float64
	for _, it := range fake.charges[0]["item_details"].([]any) {
		m := it.(map[string]any)
		sum += m["price"].(float64) * m["quantity"].(float64)
	}
	if int64(sum) != o.GrandTotal {
		t.Fatalf("jumlah item %v total %d", sum, o.GrandTotal)
	}

	view := "/v1/me/orders/" + o.ID
	choose := func(want int, channel string) coreOrder {
		t.Helper()
		a.advance(time.Second) // percobaan baru harus lebih baru dari yang lama
		r := a.call(want, "POST", view+"/payments", b.token, obj{"paymentChannel": channel})
		if want != 201 {
			return coreOrder{}
		}
		return parse(r)
	}
	// Kanal sama dipakai ulang; kanal lain membuat percobaan baru.
	choose(201, "bca_va")
	if len(fake.charges) != 1 {
		t.Fatal("instruksi tidak dipakai ulang")
	}
	for _, c := range midtrans.Channels() {
		got := choose(201, c.Code).PaymentInstruction
		if got == nil || got.Channel != c.Code || got.VANumber+got.BillKey+got.PaymentCode+got.QRString == "" {
			t.Fatalf("%s: %+v", c.Code, got)
		}
		if c.Code == "qris" && got.QRImageURL != "https://example.test/qr2" {
			t.Fatalf("gambar QR: %s", got.QRImageURL)
		}
	}
	a.call(422, "POST", view+"/payments", b.token, obj{"paymentChannel": "seabank_va"})
	a.call(422, "POST", view+"/payments", b.token, obj{"paymentChannel": "bca_va", "paymentMethod": "qris"})

	// Percobaan lama ditutup di Midtrans.
	if err := a.s.CloseStalePayments(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(fake.calls, "expire "+first) {
		t.Fatalf("percobaan lama tidak ditutup: %v", fake.calls)
	}

	// Midtrans membalas dengan VA bank lain: tidak boleh ditampilkan, dan transaksinya ditutup.
	fake.set("__bsi_off", "pending", 0)
	choose(422, "bsi_va")
	if got := parse(a.call(200, "GET", view, b.token, nil)); got.PaymentInstruction != nil {
		t.Fatalf("VA bank lain ditampilkan: %+v", got.PaymentInstruction)
	}
	if last := fake.calls[len(fake.calls)-1]; !strings.HasPrefix(last, "expire ") {
		t.Fatalf("transaksi nyasar tidak ditutup: %s", last)
	}
	fake.reject = "402"
	choose(422, "bni_va")
	fake.reject = ""
	fake.down = true
	choose(502, "bri_va")
	fake.down = false

	// Pembayaran masuk lewat notifikasi, sama seperti Snap.
	o = choose(201, "indomaret")
	ref := o.Payments[len(o.Payments)-1].ProviderReference
	fake.set(ref, "settlement", o.GrandTotal)
	a.notify(200, ref, "settlement", o.GrandTotal)
	if got := parse(a.call(200, "GET", view, b.token, nil)); got.Status != "packed" || got.PaymentInstruction != nil {
		t.Fatalf("setelah settlement: %s %+v", got.Status, got.PaymentInstruction)
	}

	// Daftar kanal mengikuti metode yang aktif.
	var list []midtrans.Channel
	a.call(200, "GET", "/v1/payment-channels", "", nil).get(t, &list)
	if len(list) != len(midtrans.Channels()) {
		t.Fatalf("kanal: %d", len(list))
	}
	if _, err := a.s.db.Exec(context.Background(), `UPDATE payment_methods SET is_active=false WHERE code='virtual_account'`); err != nil {
		t.Fatal(err)
	}
	a.call(200, "GET", "/v1/payment-channels", "", nil).get(t, &list)
	if len(list) != 1 || list[0].Code != "qris" {
		t.Fatalf("kanal setelah VA dimatikan: %+v", list)
	}
	a.invariants()
}
