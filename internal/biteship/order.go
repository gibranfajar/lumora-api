package biteship

import (
	"context"
	"errors"
	"net/http"
	"net/url"
)

// Contact adalah pengirim atau penerima paket.
type Contact struct {
	Name, Phone, Address string
	PostalCode           int
}

// Item adalah satu barang dalam paket.
type Item struct {
	Name     string `json:"name"`
	SKU      string `json:"sku"`
	Category string `json:"category"`
	Value    int64  `json:"value"` // harga satuan dalam Rupiah
	Quantity int    `json:"quantity"`
	Weight   int    `json:"weight"` // gram per barang
}

// Booking adalah satu permintaan pengiriman.
type Booking struct {
	ReferenceID         string // unik; Biteship menolak pesanan kedua dengan nilai yang sama
	Courier, Service    string
	Note                string
	Origin, Destination Contact
	Items               []Item
}

// Shipment adalah pengiriman yang sudah dipesan.
type Shipment struct {
	OrderID, WaybillID, TrackingID, Status string
}

// Cancelled: pengirimannya tidak akan jalan, jadi resinya tidak boleh dipakai.
func (s Shipment) Cancelled() bool {
	switch s.Status {
	case "cancelled", "rejected", "courier_not_found", "disposed", "returned":
		return true
	}
	return false
}

// Book memesan kurir. Dengan key live, kurir benar-benar datang dan saldo terpotong.
// Bila ReferenceID sudah pernah dipesan, pengiriman yang lama yang dikembalikan.
func (c *Client) Book(ctx context.Context, b Booking) (Shipment, error) {
	in := map[string]any{
		"shipper_contact_name": b.Origin.Name, "shipper_contact_phone": b.Origin.Phone, "shipper_organization": b.Origin.Name,
		"origin_contact_name": b.Origin.Name, "origin_contact_phone": b.Origin.Phone,
		"origin_address": b.Origin.Address, "origin_postal_code": b.Origin.PostalCode,
		"destination_contact_name": b.Destination.Name, "destination_contact_phone": b.Destination.Phone,
		"destination_address": b.Destination.Address, "destination_postal_code": b.Destination.PostalCode,
		"courier_company": b.Courier, "courier_type": b.Service, "delivery_type": "now",
		"reference_id": b.ReferenceID, "order_note": b.Note, "items": b.Items,
	}
	var out struct {
		ID      string `json:"id"`
		Status  string `json:"status"`
		Courier struct {
			WaybillID  string `json:"waybill_id"`
			TrackingID string `json:"tracking_id"`
		} `json:"courier"`
	}
	err := c.do(ctx, http.MethodPost, "/v1/orders", in, &out)
	var be *Error
	if errors.As(err, &be) && be.Code == 40002060 && be.OrderID != "" {
		err = c.do(ctx, http.MethodGet, "/v1/orders/"+url.PathEscape(be.OrderID), nil, &out)
	}
	if err != nil {
		return Shipment{}, err
	}
	return Shipment{out.ID, out.Courier.WaybillID, out.Courier.TrackingID, out.Status}, nil
}
