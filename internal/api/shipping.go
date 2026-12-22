package api

// Wilayah dari tabel regions; ongkir dan lacak resi dari Biteship.
// Checkout memakai tarif Biteship, dengan zona dan tarif toko sebagai cadangan.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"lumora/internal/biteship"
)

// Jawaban Biteship disimpan di tabel shipping_cache, karena tiap permintaan key live berbayar.
const (
	foreverTTL  = 10 * 365 * 24 * time.Hour // resi yang sudah sampai
	costTTL     = 7 * 24 * time.Hour
	missTTL     = 24 * time.Hour   // tujuan tanpa layanan
	trackTTL    = 30 * time.Minute // key live: Rp10 per lacak
	testTTL     = time.Minute      // key testing gratis, dan statusnya sering diubah saat mencoba
	noTrackTTL  = time.Hour        // resi yang belum dikenal kurir
	fallbackTTL = 15 * time.Minute // checkout memakai tarif toko setelah gagal
)

// cachedCall mengambil jawaban tersimpan, atau memanggil Biteship lalu menyimpannya.
// Hanya panggilan keluar yang dibatasi per akun. Jawaban "tidak ditemukan" menjadi nilai kosong.
func cachedCall[T any](s *Server, ctx context.Context, customerID, key string, ttl func(T) time.Duration, call func() (T, error)) (out T, err error) {
	if s.cfg.Biteship == nil {
		return out, fail(http.StatusServiceUnavailable, "unavailable", "layanan ongkir dan lacak resi belum diaktifkan")
	}
	// Permintaan bersamaan untuk kunci yang sama cukup satu panggilan keluar.
	v, err, _ := s.shipFlight.Do(key, func() (any, error) { return fetchCached(s, ctx, customerID, key, ttl, call) })
	out, _ = v.(T)
	return out, err
}

