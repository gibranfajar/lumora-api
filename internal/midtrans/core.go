package midtrans

// Core API charge: aplikasi menampilkan sendiri nomor VA, kode bayar, atau QR (tanpa halaman Snap).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// Jenis kanal pembayaran.
const (
	TypeQRIS           = "qris"
	TypeVirtualAccount = "virtual_account"
	TypeRetail         = "retail" // bayar di kasir gerai
)

// Channel adalah satu pilihan bayar Core API.
type Channel struct {
	Code string `json:"code"`
	Name string `json:"name"`
	Type string `json:"type"`
}

// SeaBank sengaja tidak ada: Core API tidak mendukungnya, dan nama bank yang tidak dikenal
// dibalas Midtrans dengan VA Permata, bukan ditolak.
var channels = []Channel{
	{"qris", "QRIS", TypeQRIS},
	{"bca_va", "BCA Virtual Account", TypeVirtualAccount},
	{"mandiri_va", "Mandiri Bill Payment", TypeVirtualAccount},
	{"bni_va", "BNI Virtual Account", TypeVirtualAccount},
	{"bri_va", "BRI Virtual Account", TypeVirtualAccount},
	{"bsi_va", "BSI Virtual Account", TypeVirtualAccount},
	{"permata_va", "Permata Virtual Account", TypeVirtualAccount},
	{"cimb_va", "CIMB Niaga Virtual Account", TypeVirtualAccount},
	{"alfamart", "Alfamart", TypeRetail},
	{"indomaret", "Indomaret", TypeRetail},
}

// Channels mengembalikan semua kanal sesuai urutan tampil.
func Channels() []Channel { return slices.Clone(channels) }

// ChannelByCode mencari kanal menurut kodenya.
func ChannelByCode(code string) (Channel, bool) {
	i := slices.IndexFunc(channels, func(c Channel) bool { return c.Code == code })
	if i < 0 {
		return Channel{}, false
	}
	return channels[i], true
}

// Instruction adalah data yang dibutuhkan pembeli untuk membayar. Hanya kolom milik kanalnya yang terisi.
type Instruction struct {
	Channel     string `json:"channel"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	VANumber    string `json:"vaNumber,omitempty"`
	BillerCode  string `json:"billerCode,omitempty"` // Mandiri
	BillKey     string `json:"billKey,omitempty"`    // Mandiri
	PaymentCode string `json:"paymentCode,omitempty"`
	QRString    string `json:"qrString,omitempty"`
	QRImageURL  string `json:"qrImageUrl,omitempty"`
}

type chargeResponse struct {
	StatusCode      string   `json:"status_code"`
	StatusMessage   string   `json:"status_message"`
	Validation      []string `json:"validation_messages"`
	OrderID         string   `json:"order_id"`
	PermataVANumber string   `json:"permata_va_number"`
	BillerCode      string   `json:"biller_code"`
	BillKey         string   `json:"bill_key"`
	PaymentCode     string   `json:"payment_code"`
	QRString        string   `json:"qr_string"`
	VANumbers       []struct {
		Bank   string `json:"bank"`
		Number string `json:"va_number"`
	} `json:"va_numbers"`
	Actions []struct {
		Name string `json:"name"`
		URL  string `json:"url"`
	} `json:"actions"`
}

// Charge membuat transaksi Core API. t.EnabledPayments diabaikan.
// Kanal yang ditolak Midtrans (mis. belum diaktifkan) dikembalikan sebagai *Error.
func (c *Client) Charge(ctx context.Context, t Transaction, code string) (Instruction, error) {
	ch, ok := ChannelByCode(code)
	if !ok {
		return Instruction{}, fmt.Errorf("midtrans: kanal %q tidak dikenal", code)
	}
	body := map[string]any{
		"transaction_details": map[string]any{"order_id": t.OrderID, "gross_amount": t.Amount},
		"item_details":        t.Items,
		"customer_details":    t.Customer,
		"custom_expiry": map[string]any{
			"order_time":      midtransTime(t.Start),
			"expiry_duration": t.ExpiryMinutes,
			"unit":            "minute",
		},
	}
	bank := strings.TrimSuffix(ch.Code, "_va")
	switch ch.Code {
	case "qris":
		body["payment_type"], body["qris"] = "qris", map[string]string{"acquirer": "gopay"}
	case "mandiri_va":
		// Batas Midtrans: bill_info1 10 karakter, bill_info2 30.
		body["payment_type"], body["echannel"] = "echannel", map[string]string{"bill_info1": "Pembayaran", "bill_info2": "Pesanan Lumora"}
	case "permata_va":
		body["payment_type"] = "permata"
	case "alfamart", "indomaret":
		body["payment_type"], body["cstore"] = "cstore", map[string]string{"store": ch.Code}
	default:
		body["payment_type"], body["bank_transfer"] = "bank_transfer", map[string]string{"bank": bank}
	}

	var out chargeResponse
	if _, err := c.do(ctx, http.MethodPost, c.APIURL+"/v2/charge", body, c.notificationHeader(), &out); err != nil {
		return Instruction{}, err
	}
	if strings.HasPrefix(out.StatusCode, "5") {
		return Instruction{}, fmt.Errorf("midtrans: gangguan %s %s", out.StatusCode, out.StatusMessage)
	}
	if out.StatusCode != "201" || out.OrderID != t.OrderID {
		return Instruction{}, &Error{out.StatusCode, strings.Join(append([]string{out.StatusMessage}, out.Validation...), "; ")}
	}

	in := Instruction{Channel: ch.Code, Name: ch.Name, Type: ch.Type}
	complete := false
	switch ch.Code {
	case "qris":
		in.QRString = out.QRString
		for _, a := range out.Actions {
			// v2 (bingkai standar ASPI) diutamakan bila ada.
			if a.Name == "generate-qr-code-v2" || a.Name == "generate-qr-code" && in.QRImageURL == "" {
				in.QRImageURL = a.URL
			}
		}
		complete = in.QRString != ""
	case "mandiri_va":
		in.BillerCode, in.BillKey = out.BillerCode, out.BillKey
		complete = in.BillerCode != "" && in.BillKey != ""
	case "permata_va":
		in.VANumber = out.PermataVANumber
		complete = in.VANumber != ""
	case "alfamart", "indomaret":
		in.PaymentCode = out.PaymentCode
		complete = in.PaymentCode != ""
	default:
		// Bank harus persis yang diminta: nomor VA bank lain tidak boleh ditampilkan.
		for _, v := range out.VANumbers {
			if strings.EqualFold(v.Bank, bank) {
				in.VANumber = v.Number
			}
		}
		complete = in.VANumber != ""
	}
	if !complete {
		// Transaksinya sudah terbentuk tetapi tidak bisa dipakai, jadi ditutup.
		err := &Error{out.StatusCode, "jawaban tidak sesuai kanal " + ch.Code + ": " + out.StatusMessage}
		return Instruction{}, errors.Join(err, c.Expire(ctx, t.OrderID))
	}
	return in, nil
}
