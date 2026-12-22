package api

// Wilayah dari tabel regions; ongkir dan lacak resi dari RajaOngkir. Ongkir di sini hanya untuk informasi:
// ongkir pesanan tetap dihitung dari zona dan tarif toko (checkout.go).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"lumora/internal/rajaongkir"
)

// Jawaban RajaOngkir disimpan di tabel rajaongkir_cache selama:
const (
	foreverTTL = 10 * 365 * 24 * time.Hour // padanan wilayah, resi yang sudah sampai
	costTTL    = 7 * 24 * time.Hour
	missTTL    = 24 * time.Hour // wilayah yang tidak ditemukan
	trackTTL   = 3 * time.Hour
	noTrackTTL = time.Hour // resi yang belum dikenal kurir
)

// cachedCall mengambil jawaban tersimpan, atau memanggil RajaOngkir lalu menyimpannya.
// Hanya panggilan keluar yang dibatasi per akun. Jawaban "tidak ditemukan" menjadi nilai kosong.
func cachedCall[T any](s *Server, ctx context.Context, customerID, key string, ttl func(T) time.Duration, call func() (T, error)) (out T, err error) {
	if s.cfg.RajaOngkir == nil {
		return out, fail(http.StatusServiceUnavailable, "unavailable", "layanan ongkir dan lacak resi belum diaktifkan")
	}
	now := s.now()
	err = s.db.QueryRow(ctx, `SELECT value FROM rajaongkir_cache WHERE key=$1 AND expires_at > $2`, key, now).Scan(&out)
	if !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	if !s.shipCalls.allow(customerID, now) {
		return out, fail(http.StatusTooManyRequests, "too_many_requests", "terlalu banyak permintaan, coba lagi beberapa menit lagi")
	}
	out, err = call()
	var re *rajaongkir.Error
	switch {
	case errors.As(err, &re) && re.Status == http.StatusNotFound:
		var empty T
		out = empty
	case errors.As(err, &re) && re.Status == http.StatusTooManyRequests:
		slog.Error("kuota RajaOngkir habis", "err", err)
		return out, fail(http.StatusServiceUnavailable, "shipping_quota", "kuota layanan ongkir habis, coba lagi besok")
	case err != nil:
		slog.Error("RajaOngkir gagal", "err", err)
		return out, fail(http.StatusBadGateway, "shipping_gateway", "layanan ongkir tidak bisa dihubungi, coba lagi")
	}
	value, err := json.Marshal(out)
	if err != nil {
		return out, err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO rajaongkir_cache (key,value,expires_at) VALUES ($1,$2,$3)
		ON CONFLICT (key) DO UPDATE SET value=excluded.value, expires_at=excluded.expires_at`, key, string(value), now.Add(ttl(out)))
	return out, err
}

func (s *Server) shippingRoutes() {
	// Wilayah dibaca dari database sendiri, tanpa memakai kuota RajaOngkir.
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

// Nama wilayah ditulis berbeda antara Kemendagri, RajaOngkir, dan kurir
// ("Kota Administrasi Jakarta Selatan" dan "JAKARTA SELATAN", "Setiabudi" dan "SETIA BUDI").
var (
	regionPrefix = regexp.MustCompile(`^(KABUPATEN|KAB\.?|KOTA)\s+(ADMINISTRASI\s+|ADM\.?\s+)?`)
	nonAlnum     = regexp.MustCompile(`[^A-Z0-9]+`)
)

func normName(name string) string {
	return nonAlnum.ReplaceAllString(regionPrefix.ReplaceAllString(strings.ToUpper(strings.TrimSpace(name)), ""), "")
}

// destinationID mencari padanan kecamatan di RajaOngkir. Sekali ketemu, disimpan selamanya.
// 0 berarti tidak ditemukan.
func (s *Server) destinationID(ctx context.Context, customerID, districtCode string) (int, error) {
	var district, city string
	err := s.db.QueryRow(ctx, `SELECT d.name, c.name FROM regions d JOIN regions c ON c.code=left(d.code,5) WHERE d.code=$1`, districtCode).Scan(&district, &city)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, invalid("regionCode tidak dikenal")
	} else if err != nil {
		return 0, err
	}
	ttl := func(id int) time.Duration {
		if id == 0 {
			return missTTL
		}
		return foreverTTL
	}
	return cachedCall(s, ctx, customerID, "dest/"+districtCode, ttl, func() (int, error) {
		shortCity := regionPrefix.ReplaceAllString(strings.ToUpper(city), "")
		// Pencarian kedua tanpa nama kota, bila ejaan gabungannya tidak dikenal RajaOngkir.
		for _, query := range []string{district + " " + shortCity, district} {
			found, err := s.cfg.RajaOngkir.Search(ctx, strings.ToLower(query), 50)
			var re *rajaongkir.Error
			if errors.As(err, &re) && re.Status == http.StatusNotFound {
				continue
			} else if err != nil {
				return 0, err
			}
			for _, d := range found {
				if normName(d.District) == normName(district) && normName(d.City) == normName(city) {
					return d.ID, nil
				}
			}
		}
		return 0, nil
	})
}

// shippingCost menghitung total ongkir keranjang. Berat diambil dari database, bukan dari klien.
func (s *Server) shippingCost(w http.ResponseWriter, r *http.Request, customerID string) error {
	var in struct {
		RegionCode string     `json:"regionCode"`
		Items      []cartItem `json:"items"`
	}
	if err := decode(w, r, &in); err != nil {
		return err
	}
	if len(in.RegionCode) != 8 && len(in.RegionCode) != 13 {
		return invalid("regionCode harus kode kecamatan atau kelurahan")
	}
	district := in.RegionCode[:8] // tarif kurir diambil per kecamatan
	if len(in.Items) == 0 || len(in.Items) > 50 {
		return invalid("items harus berisi 1 sampai 50 barang")
	}
	qty := map[string]int{}
	for _, it := range in.Items {
		if it.Quantity < 1 || it.Quantity > 99 {
			return invalid("quantity harus 1 sampai 99")
		}
		qty[strings.ToLower(it.VariantID)] += it.Quantity
	}
	ids := make([]string, 0, len(qty))
	for id := range qty {
		ids = append(ids, id)
	}
	rows, err := s.db.Query(r.Context(), `SELECT v.id, p.weight_gram FROM product_variants v JOIN products p ON p.id=v.product_id
		WHERE v.id = ANY($1::uuid[]) AND p.status='active' AND p.deleted_at IS NULL`, ids)
	if err != nil {
		return err
	}
	weight, found := 0, 0
	var id string
	var gram int
	if _, err := pgx.ForEachRow(rows, []any{&id, &gram}, func() error {
		weight, found = weight+gram*qty[id], found+1
		return nil
	}); err != nil {
		return err
	}
	if found != len(ids) {
		return invalid("ada barang yang tidak tersedia")
	}

	// Kurir mengikuti layanan yang diaktifkan di backoffice.
	rows, err = s.db.Query(r.Context(), `SELECT DISTINCT lower(courier_code) FROM shipping_methods WHERE is_active`)
	if err != nil {
		return err
	}
	couriers, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if len(couriers) == 0 {
		return invalid("tidak ada kurir yang aktif")
	}
	slices.Sort(couriers)

	destination, err := s.destinationID(r.Context(), customerID, district)
	if err != nil {
		return err
	}
	if destination == 0 {
		return invalid("wilayah ini belum dikenal layanan ongkir")
	}
	key := fmt.Sprintf("cost/%d/%d/%d/%s", s.cfg.ShipOrigin, destination, weight, strings.Join(couriers, ":"))
	ttl := func(options []rajaongkir.Cost) time.Duration {
		if len(options) == 0 {
			return missTTL
		}
		return costTTL
	}
	options, err := cachedCall(s, r.Context(), customerID, key, ttl, func() ([]rajaongkir.Cost, error) {
		return s.cfg.RajaOngkir.Costs(r.Context(), s.cfg.ShipOrigin, destination, weight, couriers)
	})
	if err != nil {
		return err
	}
	if options == nil {
		options = []rajaongkir.Cost{}
	}
	return reply(w, 200, map[string]any{"regionCode": in.RegionCode, "weightGram": weight, "options": options})
}

// orderTracking melacak resi pesanan milik pelanggan. Resi, kurir, dan telepon diambil dari database,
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
		Destination    *cityPoint `json:"destination"`
		rajaongkir.Tracking
	}
	var phone, city, province string
	err = s.db.QueryRow(r.Context(), `SELECT lower(coalesce(m.courier_code,'')), coalesce(m.courier_name,''), coalesce(m.service_name,''),
			coalesce(sh.tracking_number,''), sh.shipped_at, sh.delivered_at, coalesce(o.shipping_address->>'phone',''),
			coalesce(o.shipping_address->>'city',''), coalesce(o.shipping_address->>'province','')
		FROM orders o LEFT JOIN shipments sh ON sh.order_id=o.id LEFT JOIN shipping_methods m ON m.id=sh.method_id
		WHERE o.id=$1 AND o.customer_id=$2`, id, customerID).
		Scan(&out.CourierCode, &out.CourierName, &out.ServiceName, &out.TrackingNumber, &out.ShippedAt, &out.DeliveredAt, &phone, &city, &province)
	if err != nil {
		return err
	}
	if out.TrackingNumber == "" {
		return conflict("pesanan belum punya nomor resi")
	}
	if !slices.Contains(rajaongkir.TrackableCouriers, out.CourierCode) {
		return fail(http.StatusUnprocessableEntity, "tracking_unsupported", "resi %s belum bisa dilacak di aplikasi, cek di situs kurir", out.CourierName)
	}
	digits := strings.Map(func(c rune) rune {
		if c < '0' || c > '9' {
			return -1
		}
		return c
	}, phone)
	last5 := digits[max(0, len(digits)-5):]

	key := "track/" + out.CourierCode + "/" + out.TrackingNumber + "/" + last5
	ttl := func(t rajaongkir.Tracking) time.Duration {
		switch {
		case t.Delivered:
			return foreverTTL
		case len(t.History) == 0:
			return noTrackTTL // resi baru bisa butuh beberapa menit
		}
		return trackTTL
	}
	out.Tracking, err = cachedCall(s, r.Context(), customerID, key, ttl, func() (rajaongkir.Tracking, error) {
		return s.cfg.RajaOngkir.Track(r.Context(), out.CourierCode, out.TrackingNumber, last5)
	})
	if err != nil {
		return err
	}
	if out.Tracking.History == nil {
		out.Tracking.History = []rajaongkir.Event{}
	}

	cities, err := s.cityPoints(r.Context())
	if err != nil {
		return err
	}
	out.Destination = cities.find(city)
	if out.Destination == nil {
		out.Destination = cities.find(province)
	}
	for i := range out.History {
		e := &out.History[i]
		name := e.City
		// Sebagian kurir menaruh kota di keterangan, misalnya "... AT [JAKARTA]".
		if m := bracketed.FindStringSubmatch(e.Description); name == "" && m != nil {
			name = m[1]
		}
		if p := cities.find(name); p != nil {
			e.Lat, e.Lng = &p.Lat, &p.Lng
		}
	}
	return reply(w, 200, out)
}

var bracketed = regexp.MustCompile(`\[([^\]]+)\]`)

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
