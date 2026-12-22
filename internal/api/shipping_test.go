package api

// Tes wilayah, ongkir, dan lacak resi memakai server tiruan dengan bentuk jawaban Biteship.

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"lumora/internal/biteship"
	"lumora/internal/database"
)

func TestShipping(t *testing.T) {
	a := newApp(t)
	if n, err := database.LoadRegions(t.Context(), a.s.db); err != nil || n < 90_000 {
		t.Fatalf("wilayah: %d %v", n, err)
	}
	if n, err := database.LoadRegions(t.Context(), a.s.db); err != nil || n != 0 {
		t.Fatalf("muat ulang: %d %v", n, err)
	}
	buyer := a.newBuyer("ongkir@example.com") // alamat: Depok 16424
	a.call(401, "GET", "/v1/me/regions/provinces", "", nil)

	// Wilayah tidak butuh Biteship sama sekali.
	list := func(path string) (out []struct {
		Code, Name, Label string
		Lat, Lng          *float64
	}) {
		t.Helper()
		a.call(200, "GET", "/v1/me/regions/"+path, buyer.token, nil).get(t, &out)
		return out
	}
	if p := list("provinces"); len(p) != 38 || p[0].Lat == nil {
		t.Fatalf("provinsi: %d", len(p))
	}
	if c := list("provinces/31/cities"); len(c) != 6 {
		t.Fatalf("kota: %+v", c)
	}
	if d := list("cities/31.74/districts"); len(d) != 10 || d[0].Lat != nil {
		t.Fatalf("kecamatan: %+v", d)
	}
	if v := list("districts/32.76.06/subdistricts"); len(v) == 0 || !strings.HasPrefix(v[0].Code, "32.76.06.") {
		t.Fatalf("kelurahan: %+v", v)
	}
	if s := list("search?q=beji+depok"); len(s) == 0 || s[0].Code != "32.76.06" {
		t.Fatalf("cari: %+v", s)
	}
	a.call(404, "GET", "/v1/me/regions/cities/abc/districts", buyer.token, nil)
	a.call(422, "GET", "/v1/me/regions/search?q=ab", buyer.token, nil)

	var variant string
	var gram int
	var price int64
	if err := a.s.db.QueryRow(t.Context(), `SELECT v.id, p.weight_gram, p.price FROM product_variants v JOIN products p ON p.id=v.product_id
		WHERE p.status='active' AND p.deleted_at IS NULL LIMIT 1`).Scan(&variant, &gram, &price); err != nil {
		t.Fatal(err)
	}
	cart := func(postal string, n int) obj {
		return obj{"postalCode": postal, "items": []obj{{"variantId": variant, "quantity": n}}}
	}
	a.call(503, "POST", "/v1/me/shipping/cost", buyer.token, cart("16424", 1))

	var mu sync.Mutex
	var calls []string
	status, code := 200, 0
	var sent, booking string
	duplicate := false
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "biteship_test.kunci" {
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		}
		if status != 200 {
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"success":false,"error":"gagal","code":%d}`, code)
			return
		}
		switch {
		case r.URL.Path == "/v1/rates/couriers":
			b, _ := io.ReadAll(r.Body)
			sent = string(b)
			fmt.Fprint(w, `{"success":true,"pricing":[
				{"courier_code":"jne","courier_name":"JNE","courier_service_code":"yes","courier_service_name":"YES","price":24000,"duration":"1 days"},
				{"courier_code":"jne","courier_name":"JNE","courier_service_code":"ctc","courier_service_name":"City to City","price":12000,"duration":"1 - 2 days"}]}`)
		case r.URL.Path == "/v1/orders" && duplicate:
			w.WriteHeader(400)
			fmt.Fprint(w, `{"success":false,"error":"Reference id has already been used before","code":40002060,"details":{"order_id":"ord-lama"}}`)
		case r.URL.Path == "/v1/orders":
			b, _ := io.ReadAll(r.Body)
			booking = string(b)
			fmt.Fprint(w, `{"success":true,"id":"ord-1","status":"confirmed","courier":{"waybill_id":"WYB-1","tracking_id":"trk-1"}}`)
		case r.URL.Path == "/v1/orders/ord-lama":
			fmt.Fprint(w, `{"success":true,"id":"ord-lama","status":"allocated","courier":{"waybill_id":"WYB-LAMA","tracking_id":"trk-lama"}}`)
		case strings.HasPrefix(r.URL.Path, "/v1/trackings/"):
			fmt.Fprint(w, `{"success":true,"status":"inTransit","link":"https://track.biteship.com/trk","history":[
				{"note":"Paket diterima [JAKARTA]","updated_at":"2026-12-09T08:00:00+07:00","status":"picked"},
				{"note":"Proses sortir oleh petugas","updated_at":"2026-12-09T13:00:00Z","status":"picked"},
				{"note":"Paket tiba di Kota Depok untuk diantar","updated_at":"2026-12-10T09:00:00+07:00","status":"droppingOff"}]}`)
		default:
			t.Errorf("path tak dikenal %s", r.URL.Path)
		}
	}))
	defer fake.Close()
	client := biteship.New("biteship_test.kunci")
	client.BaseURL = fake.URL
	a.s.cfg.Biteship, a.s.cfg.ShipOrigin = client, 12190

	// Cek ongkir: satu panggilan, urut dari termurah; yang kedua dari cache.
	var out struct {
		WeightGram int
		Options    []biteship.Cost
	}
	for range 2 {
		a.call(200, "POST", "/v1/me/shipping/cost", buyer.token, cart("16424", 3)).get(t, &out)
	}
	if out.WeightGram != 3*gram || len(out.Options) != 2 || out.Options[0].Cost != 12000 || len(calls) != 1 {
		t.Fatalf("hasil %+v, panggilan %v", out, calls)
	}
	want := fmt.Sprintf(`{"couriers":"jne,sicepat","destination_postal_code":16424,"items":[{"name":"Pakaian","quantity":1,"value":%d,"weight":%d}],"origin_postal_code":12190}`, 3*price, 3*gram)
	if sent != want {
		t.Fatalf("dikirim %s, want %s", sent, want)
	}
	a.call(422, "POST", "/v1/me/shipping/cost", buyer.token, cart("164", 1))

	// Galat: saldo habis, kunci ditolak, dan tujuan tanpa kurir.
	for upstream, want := range map[int]int{402: 503, 401: 502, 500: 502} {
		status = upstream
		a.call(want, "POST", "/v1/me/shipping/cost", buyer.token, cart("16424", 9))
	}
	status, code = 400, 40001010
	if r := a.call(200, "POST", "/v1/me/shipping/cost", buyer.token, cart("99999", 1)); !strings.Contains(r.raw, `"options":[]`) {
		t.Fatal(r.raw)
	}

	// Checkout memakai tarif Biteship.
	status = 200
	var methodID, sicepat string
	for courier, id := range map[string]*string{"jne": &methodID, "sicepat": &sicepat} {
		if err := a.s.db.QueryRow(t.Context(), `SELECT id FROM shipping_methods WHERE courier_code=$1 LIMIT 1`, courier).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	quoter := a.newBuyer("quote@example.com")
	body := func(method string, n int) obj {
		return obj{"items": []obj{{"variantId": variant, "quantity": n}}, "addressId": quoter.address, "shippingMethodId": method}
	}
	type quoted struct {
		ShippingFee     int64
		ShippingSource  string
		ShippingEtdDays string
	}
	ask := func(method string, n int) (q quoted) {
		t.Helper()
		a.call(200, "POST", "/v1/me/checkout/quote", quoter.token, body(method, n)).get(t, &q)
		return q
	}
	before := len(calls)
	var all sync.WaitGroup
	for range 3 { // aplikasi meminta beberapa quote sekaligus
		all.Go(func() { ask(methodID, 1) })
	}
	all.Wait()
	// JNE dalam kota bernama "ctc", padanan "reg".
	if q := ask(methodID, 1); q.ShippingSource != "biteship" || q.ShippingFee != 12000 || q.ShippingEtdDays != "1-2" || len(calls) != before+1 {
		t.Fatalf("quote %+v, panggilan %v", q, calls[before:])
	}
	// SiCepat tidak ada di jawaban tiruan: pakai tarif toko.
	if q := ask(sicepat, 1); q.ShippingSource != "store" || len(calls) != before+1 {
		t.Fatalf("quote %+v", q)
	}
	// Biteship gagal: tarif toko, dan tetap tarif toko sebentar walau sudah pulih.
	status, code = 402, 40200000
	if q := ask(methodID, 2); q.ShippingSource != "store" {
		t.Fatalf("quote %+v", q)
	}
	status, before = 200, len(calls)
	if q := ask(methodID, 2); q.ShippingSource != "store" || len(calls) != before {
		t.Fatalf("quote %+v", q)
	}
	// Pesanan menagih sama dengan quote.
	order := body(methodID, 1)
	order["paymentMethod"] = "qris"
	if made := order_(t, a.call(201, "POST", "/v1/me/orders", quoter.token, order)); made.ShippingFee != 12000 {
		t.Fatalf("pesanan %+v", made)
	}

	// Lacak resi pesanan.
	var placed struct{ ID string }
	a.call(201, "POST", "/v1/me/orders", buyer.token, obj{"items": []obj{{"variantId": variant, "quantity": 1}},
		"addressId": buyer.address, "shippingMethodId": methodID, "paymentMethod": "qris"}).get(t, &placed)
	path := "/v1/me/orders/" + placed.ID + "/tracking"
	a.call(409, "GET", path, buyer.token, nil) // belum ada resi
	a.call(404, "GET", path, quoter.token, nil)
	if _, err := a.s.db.Exec(t.Context(), `INSERT INTO shipments (id,order_id,method_id,fee,weight_gram,status,tracking_number)
		VALUES ($1,$2,$3,0,100,'shipped','RESI1')`, newID(), placed.ID, methodID); err != nil {
		t.Fatal(err)
	}
	var track struct {
		Status              string
		Link                string
		Origin, Destination *struct{ Name string }
		History             []biteship.Event
	}
	before = len(calls)
	a.call(200, "GET", path, buyer.token, nil).get(t, &track)
	a.call(200, "GET", path, buyer.token, nil)
	if len(calls) != before+1 || calls[before] != "GET /v1/trackings/RESI1/couriers/jne" {
		t.Fatalf("panggilan %v", calls[before:])
	}
	h := track.History
	if track.Origin == nil || track.Origin.Name != "DKI Jakarta" || track.Destination == nil || track.Destination.Name != "Kota Depok" || len(h) != 3 || track.Status != "inTransit" || track.Link != "https://track.biteship.com/trk" || h[0].Status != "droppingOff" ||
		h[0].City != "Kota Depok" || h[0].Date != "2026-12-10" || h[0].Lat == nil || // terbaru dulu
		h[1].Time != "20:00:00" || h[1].Lat != nil || // UTC menjadi WIB; kota tidak disebut
		h[2].City != "DKI Jakarta" || h[2].Lat == nil { // dari kurung siku
		t.Fatalf("lacak %+v %+v", track.Destination, h)
	}
	a.advance(trackTTL + 1)
	a.call(200, "GET", path, a.login("/v1/auth/login", "ongkir@example.com"), nil)
	if len(calls) != before+2 {
		t.Fatal("hasil lacak tidak diambil ulang setelah kedaluwarsa")
	}
	rename := func(number string) {
		t.Helper()
		if _, err := a.s.db.Exec(t.Context(), `UPDATE shipments SET tracking_number=$2 WHERE order_id=$1`, placed.ID, number); err != nil {
			t.Fatal(err)
		}
	}
	rename("BELUM")
	status, code = 400, 40003003
	if r := a.call(200, "GET", path, buyer.token, nil); !strings.Contains(r.raw, `"history":[]`) {
		t.Fatal(r.raw)
	}
	rename("TIDAKBISA")
	code = 40003002
	if r := a.call(422, "GET", path, buyer.token, nil); !strings.Contains(r.raw, "tracking_unsupported") {
		t.Fatal(r.raw)
	}

	// Staf memesan kurir lewat Biteship: resi otomatis, dan lacaknya memakai id pelacakan.
	status = 200
	warehouse := a.staff("warehouse")
	pack := func() (o orderOut) {
		t.Helper()
		in := body(methodID, 1)
		in["paymentMethod"] = "qris"
		o = order_(t, a.call(201, "POST", "/v1/me/orders", quoter.token, in))
		a.webhook(200, o.Payments[0].ProviderReference, "paid", o.Payments[0].Amount)
		return o
	}
	booked := pack()
	ship := "/v1/staff/orders/" + booked.ID + "/ship-biteship"
	a.call(401, "POST", ship, quoter.token, nil)
	a.call(403, "POST", ship, a.staff("cs"), nil)
	if r := a.call(200, "POST", ship, warehouse, nil); !strings.Contains(r.raw, `"trackingNumber":"WYB-1"`) || !strings.Contains(r.raw, `"status":"shipped"`) {
		t.Fatal(r.raw)
	}
	// JNE dalam kota: kode toko "reg" dipesan sebagai "ctc".
	for _, part := range []string{`"courier_company":"jne"`, `"courier_type":"ctc"`, `"delivery_type":"now"`, `"destination_postal_code":16424`,
		`"origin_postal_code":12190`, `"reference_id":"LMA-`, `"category":"fashion"`} {
		if !strings.Contains(booking, part) {
			t.Fatalf("pesanan kurir tanpa %s: %s", part, booking)
		}
	}
	a.call(409, "POST", ship, warehouse, nil)
	quoter.token = a.login("/v1/auth/login", "quote@example.com")
	before = len(calls)
	a.call(200, "GET", "/v1/me/orders/"+booked.ID+"/tracking", quoter.token, nil)
	if len(calls) != before+1 || calls[before] != "GET /v1/trackings/trk-1" {
		t.Fatalf("lacak pesanan kurir: %v", calls[before:])
	}
	// reference_id sudah dipakai (simpan database pernah gagal): pesanan kurir lama yang dipakai.
	duplicate = true
	again := pack()
	if r := a.call(200, "POST", "/v1/staff/orders/"+again.ID+"/ship-biteship", warehouse, nil); !strings.Contains(r.raw, `"trackingNumber":"WYB-LAMA"`) {
		t.Fatal(r.raw)
	}
	// Galat Biteship tidak mengubah pesanan.
	failed := pack()
	status = 402
	if r := a.call(502, "POST", "/v1/staff/orders/"+failed.ID+"/ship-biteship", warehouse, nil); !strings.Contains(r.raw, "Biteship menolak") {
		t.Fatal(r.raw)
	}
	if o := order_(t, a.call(200, "GET", "/v1/me/orders/"+failed.ID, quoter.token, nil)); o.Status != "packed" {
		t.Fatalf("status setelah gagal: %s", o.Status)
	}

	// Batas panggilan keluar per akun.
	status = 200
	for i := 1; ; i++ {
		res := a.send("POST", "/v1/me/shipping/cost", buyer.token, []byte(fmt.Sprintf(`{"postalCode":"16424","items":[{"variantId":%q,"quantity":%d}]}`, variant, 10+i)), nil)
		if res.status == 429 {
			break
		}
		if i > 10 {
			t.Fatal("pembatas tidak aktif")
		}
	}
}
