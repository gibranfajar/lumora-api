// Package rajaongkir adalah klien Shipping Cost API RajaOngkir (Komerce): ongkos kirim dan lacak resi.
// Dokumentasi: https://rajaongkir.com/docs
package rajaongkir

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Client memanggil RajaOngkir. Key rahasia: hanya boleh ada di server.
type Client struct {
	Key     string
	BaseURL string
	HTTP    *http.Client
}

// New membuat klien.
func New(key string) *Client {
	return &Client{Key: key, BaseURL: "https://rajaongkir.komerce.id/api/v1", HTTP: &http.Client{Timeout: 10 * time.Second}}
}

// Error adalah jawaban galat dari RajaOngkir.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("rajaongkir %d: %s", e.Status, e.Message) }

// Destination adalah hasil pencarian wilayah. ID-nya dipakai untuk menghitung ongkir.
type Destination struct {
	ID          int    `json:"id"`
	Label       string `json:"label"`
	Province    string `json:"province"`
	City        string `json:"city"`
	District    string `json:"district"`
	Subdistrict string `json:"subdistrict"`
	ZipCode     string `json:"zipCode"`
}

// Cost adalah satu layanan kurir beserta ongkirnya untuk seluruh berat paket.
type Cost struct {
	CourierCode string `json:"courierCode"`
	CourierName string `json:"courierName"`
	Service     string `json:"service"`
	Description string `json:"description"`
	Cost        int64  `json:"cost"`
	ETD         string `json:"etd"` // teks dari kurir, bisa kosong
}

// Search mencari wilayah berdasarkan nama atau kode pos.
func (c *Client) Search(ctx context.Context, query string, limit int) ([]Destination, error) {
	q := url.Values{"search": {query}, "limit": {strconv.Itoa(limit)}, "offset": {"0"}}
	var rows []struct {
		ID          int    `json:"id"`
		Label       string `json:"label"`
		Province    string `json:"province_name"`
		City        string `json:"city_name"`
		District    string `json:"district_name"`
		Subdistrict string `json:"subdistrict_name"`
		ZipCode     string `json:"zip_code"`
	}
	if err := c.do(ctx, http.MethodGet, "/destination/domestic-destination?"+q.Encode(), nil, &rows); err != nil {
		return nil, err
	}
	out := make([]Destination, len(rows))
	for i, r := range rows {
		out[i] = Destination(r)
	}
	return out, nil
}

// Costs menghitung ongkir antar kelurahan, diurutkan dari yang termurah.
func (c *Client) Costs(ctx context.Context, origin, destination, weightGram int, couriers []string) ([]Cost, error) {
	form := url.Values{
		"origin": {strconv.Itoa(origin)}, "destination": {strconv.Itoa(destination)},
		"weight": {strconv.Itoa(weightGram)}, "courier": {strings.Join(couriers, ":")}, "price": {"lowest"},
	}
	var rows []struct {
		Name        string `json:"name"`
		Code        string `json:"code"`
		Service     string `json:"service"`
		Description string `json:"description"`
		Cost        int64  `json:"cost"`
		ETD         string `json:"etd"`
	}
	if err := c.do(ctx, http.MethodPost, "/calculate/domestic-cost", form, &rows); err != nil {
		return nil, err
	}
	out := make([]Cost, len(rows))
	for i, r := range rows {
		out[i] = Cost{CourierCode: r.Code, CourierName: r.Name, Service: r.Service, Description: r.Description, Cost: r.Cost, ETD: r.ETD}
	}
	return out, nil
}

// TrackableCouriers adalah kurir yang resinya bisa dilacak; daftarnya dari jawaban galat RajaOngkir.
// SiCepat tidak termasuk, walau ongkirnya bisa dihitung.
var TrackableCouriers = []string{"jne", "jnt", "ninja", "tiki", "pos", "anteraja", "sap", "lion", "wahana", "first", "spx"}

// Tracking adalah perjalanan satu resi.
type Tracking struct {
	Delivered bool    `json:"delivered"`
	Status    string  `json:"status"` // teks dari kurir
	History   []Event `json:"history"`
}

// Event adalah satu catatan perjalanan. RajaOngkir tidak memberi koordinat dan City bisa kosong;
// Lat dan Lng diisi server dari tabel wilayah.
type Event struct {
	Description string   `json:"description"`
	Date        string   `json:"date"`
	Time        string   `json:"time"`
	City        string   `json:"city"`
	Lat         *float64 `json:"lat,omitempty"`
	Lng         *float64 `json:"lng,omitempty"`
}

// Track melacak resi. phoneLast5 adalah 5 digit terakhir telepon penerima, diminta antara lain oleh JNE.
// Riwayat diurutkan dari yang terbaru.
func (c *Client) Track(ctx context.Context, courier, awb, phoneLast5 string) (Tracking, error) {
	q := url.Values{"awb": {awb}, "courier": {courier}}
	if phoneLast5 != "" {
		q.Set("last_phone_number", phoneLast5)
	}
	var data struct {
		Delivered bool `json:"delivered"`
		Summary   struct {
			Status string `json:"status"`
		} `json:"summary"`
		Manifest []struct {
			Description string `json:"manifest_description"`
			Date        string `json:"manifest_date"`
			Time        string `json:"manifest_time"`
			City        string `json:"city_name"`
		} `json:"manifest"`
	}
	if err := c.do(ctx, http.MethodPost, "/track/waybill?"+q.Encode(), nil, &data); err != nil {
		return Tracking{}, err
	}
	t := Tracking{Delivered: data.Delivered, Status: data.Summary.Status, History: make([]Event, len(data.Manifest))}
	for i, m := range data.Manifest {
		t.History[i] = Event{Description: m.Description, Date: m.Date, Time: m.Time, City: m.City}
	}
	slices.SortStableFunc(t.History, func(a, b Event) int { return strings.Compare(b.Date+" "+b.Time, a.Date+" "+a.Time) })
	return t, nil
}

func (c *Client) do(ctx context.Context, method, path string, form url.Values, out any) error {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("key", c.Key)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var env struct {
		Meta struct {
			Message string `json:"message"`
		} `json:"meta"`
		Data json.RawMessage `json:"data"`
	}
	err = json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&env)
	if res.StatusCode != http.StatusOK {
		return &Error{res.StatusCode, env.Meta.Message}
	}
	if err != nil {
		return fmt.Errorf("rajaongkir: jawaban tidak terbaca: %w", err)
	}
	return json.Unmarshal(env.Data, out)
}
