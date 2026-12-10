// Package rules adalah padanan Go dari Data-Contract-Lumora/tools/rules.mjs
// dan docs/business-rules.md. Semua uang dalam Rupiah bulat.
package rules

// percentOf membulatkan amount*pct/100 ke Rupiah terdekat (sama dengan Math.round untuk nilai positif).
func percentOf(amount int64, pct int) int64 { return (amount*int64(pct) + 50) / 100 }

// FinalUnitPrice adalah harga satuan setelah diskon.
func FinalUnitPrice(price int64, discountPercent int) int64 {
	return percentOf(price, 100-discountPercent)
}

// ShippingFee = tarif dasar + tarif per kg x (kg dibulatkan ke atas - 1).
func ShippingFee(baseFee, perKgFee int64, weightGram int) int64 {
	kg := (weightGram + 999) / 1000
	return baseFee + perKgFee*int64(max(0, kg-1))
}

// Tier adalah level member.
type Tier struct {
	ID              string
	MinSpend        int64
	DiscountPercent int
	FreeShipping    bool
}

// TierFor memilih tier dengan MinSpend terbesar yang masih <= belanja.
func TierFor(spend int64, tiers []Tier) (best Tier) {
	found := false
	for _, t := range tiers {
		if spend >= t.MinSpend && (!found || t.MinSpend > best.MinSpend) {
			best, found = t, true
		}
	}
	return best
}

// Jenis voucher.
const (
	VoucherPercent  = "percent"
	VoucherAmount   = "amount"
	VoucherShipping = "shipping"
)

// Voucher berisi bagian voucher yang memengaruhi hitungan. Syarat pemakaian diperiksa pemanggil.
type Voucher struct {
	Type        string
	Value       int64
	MaxDiscount *int64
}

// Totals adalah rincian nilai pesanan.
type Totals struct {
	ItemsSubtotal    int64 `json:"itemsSubtotal"`
	VoucherDiscount  int64 `json:"voucherDiscount"`
	MemberDiscount   int64 `json:"memberDiscount"`
	ShippingFee      int64 `json:"shippingFee"`
	ShippingDiscount int64 `json:"shippingDiscount"`
	GrandTotal       int64 `json:"grandTotal"`
}

// MemberDiscount adalah potongan level member atas subtotal barang.
func MemberDiscount(subtotal int64, tier Tier) int64 {
	return percentOf(subtotal, tier.DiscountPercent)
}

// FreeShipping menyatakan apakah ongkir digratiskan.
func FreeShipping(afterDiscounts, threshold int64, tier Tier) bool {
	return tier.FreeShipping || afterDiscounts >= threshold
}

// Calculate menjalankan urutan perhitungan pesanan (business-rules.md bagian 2).
// v boleh nil.
func Calculate(subtotal int64, tier Tier, v *Voucher, shippingFee, freeThreshold int64) Totals {
	t := Totals{ItemsSubtotal: subtotal, MemberDiscount: MemberDiscount(subtotal, tier), ShippingFee: shippingFee}
	base := subtotal - t.MemberDiscount
	if v != nil {
		switch v.Type {
		case VoucherPercent:
			t.VoucherDiscount = percentOf(base, int(v.Value))
			if v.MaxDiscount != nil {
				t.VoucherDiscount = min(t.VoucherDiscount, *v.MaxDiscount)
			}
			t.VoucherDiscount = min(t.VoucherDiscount, base)
		case VoucherAmount:
			t.VoucherDiscount = min(v.Value, base)
		case VoucherShipping:
			t.ShippingDiscount = min(v.Value, shippingFee)
		}
	}
	if FreeShipping(base-t.VoucherDiscount, freeThreshold, tier) {
		t.ShippingDiscount = shippingFee
	}
	t.GrandTotal = subtotal - t.VoucherDiscount - t.MemberDiscount + t.ShippingFee - t.ShippingDiscount
	return t
}
