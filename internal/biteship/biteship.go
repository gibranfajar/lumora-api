// Package biteship adalah klien Biteship: ongkos kirim dan lacak resi.
// Dokumentasi: https://biteship.com/id/docs
package biteship

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Client memanggil Biteship. Key rahasia: hanya boleh ada di server.
// Key "biteship_test." gratis; key "biteship_live." memotong saldo setiap permintaan.
type Client struct {
	Key     string
	BaseURL string
	HTTP    *http.Client
}

// New membuat klien.
func New(key string) *Client {
	return &Client{Key: key, BaseURL: "https://api.biteship.com", HTTP: &http.Client{Timeout: 10 * time.Second}}
}

// Error adalah jawaban galat dari Biteship.
type Error struct {
	Status  int
	Code    int
	Message string
	OrderID string // pesanan yang sudah ada, pada galat reference_id ganda
}

func (e *Error) Error() string {
	return fmt.Sprintf("biteship %d (%d): %s", e.Status, e.Code, e.Message)
}

// NotFound: kode pos tidak dikenal, tidak ada kurir ke tujuan, atau resi tidak ditemukan.
func (e *Error) NotFound() bool {
	return (e.Status == http.StatusNotFound && e.Code != 40400000) || e.Code == 40001001 || e.Code == 40001010 || e.Code == 40003001 || e.Code == 40003003
}

// Quota: saldo atau kuota habis, atau terlalu sering memanggil.
func (e *Error) Quota() bool {
	switch e.Status {
	case http.StatusPaymentRequired, http.StatusUnprocessableEntity, http.StatusTooManyRequests:
		return true
	}
	return false
}

// Unsupported: kurirnya tidak menyediakan pelacakan.
func (e *Error) Unsupported() bool { return e.Code == 40003002 }

// Cost adalah satu layanan kurir beserta ongkirnya untuk seluruh berat paket.
type Cost struct {
	CourierCode string `json:"courierCode"`
	CourierName string `json:"courierName"`
	Service     string `json:"service"`
	Description string `json:"description"`
	Cost        int64  `json:"cost"`
	ETD         string `json:"etd"`
}

// RateRequest adalah satu paket dari kode pos asal ke kode pos tujuan.
type RateRequest struct {
	Origin, Destination int
	WeightGram          int
	Value               int64 // nilai barang dalam Rupiah
	Couriers            []string
}

// Rates menghitung ongkir, diurutkan dari yang termurah.
func (c *Client) Rates(ctx context.Context, r RateRequest) ([]Cost, error) {
	in := map[string]any{
		"origin_postal_code": r.Origin, "destination_postal_code": r.Destination,
		"couriers": strings.Join(r.Couriers, ","),
		"items":    []map[string]any{{"name": "Pakaian", "value": r.Value, "weight": r.WeightGram, "quantity": 1}},
	}
	var out struct {
		Pricing []struct {
			CourierCode string `json:"courier_code"`
			CourierName string `json:"courier_name"`
			Service     string `json:"courier_service_code"`
			ServiceName string `json:"courier_service_name"`
			Price       int64  `json:"price"`
			Duration    string `json:"duration"`
		} `json:"pricing"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/rates/couriers", in, &out); err != nil {
		return nil, err
	}
	costs := make([]Cost, len(out.Pricing))
	for i, p := range out.Pricing {
		costs[i] = Cost{CourierCode: p.CourierCode, CourierName: p.CourierName, Service: p.Service, Description: p.ServiceName, Cost: p.Price, ETD: p.Duration}
	}
	slices.SortStableFunc(costs, func(a, b Cost) int { return int(a.Cost - b.Cost) })
	return costs, nil
}

// Tracking adalah perjalanan satu resi.
type Tracking struct {
	Delivered bool    `json:"delivered"`
	Status    string  `json:"status"`
	Link      string  `json:"link"` // halaman lacak publik Biteship, bila ada
	History   []Event `json:"history"`
}

// Event adalah satu catatan perjalanan. Biteship tidak memberi kota maupun koordinat;
// City, Lat, dan Lng diisi server dari keterangan bila nama kotanya dikenali.
type Event struct {
	Description string   `json:"description"`
	Status      string   `json:"status"`
	Date        string   `json:"date"` // WIB
	Time        string   `json:"time"`
	City        string   `json:"city"`
	Lat         *float64 `json:"lat,omitempty"`
	Lng         *float64 `json:"lng,omitempty"`
}

type entry struct {
	Note      string `json:"note"`
	Status    string `json:"status"`
	UpdatedAt string `json:"updated_at"`
}

var wib = time.FixedZone("WIB", 7*60*60)

// Track melacak resi kurir mana pun. Riwayat diurutkan dari yang terbaru.
func (c *Client) Track(ctx context.Context, courier, waybill string) (Tracking, error) {
	return c.track(ctx, "/v1/trackings/"+url.PathEscape(waybill)+"/couriers/"+url.PathEscape(courier))
}

// TrackByID melacak pengiriman yang dipesan lewat Biteship, memakai id pelacakannya.
func (c *Client) TrackByID(ctx context.Context, id string) (Tracking, error) {
	return c.track(ctx, "/v1/trackings/"+url.PathEscape(id))
}

func (c *Client) track(ctx context.Context, path string) (Tracking, error) {
	var out struct {
		Status  string  `json:"status"`
		Link    string  `json:"link"`
		History []entry `json:"history"`
	}
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return Tracking{}, err
	}
	history := out.History
	at := func(s string) time.Time { t, _ := time.Parse(time.RFC3339, s); return t }
	slices.Reverse(history) // Biteship mengirim dari yang terlama
	slices.SortStableFunc(history, func(a, b entry) int {
		return at(b.UpdatedAt).Compare(at(a.UpdatedAt))
	})
	t := Tracking{Delivered: out.Status == "delivered", Status: out.Status, Link: out.Link, History: make([]Event, len(history))}
	for i, h := range history {
		t.History[i] = Event{Description: h.Note, Status: h.Status}
		if when := at(h.UpdatedAt); !when.IsZero() {
			t.History[i].Date, t.History[i].Time = when.In(wib).Format("2006-01-02"), when.In(wib).Format("15:04:05")
		}
	}
	return t, nil
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", c.Key)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return err
	}
	var status struct {
		Success bool   `json:"success"`
		Error   string `json:"error"`
		Code    int    `json:"code"`
		Details struct {
			OrderID string `json:"order_id"`
		} `json:"details"`
	}
	err = json.Unmarshal(raw, &status)
	if res.StatusCode >= 300 || (err == nil && !status.Success) {
		return &Error{res.StatusCode, status.Code, status.Error, status.Details.OrderID}
	}
	if err != nil {
		return fmt.Errorf("biteship: jawaban tidak terbaca: %w", err)
	}
	return json.Unmarshal(raw, out)
}
