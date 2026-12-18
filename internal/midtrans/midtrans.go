// Package midtrans adalah klien Snap (halaman bayar) dan Core API (charge, status, expire, refund).
// Dokumentasi: https://docs.midtrans.com
package midtrans

import (
	"bytes"
	"context"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client memanggil Midtrans dengan Server Key. Server Key rahasia: hanya boleh ada di server.
type Client struct {
	ServerKey string
	SnapURL   string // tanpa garis miring di akhir
	APIURL    string
	// NotificationURL, bila diisi, menimpa Payment Notification URL di dashboard.
	NotificationURL string
	FinishURL       string // tujuan setelah pembeli selesai di halaman bayar
	HTTP            *http.Client
}

// New membuat klien sandbox atau produksi.
func New(serverKey string, production bool) *Client {
	c := &Client{ServerKey: serverKey, SnapURL: "https://app.sandbox.midtrans.com", APIURL: "https://api.sandbox.midtrans.com", HTTP: &http.Client{Timeout: 10 * time.Second}}
	if production {
		c.SnapURL, c.APIURL = "https://app.midtrans.com", "https://api.midtrans.com"
	}
	return c
}

// ErrNotFound: transaksi belum ada di Core API (mis. pembeli belum memilih metode di halaman Snap).
var ErrNotFound = errors.New("midtrans: transaksi tidak ditemukan")

// Error adalah penolakan dari Midtrans.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return "midtrans " + e.Code + ": " + e.Message }

// Item adalah satu baris item_details. Price boleh negatif untuk potongan.
type Item struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Price    int64  `json:"price"`
	Quantity int    `json:"quantity"`
}

// Address adalah alamat pengiriman pada customer_details.
type Address struct {
	FirstName   string `json:"first_name,omitempty"`
	Phone       string `json:"phone,omitempty"`
	Address     string `json:"address,omitempty"`
	City        string `json:"city,omitempty"`
	PostalCode  string `json:"postal_code,omitempty"`
	CountryCode string `json:"country_code,omitempty"`
}

// Customer adalah customer_details.
type Customer struct {
	FirstName       string   `json:"first_name,omitempty"`
	LastName        string   `json:"last_name,omitempty"`
	Email           string   `json:"email,omitempty"`
	Phone           string   `json:"phone,omitempty"`
	ShippingAddress *Address `json:"shipping_address,omitempty"`
}

// Transaction adalah permintaan membuat halaman bayar.
type Transaction struct {
	OrderID         string // unik per percobaan bayar, maksimal 50 karakter
	Amount          int64  // harus sama dengan jumlah Items
	Items           []Item
	Customer        Customer
	EnabledPayments []string
	Start           time.Time
	ExpiryMinutes   int
}

// Page adalah halaman bayar Snap.
type Page struct {
	Token       string `json:"token"`
	RedirectURL string `json:"redirect_url"`
}

// CreateTransaction membuat token dan URL halaman bayar Snap.
func (c *Client) CreateTransaction(ctx context.Context, t Transaction) (Page, error) {
	body := map[string]any{
		"transaction_details": map[string]any{"order_id": t.OrderID, "gross_amount": t.Amount},
		"item_details":        t.Items,
		"customer_details":    t.Customer,
		"enabled_payments":    t.EnabledPayments,
		"credit_card":         map[string]any{"secure": true}, // 3-D Secure
		"expiry": map[string]any{
			"start_time": midtransTime(t.Start),
			"unit":       "minute",
			"duration":   t.ExpiryMinutes,
		},
	}
	if c.FinishURL != "" {
		body["callbacks"] = map[string]string{"finish": c.FinishURL}
	}
	var out struct {
		Page
		ErrorMessages []string `json:"error_messages"`
	}
	status, err := c.do(ctx, http.MethodPost, c.SnapURL+"/snap/v1/transactions", body, c.notificationHeader(), &out)
	if err != nil {
		return Page{}, err
	}
	if status != http.StatusCreated || out.Token == "" || out.RedirectURL == "" {
		return Page{}, &Error{strconv.Itoa(status), strings.Join(out.ErrorMessages, "; ")}
	}
	return out.Page, nil
}

// midtransTime memakai format waktu yang diminta Midtrans, dalam WIB.
func midtransTime(t time.Time) string {
	return t.In(time.FixedZone("WIB", 7*3600)).Format("2006-01-02 15:04:05 -0700")
}

func (c *Client) notificationHeader() map[string]string {
	if c.NotificationURL == "" {
		return nil
	}
	return map[string]string{"X-Override-Notification": c.NotificationURL}
}

// Refund adalah satu entri pada riwayat refund transaksi.
type Refund struct {
	Key    string `json:"refund_key"`
	Amount string `json:"refund_amount"`
}

// Status adalah jawaban Get Status / notifikasi.
type Status struct {
	StatusCode        string   `json:"status_code"`
	StatusMessage     string   `json:"status_message"`
	OrderID           string   `json:"order_id"`
	GrossAmount       string   `json:"gross_amount"`
	TransactionStatus string   `json:"transaction_status"`
	FraudStatus       string   `json:"fraud_status"`
	PaymentType       string   `json:"payment_type"`
	SignatureKey      string   `json:"signature_key"`
	Refunds           []Refund `json:"refunds"`
}