func fetchCached[T any](s *Server, ctx context.Context, customerID, key string, ttl func(T) time.Duration, call func() (T, error)) (out T, err error) {
	now := s.now()
	err = s.db.QueryRow(ctx, `SELECT value FROM shipping_cache WHERE key=$1 AND expires_at > $2`, key, now).Scan(&out)
	if !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	if !s.shipCalls.allow(customerID, now) {
		return out, fail(http.StatusTooManyRequests, "too_many_requests", "terlalu banyak permintaan, coba lagi beberapa menit lagi")
	}
	out, err = call()
	var be *biteship.Error
	switch {
	case errors.As(err, &be) && be.NotFound():
		var empty T
		out = empty
	case errors.As(err, &be) && be.Unsupported():
		return out, fail(http.StatusUnprocessableEntity, "tracking_unsupported", "resi kurir ini belum bisa dilacak di aplikasi, cek di situs kurir")
	case errors.As(err, &be) && be.Quota():
		slog.Error("saldo atau kuota Biteship habis", "err", err)
		return out, fail(http.StatusServiceUnavailable, "shipping_quota", "layanan ongkir sedang tidak tersedia, coba lagi nanti")
	case err != nil:
		slog.Error("Biteship gagal", "err", err)
		return out, fail(http.StatusBadGateway, "shipping_gateway", "layanan ongkir tidak bisa dihubungi, coba lagi")
	}
	value, err := json.Marshal(out)
	if err != nil {
		return out, err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO shipping_cache (key,value,expires_at) VALUES ($1,$2,$3)
		ON CONFLICT (key) DO UPDATE SET value=excluded.value, expires_at=excluded.expires_at`, key, string(value), now.Add(ttl(out)))
	return out, err
}

func (s *Server) shippingRoutes() {
	// Wilayah dibaca dari database sendiri, tanpa memanggil Biteship.
	list := func(pattern string, parentLen, childLen int) {
		s.customer(pattern, func(w http.ResponseWriter, r *http.Request, _ string) error {
			parent := r.PathValue("code")
			if parentLen > 0 && (len(parent) != parentLen || strings.Trim(parent, "0123456789.") != "") {
				return errNotFound
			}
			prefix := parent
			if prefix != "" {
				prefix += "."
			}
			rows, err := jsonRows(r.Context(), s.db, `SELECT jsonb_strip_nulls(jsonb_build_object('code',code,'name',name,'lat',lat,'lng',lng))
				FROM regions WHERE code LIKE $1 AND length(code)=$2 ORDER BY name`, prefix+"%", childLen)
			if err != nil {
				return err
			}
			return reply(w, 200, rows)
		})
	}
	list("GET /v1/me/regions/provinces", 0, 2)
	list("GET /v1/me/regions/provinces/{code}/cities", 2, 5)
	list("GET /v1/me/regions/cities/{code}/districts", 5, 8)
	list("GET /v1/me/regions/districts/{code}/subdistricts", 8, 13)

	// Setiap kata harus ada di nama lengkap (kelurahan, kecamatan, kota, provinsi).
	s.customer("GET /v1/me/regions/search", func(w http.ResponseWriter, r *http.Request, _ string) error {
		q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
		if len(q) < 3 || len(q) > 100 {
			return invalid("q harus 3 sampai 100 karakter")
		}
		rows, err := jsonRows(r.Context(), s.db, `SELECT jsonb_build_object('code',r.code,'name',r.name,'label',l.label)
			FROM regions r CROSS JOIN LATERAL (SELECT string_agg(a.name, ', ' ORDER BY length(a.code) DESC) AS label
				FROM regions a WHERE a.code IN (r.code, left(r.code,8), left(r.code,5), left(r.code,2))) l
			WHERE EXISTS (SELECT 1 FROM unnest($1::text[]) w WHERE strpos(lower(r.name), w) > 0)
				AND NOT EXISTS (SELECT 1 FROM unnest($1::text[]) w WHERE strpos(lower(l.label), w) = 0)
			ORDER BY length(r.code), r.name, r.code LIMIT 20`, strings.Fields(q))
		if err != nil {
			return err
		}
		return reply(w, 200, rows)
	})

	s.customer("POST /v1/me/shipping/cost", s.shippingCost)
	s.customer("GET /v1/me/orders/{id}/tracking", s.orderTracking)
}

// Nama wilayah ditulis berbeda antara Kemendagri dan kurir
// ("Kota Administrasi Jakarta Selatan" dan "JAKARTA SELATAN").
var (
	regionPrefix = regexp.MustCompile(`^(KABUPATEN|KAB\.?|KOTA)\s+(ADMINISTRASI\s+|ADM\.?\s+)?`)
	nonAlnum     = regexp.MustCompile(`[^A-Z0-9]+`)
)

func normName(name string) string {
	return nonAlnum.ReplaceAllString(regionPrefix.ReplaceAllString(strings.ToUpper(strings.TrimSpace(name)), ""), "")
}

// shippingCost menghitung total ongkir keranjang. Berat diambil dari database, bukan dari klien.
func (s *Server) shippingCost(w http.ResponseWriter, r *http.Request, customerID string) error {
	var in struct {
		PostalCode string     `json:"postalCode"`
		Items      []cartItem `json:"items"`
	}
	if err := decode(w, r, &in); err != nil {
		return err
	}
	if !postalCode.MatchString(in.PostalCode) {
		return invalid("postalCode harus 5 angka")
	}
	qty, ids, err := cartQuantities(in.Items)
	if err != nil {
		return err
	}
	weight, value, err := s.cartTotals(r.Context(), qty, ids)
	if err != nil {
		return err
	}
	couriers, err := s.activeCouriers(r.Context())
	if err != nil {
		return err
	}
	if len(couriers) == 0 {
		return invalid("tidak ada kurir yang aktif")
	}
	options, err := s.rates(r.Context(), customerID, in.PostalCode, weight, value, couriers)
	if err != nil {
		return err
	}
	return reply(w, 200, map[string]any{"postalCode": in.PostalCode, "weightGram": weight, "options": options})
}

// cartQuantities menjumlahkan barang per varian setelah memeriksa batasnya.
func cartQuantities(items []cartItem) (qty map[string]int, ids []string, err error) {
	if len(items) == 0 || len(items) > 50 {
		return nil, nil, invalid("items harus berisi 1 sampai 50 barang")
	}
	qty = map[string]int{}
	for _, it := range items {
		if it.Quantity < 1 || it.Quantity > 99 {
			return nil, nil, invalid("quantity harus 1 sampai 99")
		}
		qty[strings.ToLower(it.VariantID)] += it.Quantity
	}
	for id := range qty {
		ids = append(ids, id)
	}
	return qty, ids, nil
}

// cartTotals menghitung berat dan nilai barang dari database, bukan dari klien.
func (s *Server) cartTotals(ctx context.Context, qty map[string]int, ids []string) (weight int, value int64, err error) {
	rows, err := s.db.Query(ctx, `SELECT v.id, p.weight_gram, p.price FROM product_variants v JOIN products p ON p.id=v.product_id
		WHERE v.id = ANY($1::uuid[]) AND p.status='active' AND p.deleted_at IS NULL`, ids)
	if err != nil {
		return 0, 0, err
	}
	found := 0
	var id string
	var gram int
	var price int64
	if _, err := pgx.ForEachRow(rows, []any{&id, &gram, &price}, func() error {
		weight, value, found = weight+gram*qty[id], value+price*int64(qty[id]), found+1
		return nil
	}); err != nil {
		return 0, 0, err
	}
	if found != len(ids) {
		return 0, 0, invalid("ada barang yang tidak tersedia")
	}
	return weight, value, nil
}

// activeCouriers mengikuti layanan pengiriman yang diaktifkan di backoffice.
func (s *Server) activeCouriers(ctx context.Context) ([]string, error) {
	rows, err := s.db.Query(ctx, `SELECT DISTINCT lower(courier_code) FROM shipping_methods WHERE is_active ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// rates adalah tarif Biteship ke satu kode pos.
func (s *Server) rates(ctx context.Context, customerID, destination string, weight int, value int64, couriers []string) ([]biteship.Cost, error) {
	to, err := strconv.Atoi(destination)
	if err != nil {
		return nil, invalid("kode pos tidak valid")
	}
	key := fmt.Sprintf("bs/cost/%d/%d/%d/%s", s.cfg.ShipOrigin, to, weight, strings.Join(couriers, ","))
	ttl := func(options []biteship.Cost) time.Duration {
		if len(options) == 0 {
			return missTTL
		}
		return costTTL
	}
	options, err := cachedCall(s, ctx, customerID, key, ttl, func() ([]biteship.Cost, error) {
		return s.cfg.Biteship.Rates(ctx, biteship.RateRequest{Origin: s.cfg.ShipOrigin, Destination: to, WeightGram: weight, Value: value, Couriers: couriers})
	})
	if options == nil {
		options = []biteship.Cost{}
	}
	return options, err
}

// liveRates mengambil tarif Biteship untuk checkout. nil berarti pakai tarif zona toko: kunci kosong,
// kode pos tidak valid, saldo habis, atau gangguan. Checkout tidak pernah gagal karena Biteship.
// Dipanggil di luar transaksi agar panggilan keluar tidak menahan kunci stok.
func (s *Server) liveRates(ctx context.Context, customerID string, in checkoutInput) []biteship.Cost {
	if s.cfg.Biteship == nil {
		return nil
	}
	qty, ids, err := cartQuantities(in.Items)
	if err != nil {
		return nil // input salah dilaporkan oleh price()
	}
	var destination string
	if err := s.db.QueryRow(ctx, `SELECT postal_code FROM customer_addresses WHERE id=$1 AND customer_id=$2`,
		in.AddressID, customerID).Scan(&destination); err != nil || !postalCode.MatchString(destination) {
		return nil
	}
	weight, value, err := s.cartTotals(ctx, qty, ids)
	if err != nil {
		return nil
	}
	// Setelah gagal, akun ini memakai tarif toko dulu, supaya harga di quote sama dengan saat memesan.
	mark, now := fmt.Sprintf("bs/store/%s/%s/%d", customerID, destination, weight), s.now()
	var marked bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM shipping_cache WHERE key=$1 AND expires_at > $2)`, mark, now).Scan(&marked); err != nil || marked {
		return nil
	}
	couriers, err := s.activeCouriers(ctx)
	if err != nil || len(couriers) == 0 {
		return nil
	}
	options, err := s.rates(ctx, customerID, destination, weight, value, couriers)
	if err != nil {
		slog.Warn("checkout memakai tarif toko", "err", err)
		if _, err := s.db.Exec(ctx, `INSERT INTO shipping_cache (key,value,expires_at) VALUES ($1,'null',$2)
			ON CONFLICT (key) DO UPDATE SET expires_at=excluded.expires_at`, mark, now.Add(fallbackTTL)); err != nil {
			slog.Error("tanda tarif toko gagal disimpan", "err", err)
		}
		return nil
	}
	return options
}

// JNE menamai layanan dalam kota CTC, padanan REG dan YES.
var serviceAlias = map[string]string{"jne/reg": "ctc", "jne/yes": "ctcyes"}

var daysRange = regexp.MustCompile(`^(\d+)(?: - (\d+))? days?$`)

// etdDays meringkas lama kirim Biteship: "1 - 2 days" menjadi "1-2". Kosong bila bukan dalam hari.
func etdDays(etd string) string {
	m := daysRange.FindStringSubmatch(etd)
	switch {
	case m == nil:
		return ""
	case m[2] == "" || m[2] == m[1]:
		return m[1]
	}
	return m[1] + "-" + m[2]
}

// matchService mencari layanan toko (kode kurir dan layanan) di antara tarif Biteship.
func matchService(courier, service string, options []biteship.Cost) (biteship.Cost, bool) {
	for _, want := range []string{service, serviceAlias[courier+"/"+service]} {
		for _, o := range options {
			if want != "" && strings.EqualFold(o.CourierCode, courier) && strings.EqualFold(o.Service, want) && o.Cost > 0 {
				return o, true
			}
		}
	}
	return biteship.Cost{}, false
}

// liveFee mencari tarif Biteship untuk satu layanan pengiriman toko.
func liveFee(ctx context.Context, q querier, methodID string, options []biteship.Cost) (biteship.Cost, bool, error) {
	var none biteship.Cost
	if len(options) == 0 {
		return none, false, nil
	}
	var courier, service string
	err := q.QueryRow(ctx, `SELECT lower(courier_code), lower(service_code) FROM shipping_methods WHERE id=$1 AND is_active`, methodID).Scan(&courier, &service)
	if errors.Is(err, pgx.ErrNoRows) {
		return none, false, nil
	} else if err != nil {
		return none, false, err
	}
	option, ok := matchService(courier, service, options)
	return option, ok, nil
}

// orderTracking melacak resi pesanan milik pelanggan. Resi dan kurir diambil dari database,
// sehingga endpoint ini tidak bisa dipakai melacak resi sembarang.
func (s *Server) orderTracking(w http.ResponseWriter, r *http.Request, customerID string) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	var out struct {
		CourierCode    string     `json:"courierCode"`
		CourierName    string     `json:"courierName"`
		ServiceName    string     `json:"serviceName"`
		TrackingNumber string     `json:"trackingNumber"`
		ShippedAt      *time.Time `json:"shippedAt"`
		DeliveredAt    *time.Time `json:"deliveredAt"`
		Origin         *cityPoint `json:"origin"`
		Destination    *cityPoint `json:"destination"`
		biteship.Tracking
	}
	var city, province, trackingID string
	err = s.db.QueryRow(r.Context(), `SELECT lower(coalesce(m.courier_code,'')), coalesce(m.courier_name,''), coalesce(m.service_name,''),
			coalesce(sh.tracking_number,''), sh.shipped_at, sh.delivered_at,
			coalesce(o.shipping_address->>'city',''), coalesce(o.shipping_address->>'province',''), coalesce(b.tracking_id,'')
		FROM orders o LEFT JOIN shipments sh ON sh.order_id=o.id LEFT JOIN shipping_methods m ON m.id=sh.method_id
		LEFT JOIN biteship_orders b ON b.order_id=o.id AND b.waybill_id=sh.tracking_number
		WHERE o.id=$1 AND o.customer_id=$2`, id, customerID).
		Scan(&out.CourierCode, &out.CourierName, &out.ServiceName, &out.TrackingNumber, &out.ShippedAt, &out.DeliveredAt, &city, &province, &trackingID)
	if err != nil {
		return err
	}
	if out.TrackingNumber == "" {
		return conflict("pesanan belum punya nomor resi")
	}
	key := "bs/track/" + out.CourierCode + "/" + out.TrackingNumber
	ttl := func(t biteship.Tracking) time.Duration {
		switch {
		case t.Delivered:
			return foreverTTL
		case len(t.History) == 0:
			return noTrackTTL // resi baru bisa butuh beberapa menit
		case strings.HasPrefix(s.cfg.Biteship.Key, "biteship_test."):
			return testTTL
		}
		return trackTTL
	}
	out.Tracking, err = cachedCall(s, r.Context(), customerID, key, ttl, func() (biteship.Tracking, error) {
		if trackingID != "" { // dipesan lewat Biteship
			return s.cfg.Biteship.TrackByID(r.Context(), trackingID)
		}
		return s.cfg.Biteship.Track(r.Context(), out.CourierCode, out.TrackingNumber)
	})
	if err != nil {
		return err
	}
	if out.Tracking.History == nil {
		out.Tracking.History = []biteship.Event{}
	}

	cities, err := s.cityPoints(r.Context())
	if err != nil {
		return err
	}
	var storeAddress string
	if err := s.db.QueryRow(r.Context(), `SELECT address FROM store_settings`).Scan(&storeAddress); err != nil {
		return err
	}
	out.Origin = cities.inAddress(storeAddress)
	out.Destination = cities.find(city)
	if out.Destination == nil {
		out.Destination = cities.find(province)
	}
	for i := range out.History {
		e := &out.History[i]
		if p := cities.inNote(e.Description); p != nil {
			e.City, e.Lat, e.Lng = p.Name, &p.Lat, &p.Lng
		}
	}
	return reply(w, 200, out)
}

var (
	bracketed = regexp.MustCompile(`\[([^\]]+)\]`)
	// Kata sesudah "di", "ke", dan sejenisnya sering nama kota.
	afterPlace = regexp.MustCompile(`(?i)\b(?:di|ke|dari|at|in|to|from)\s+`)
)

// inNote mencari kota di keterangan kurir: dalam kurung siku, atau tepat sesudah "di"/"ke".
// Kata lain sengaja diabaikan agar tidak menebak.
func (c cityIndex) inNote(note string) *cityPoint {
	if m := bracketed.FindStringSubmatch(note); m != nil {
		return c.find(m[1])
	}
	for _, at := range afterPlace.FindAllStringIndex(note, -1) {
		words := strings.FieldsFunc(strings.ToUpper(note[at[1]:]), func(r rune) bool { return (r < 'A' || r > 'Z') && (r < '0' || r > '9') })
		for n := min(len(words), 4); n > 0; n-- {
			if p, ok := c[strings.Join(words[:n], "")]; ok {
				return &p
			}
		}
	}
	return nil
}

type cityPoint struct {
	Name string  `json:"name"`
	Lat  float64 `json:"lat"`
	Lng  float64 `json:"lng"`
}

type cityIndex map[string]cityPoint

// cityPoints memuat titik semua provinsi dan kota/kabupaten (sekitar 550 baris).
func (s *Server) cityPoints(ctx context.Context) (cityIndex, error) {
	// Urutan menentukan pemenang nama yang sama: kota sebelum kabupaten sebelum provinsi.
	rows, err := s.db.Query(ctx, `SELECT name, lat, lng FROM regions WHERE length(code) <= 5 AND lat IS NOT NULL
		ORDER BY length(code) DESC, name LIKE 'Kota %' DESC, code`)
	if err != nil {
		return nil, err
	}
	points, err := pgx.CollectRows(rows, pgx.RowToStructByPos[cityPoint])
	if err != nil {
		return nil, err
	}
	index := cityIndex{}
	add := func(key string, p cityPoint) {
		if _, ok := index[key]; !ok {
			index[key] = p
		}
	}
	for _, p := range points {
		add(nonAlnum.ReplaceAllString(strings.ToUpper(p.Name), ""), p) // nama lengkap: "KABUPATENBOGOR"
		add(normName(p.Name), p)                                       // nama pendek: "BOGOR"
		if p.Name == "DKI Jakarta" {
			add("JAKARTA", p)
		}
	}
	return index, nil
}

// inAddress mencari kota dari belakang alamat ("..., 12190 Jakarta, Indonesia"), supaya nama jalan
// yang sama dengan nama kota tidak menang.
func (c cityIndex) inAddress(address string) *cityPoint {
	parts := strings.Split(address, ",")
	for i := len(parts) - 1; i >= 0; i-- {
		if p := c.find(parts[i]); p != nil {
			return p
		}
	}
	return nil
}

// find mencari nama kota di teks kurir, misalnya "HUB JAKARTA SELATAN". Rangkaian kata terpanjang menang.
func (c cityIndex) find(text string) *cityPoint {
	text = strings.ToUpper(text)
	if p, ok := c[nonAlnum.ReplaceAllString(text, "")]; ok {
		return &p
	}
	words := strings.FieldsFunc(text, func(r rune) bool { return (r < 'A' || r > 'Z') && (r < '0' || r > '9') })
	for n := len(words); n > 0; n-- {
		for i := 0; i+n <= len(words); i++ {
			if p, ok := c[strings.Join(words[i:i+n], "")]; ok {
				return &p
			}
		}
	}
	return nil
}
