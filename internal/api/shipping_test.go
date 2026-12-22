package api

// Tes wilayah, ongkir, dan lacak resi memakai server tiruan dengan bentuk jawaban RajaOngkir.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"lumora/internal/database"
	"lumora/internal/rajaongkir"
)

func TestShipping(t *testing.T) {
	a := newApp(t)
	if n, err := database.LoadRegions(t.Context(), a.s.db); err != nil || n < 90_000 {
		t.Fatalf("wilayah: %d %v", n, err)
	}
	if n, err := database.LoadRegions(t.Context(), a.s.db); err != nil || n != 0 {
		t.Fatalf("muat ulang: %d %v", n, err)
	}
	buyer := a.newBuyer("ongkir@example.com")
	a.call(401, "GET", "/v1/me/regions/provinces", "", nil)

	// Wilayah tidak butuh RajaOngkir sama sekali.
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
	if s := list("search?q=beji+depok"); len(s) == 0 || s[0].Code != "32.76.06" || s[0].Label != "Beji, Beji, Kota Depok, Jawa Barat" && s[0].Label != "Beji, Kota Depok, Jawa Barat" {
		t.Fatalf("cari: %+v", s)
	}
	a.call(404, "GET", "/v1/me/regions/cities/abc/districts", buyer.token, nil)
	a.call(422, "GET", "/v1/me/regions/search?q=ab", buyer.token, nil)

	var variant string
	var gram int
	if err := a.s.db.QueryRow(t.Context(), `SELECT v.id, p.weight_gram FROM product_variants v JOIN products p ON p.id=v.product_id
		WHERE p.status='active' AND p.deleted_at IS NULL LIMIT 1`).Scan(&variant, &gram); err != nil {
		t.Fatal(err)
	}
	cart := func(region string, n int) obj {
		return obj{"regionCode": region, "items": []obj{{"variantId": variant, "quantity": n}}}
	}
	a.call(503, "POST", "/v1/me/shipping/cost", buyer.token, cart("31.74.02", 1))

	var calls []string
	status := 200
	var form, trackQuery string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		if r.Header.Get("key") != "kunci-tes" {
			t.Errorf("header key = %q", r.Header.Get("key"))
		}
		if status != 200 {
			w.WriteHeader(status)
			fmt.Fprint(w, `{"meta":{"message":"gagal"},"data":null}`)
			return
		}
		switch r.URL.Path {
		case "/destination/domestic-destination":
			// Ejaan RajaOngkir: "SETIA BUDI", bukan "Setiabudi".
			fmt.Fprint(w, `{"data":[{"id":1,"district_name":"SETIA BUDI","city_name":"BANDUNG"},
				{"id":17600,"district_name":"SETIA BUDI","city_name":"JAKARTA SELATAN"}]}`)
		case "/calculate/domestic-cost":
			_ = r.ParseForm()
			form = r.PostForm.Encode()
			fmt.Fprint(w, `{"data":[{"name":"JNE","code":"jne","service":"REG","description":"Reguler","cost":12000,"etd":"1 day"}]}`)
		case "/track/waybill":
			trackQuery = r.URL.RawQuery
			fmt.Fprint(w, `{"data":{"delivered":false,"summary":{"status":"ON PROCESS"},"manifest":[
				{"manifest_description":"RECEIVED AT [JAKARTA]","manifest_date":"2026-12-09","manifest_time":"08:00:00","city_name":""},
				{"manifest_description":"Tiba","manifest_date":"2026-12-10","manifest_time":"09:00:00","city_name":"HUB KOTA DEPOK"},
				{"manifest_description":"Proses","manifest_date":"2026-12-09","manifest_time":"20:00:00","city_name":"ENTAH DI MANA"}]}}`)
		default:
			t.Errorf("path tak dikenal %s", r.URL.Path)
		}
	}))
	defer fake.Close()
	client := rajaongkir.New("kunci-tes")
	client.BaseURL = fake.URL
	a.s.cfg.RajaOngkir, a.s.cfg.ShipOrigin = client, 17545

	// Cek ongkir pertama: satu pencarian padanan dan satu hitung ongkir.
	var out struct {
		WeightGram int
		Options    []struct{ Cost int64 }
	}
	a.call(200, "POST", "/v1/me/shipping/cost", buyer.token, cart("31.74.02", 3)).get(t, &out)
	if out.WeightGram != 3*gram || len(out.Options) != 1 || out.Options[0].Cost != 12000 || len(calls) != 2 {
		t.Fatalf("hasil %+v, panggilan %v", out, calls)
	}
	want := fmt.Sprintf("courier=jne%%3Asicepat&destination=17600&origin=17545&price=lowest&weight=%d", 3*gram)
	if form != want {
		t.Fatalf("form = %s, want %s", form, want)
	}
	// Sama persis (juga lewat kode kelurahannya): tanpa panggilan. Berat lain: hanya hitung ongkir.
	a.call(200, "POST", "/v1/me/shipping/cost", buyer.token, cart("31.74.02.1001", 3))
	a.call(200, "POST", "/v1/me/shipping/cost", buyer.token, cart("31.74.02", 1))
	if len(calls) != 3 {
		t.Fatalf("panggilan %v", calls)
	}
	// Tidak ada padanan: dua pencarian sekali saja, lalu diingat.
	for range 2 {
		a.call(422, "POST", "/v1/me/shipping/cost", buyer.token, cart("32.76.06", 1))
	}
	if len(calls) != 5 {
		t.Fatalf("panggilan %v", calls)
	}
	a.call(422, "POST", "/v1/me/shipping/cost", buyer.token, cart("99.99.99", 1))
	a.call(422, "POST", "/v1/me/shipping/cost", buyer.token, cart("31.74", 1))
	a.call(422, "POST", "/v1/me/shipping/cost", buyer.token, obj{"regionCode": "31.74.02", "items": []obj{{"variantId": newID(), "quantity": 1}}})

	// Galat RajaOngkir tidak disimpan.
	for upstream, want := range map[int]int{429: 503, 401: 502, 500: 502} {
		status = upstream
		a.call(want, "POST", "/v1/me/shipping/cost", buyer.token, cart("31.74.02", 9))
	}

	// Lacak resi pesanan.
	status = 200
	var methodID, orderedBy string
	if err := a.s.db.QueryRow(t.Context(), `SELECT id FROM shipping_methods WHERE courier_code='jne' LIMIT 1`).Scan(&methodID); err != nil {
		t.Fatal(err)
	}
	var placed struct{ ID string }
	a.call(201, "POST", "/v1/me/orders", buyer.token, obj{"items": []obj{{"variantId": variant, "quantity": 1}},
		"addressId": buyer.address, "shippingMethodId": methodID, "paymentMethod": "qris"}).get(t, &placed)
	path := "/v1/me/orders/" + placed.ID + "/tracking"
	a.call(409, "GET", path, buyer.token, nil) // belum ada resi
	a.call(404, "GET", path, a.newBuyer("lain@example.com").token, nil)
	if err := a.s.db.QueryRow(t.Context(), `INSERT INTO shipments (id,order_id,method_id,fee,weight_gram,status,tracking_number)
		VALUES ($1,$2,$3,0,100,'shipped','RESI1') RETURNING order_id`, newID(), placed.ID, methodID).Scan(&orderedBy); err != nil {
		t.Fatal(err)
	}
	var track struct {
		TrackingNumber string
		Destination    *struct{ Name string }
		History        []rajaongkir.Event
	}
	before := len(calls)
	a.call(200, "GET", path, buyer.token, nil).get(t, &track)
	a.call(200, "GET", path, buyer.token, nil)
	if len(calls) != before+1 || trackQuery != "awb=RESI1&courier=jne&last_phone_number=0812" {
		t.Fatalf("panggilan %d, query %s", len(calls)-before, trackQuery)
	}
	h := track.History
	if track.Destination == nil || track.Destination.Name != "Kota Depok" || len(h) != 3 ||
		h[0].Lat == nil || *h[0].Lat > -6.3 || *h[0].Lat < -6.5 || // Depok
		h[1].Lat != nil || // tidak dikenal: jangan menebak
		h[2].Lat == nil || *h[2].Lat < -6.3 { // Jakarta, dari keterangan
		t.Fatalf("lacak %+v %+v", track.Destination, h)
	}
	a.advance(trackTTL + 1)
	a.call(200, "GET", path, a.login("/v1/auth/login", "ongkir@example.com"), nil)
	if len(calls) != before+2 {
		t.Fatal("hasil lacak tidak diambil ulang setelah kedaluwarsa")
	}
	if _, err := a.s.db.Exec(t.Context(), `UPDATE shipments SET tracking_number='BELUM' WHERE order_id=$1`, placed.ID); err != nil {
		t.Fatal(err)
	}
	status = 404
	if r := a.call(200, "GET", path, buyer.token, nil); !strings.Contains(r.raw, `"history":[]`) {
		t.Fatal(r.raw)
	}
	if _, err := a.s.db.Exec(t.Context(), `UPDATE shipments SET method_id=(SELECT id FROM shipping_methods WHERE courier_code='sicepat' LIMIT 1) WHERE order_id=$1`, placed.ID); err != nil {
		t.Fatal(err)
	}
	before = len(calls)
	if r := a.call(422, "GET", path, buyer.token, nil); !strings.Contains(r.raw, "tracking_unsupported") || len(calls) != before {
		t.Fatal(r.raw)
	}

	// Batas panggilan keluar per akun.
	for i := 1; ; i++ {
		res := a.send("POST", "/v1/me/shipping/cost", buyer.token, []byte(fmt.Sprintf(`{"regionCode":"31.74.02","items":[{"variantId":%q,"quantity":%d}]}`, variant, 10+i)), nil)
		if res.status == 429 {
			break
		}
		if i > 10 {
			t.Fatal("pembatas tidak aktif")
		}
	}
}
