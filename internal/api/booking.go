package api

// Memesan kurir ke Biteship dari backoffice.

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"lumora/internal/biteship"
)

const shipperName = "Lumora"

func (s *Server) bookingRoutes() {
	s.staffOnly("POST /v1/staff/orders/{id}/ship-biteship", func(w http.ResponseWriter, r *http.Request, st staff) error {
		if s.cfg.Biteship == nil {
			return fail(http.StatusServiceUnavailable, "unavailable", "Biteship belum diaktifkan di server")
		}
		id, err := pathID(r, "id")
		if err != nil {
			return err
		}
		return s.staffOrder(w, r, st, id, "Mengirim via Biteship", nil, func(tx pgx.Tx, o *order) error { return s.book(r.Context(), tx, o) })
	}, "orders.write")
}

// book memesan kurir untuk pesanan packed, lalu menandainya dikirim dengan resi dari Biteship.
// Baris pesanan terkunci selama Biteship dipanggil, supaya tidak dibatalkan atau dipesan dua kali bersamaan.
// Bila penyimpanan gagal sesudahnya, menekan tombol lagi mengambil pesanan yang sama (reference_id).
func (s *Server) book(ctx context.Context, tx pgx.Tx, o *order) error {
	if err := o.want("packed"); err != nil {
		return err
	}
	var courier, service, note, storePhone, storeAddress string
	var to struct{ RecipientName, Phone, Street, District, City, Province, PostalCode string }
	err := tx.QueryRow(ctx, `SELECT lower(m.courier_code), lower(m.service_code), coalesce(o.customer_note,''), o.shipping_address, t.phone, t.address
		FROM orders o JOIN shipments sh ON sh.order_id=o.id JOIN shipping_methods m ON m.id=sh.method_id CROSS JOIN store_settings t
		WHERE o.id=$1`, o.ID).Scan(&courier, &service, &note, &to, &storePhone, &storeAddress)
	if errors.Is(err, pgx.ErrNoRows) {
		return conflict("pesanan belum punya data pengiriman")
	} else if err != nil {
		return err
	}
	destination, err := strconv.Atoi(to.PostalCode)
	if err != nil || !postalCode.MatchString(to.PostalCode) {
		return conflict("kode pos tujuan tidak valid; kirim manual dan isi nomor resi")
	}

	rows, err := tx.Query(ctx, `SELECT i.product_name || ' (' || i.size || ')', i.sku, i.final_unit_price, i.quantity, p.weight_gram
		FROM order_items i JOIN products p ON p.id=i.product_id WHERE i.order_id=$1 ORDER BY i.sku`, o.ID)
	if err != nil {
		return err
	}
	var items []biteship.Item
	var weight int
	var value int64
	item := biteship.Item{Category: "fashion"}
	if _, err := pgx.ForEachRow(rows, []any{&item.Name, &item.SKU, &item.Value, &item.Quantity, &item.Weight}, func() error {
		items = append(items, item)
		weight, value = weight+item.Weight*item.Quantity, value+item.Value*int64(item.Quantity)
		return nil
	}); err != nil {
		return err
	}

	// Nama layanan di Biteship bisa berbeda dari kode di toko (JNE dalam kota: CTC), jadi dicocokkan ke tarifnya.
	options, err := s.cfg.Biteship.Rates(ctx, biteship.RateRequest{Origin: s.cfg.ShipOrigin, Destination: destination,
		WeightGram: weight, Value: value, Couriers: []string{courier}})
	if err != nil {
		return bookingError(err)
	}
	option, ok := matchService(courier, service, options)
	if !ok {
		return conflict("Biteship tidak menawarkan %s %s ke kode pos %s; kirim manual dan isi nomor resi",
			strings.ToUpper(courier), strings.ToUpper(service), to.PostalCode)
	}

	phone := strings.NewReplacer(" ", "", "-", "", "(", "", ")", "").Replace
	booked, err := s.cfg.Biteship.Book(ctx, biteship.Booking{
		ReferenceID: o.Number, Courier: courier, Service: option.Service, Note: note,
		Origin: biteship.Contact{Name: shipperName, Phone: phone(storePhone), Address: storeAddress, PostalCode: s.cfg.ShipOrigin},
		Destination: biteship.Contact{Name: to.RecipientName, Phone: phone(to.Phone), PostalCode: destination,
			Address: strings.Join([]string{to.Street, to.District, to.City, to.Province}, ", ")},
		Items: items,
	})
	if err != nil {
		return bookingError(err)
	}
	if booked.Cancelled() {
		return conflict("pengiriman Biteship untuk pesanan ini sudah batal; kirim manual dan isi nomor resi")
	}
	if booked.WaybillID == "" {
		return fail(http.StatusBadGateway, "shipping_gateway", "Biteship belum memberi nomor resi, coba lagi sebentar")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO biteship_orders (order_id,biteship_order_id,tracking_id,waybill_id) VALUES ($1,$2,$3,$4)`,
		o.ID, booked.OrderID, booked.TrackingID, booked.WaybillID); err != nil {
		return err
	}
	return s.ship(ctx, tx, o, booked.WaybillID)
}

// bookingError menampilkan alasan Biteship kepada staf (saldo habis, kurir belum aktif, dan sejenisnya).
func bookingError(err error) error {
	slog.Error("pesan kurir Biteship gagal", "err", err)
	var be *biteship.Error
	if errors.As(err, &be) {
		return fail(http.StatusBadGateway, "shipping_gateway", "Biteship menolak: %s", be.Message)
	}
	return fail(http.StatusBadGateway, "shipping_gateway", "Biteship tidak bisa dihubungi, coba lagi")
}
