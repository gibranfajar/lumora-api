package rules

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"lumora"
)

func load[T any](t *testing.T, name string) []T {
	t.Helper()
	b, err := lumora.Contract.ReadFile(lumora.ContractDir + "data/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var out []T
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// Hasil hitung Go harus sama dengan setiap pesanan contoh yang dibuat rules.mjs.
func TestMatchesContractOrders(t *testing.T) {
	type order struct {
		ID, OrderNumber, CustomerID, Status string
		PlacedAt                            time.Time
		VoucherID                           *string
		Totals
	}
	type voucher struct {
		ID, DiscountType string
		Value            int64
		MaxDiscount      *int64
	}
	orders := load[order](t, "orders")
	tiers := load[Tier](t, "memberTiers")
	vouchers := load[voucher](t, "vouchers")
	threshold := load[struct{ FreeShippingThreshold int64 }](t, "storeSettings")[0].FreeShippingThreshold
	slices.SortFunc(orders, func(a, b order) int { return a.PlacedAt.Compare(b.PlacedAt) })

	for _, o := range orders {
		var spend int64
		for _, p := range orders {
			if p.CustomerID == o.CustomerID && p.Status == "completed" && p.PlacedAt.Before(o.PlacedAt) && o.PlacedAt.Sub(p.PlacedAt) < 365*24*time.Hour {
				spend += p.ItemsSubtotal
			}
		}
		var v *Voucher
		if o.VoucherID != nil {
			i := slices.IndexFunc(vouchers, func(x voucher) bool { return x.ID == *o.VoucherID })
			v = &Voucher{Type: vouchers[i].DiscountType, Value: vouchers[i].Value, MaxDiscount: vouchers[i].MaxDiscount}
		}
		if got := Calculate(o.ItemsSubtotal, TierFor(spend, tiers), v, o.ShippingFee, threshold); got != o.Totals {
			t.Errorf("%s: got %+v want %+v", o.OrderNumber, got, o.Totals)
		}
	}

	for _, it := range load[struct {
		SKU                       string
		UnitPrice, FinalUnitPrice int64
		DiscountPercent           int
	}](t, "orderItems") {
		if got := FinalUnitPrice(it.UnitPrice, it.DiscountPercent); got != it.FinalUnitPrice {
			t.Errorf("%s: harga %d want %d", it.SKU, got, it.FinalUnitPrice)
		}
	}
}

func TestShippingAndVouchers(t *testing.T) {
	for weight, want := range map[int]int64{1: 10, 1000: 10, 1001: 15, 2500: 20} {
		if got := ShippingFee(10, 5, weight); got != want {
			t.Errorf("ShippingFee(%d)=%d want %d", weight, got, want)
		}
	}
	member := Tier{}
	got := Calculate(300_000, member, &Voucher{Type: VoucherShipping, Value: 20_000}, 18_000, 600_000)
	if got.ShippingDiscount != 18_000 || got.GrandTotal != 300_000 {
		t.Errorf("voucher ongkir: %+v", got)
	}
	got = Calculate(100_000, member, &Voucher{Type: VoucherAmount, Value: 500_000}, 10_000, 600_000)
	if got.VoucherDiscount != 100_000 || got.GrandTotal != 10_000 {
		t.Errorf("voucher nominal: %+v", got)
	}
}