// Hasil yang dikenal backend.
type Outcome string

const (
	Paid       Outcome = "paid"
	Pending    Outcome = "pending"
	Failed     Outcome = "failed"
	Expired    Outcome = "expired"
	Refunded   Outcome = "refunded"
	Chargeback Outcome = "chargeback"
)

// Outcome menerjemahkan transaction_status dan fraud_status. Status yang tidak dikenal dianggap Pending.
func (s Status) Outcome() Outcome {
	fraud := strings.ToLower(s.FraudStatus)
	switch strings.ToLower(s.TransactionStatus) {
	case "settlement", "capture":
		// "challenge": menunggu keputusan di dashboard; belum boleh dianggap dibayar.
		switch fraud {
		case "", "accept":
			return Paid
		case "deny":
			return Failed
		}
		return Pending
	case "deny", "cancel", "failure":
		return Failed
	case "expire":
		return Expired
	case "refund", "partial_refund":
		return Refunded
	case "chargeback", "partial_chargeback":
		return Chargeback
	}
	return Pending
}

// Amount mengubah gross_amount ("10000.00") menjadi Rupiah bulat.
func (s Status) Amount() (int64, error) {
	whole, fraction, _ := strings.Cut(s.GrossAmount, ".")
	if strings.Trim(fraction, "0") != "" {
		return 0, fmt.Errorf("midtrans: gross_amount %q bukan Rupiah bulat", s.GrossAmount)
	}
	return strconv.ParseInt(whole, 10, 64)
}

// Signature = SHA512(order_id + status_code + gross_amount + ServerKey).
func (c *Client) Signature(orderID, statusCode, grossAmount string) string {
	sum := sha512.Sum512([]byte(orderID + statusCode + grossAmount + c.ServerKey))
	return hex.EncodeToString(sum[:])
}

// VerifySignature memeriksa signature_key notifikasi.
func (c *Client) VerifySignature(s Status) bool {
	return subtle.ConstantTimeCompare([]byte(s.SignatureKey), []byte(c.Signature(s.OrderID, s.StatusCode, s.GrossAmount))) == 1
}

// Status membaca status terkini dari Midtrans.
func (c *Client) Status(ctx context.Context, orderID string) (Status, error) {
	var out Status
	if _, err := c.do(ctx, http.MethodGet, c.api(orderID, "status"), nil, nil, &out); err != nil {
		return out, err
	}
	switch {
	case out.StatusCode == "404":
		return out, ErrNotFound
	case out.TransactionStatus == "" || out.OrderID != orderID:
		return out, &Error{out.StatusCode, out.StatusMessage}
	}
	return out, nil
}

// action memanggil expire, cancel, atau refund dan memeriksa status_code pada body.
func (c *Client) action(ctx context.Context, orderID, name string, body any, success string) error {
	var out Status
	if _, err := c.do(ctx, http.MethodPost, c.api(orderID, name), body, nil, &out); err != nil {
		return err
	}
	if strings.HasPrefix(out.StatusCode, "5") {
		return fmt.Errorf("midtrans: gangguan %s %s", out.StatusCode, out.StatusMessage)
	}
	switch out.StatusCode {
	case success:
		return nil
	case "404":
		return ErrNotFound
	}
	return &Error{out.StatusCode, out.StatusMessage}
}

// Expire menutup transaksi yang belum dibayar.
func (c *Client) Expire(ctx context.Context, orderID string) error {
	return c.action(ctx, orderID, "expire", nil, "407")
}

// Cancel membatalkan transaksi yang belum settlement (mis. kartu berstatus capture).
func (c *Client) Cancel(ctx context.Context, orderID string) error {
	return c.action(ctx, orderID, "cancel", nil, "200")
}

// Refund mengembalikan dana transaksi settlement. key yang sama aman dikirim ulang.
func (c *Client) Refund(ctx context.Context, orderID, key string, amount int64, reason string) error {
	return c.action(ctx, orderID, "refund", map[string]any{"refund_key": key, "amount": amount, "reason": reason}, "200")
}

func (c *Client) api(orderID, action string) string {
	return c.APIURL + "/v2/" + url.PathEscape(orderID) + "/" + action
}

func (c *Client) do(ctx context.Context, method, target string, body any, header map[string]string, out any) (int, error) {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return 0, err
	}
	req.SetBasicAuth(c.ServerKey, "")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return 0, fmt.Errorf("midtrans: %w", err)
	}
	defer res.Body.Close()
	// Gangguan di Midtrans bersifat sementara, bukan penolakan (*Error).
	if res.StatusCode >= http.StatusInternalServerError {
		return res.StatusCode, fmt.Errorf("midtrans: gangguan HTTP %d", res.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(out); err != nil {
		return res.StatusCode, fmt.Errorf("midtrans: jawaban HTTP %d bukan JSON: %w", res.StatusCode, err)
	}
	return res.StatusCode, nil
}
