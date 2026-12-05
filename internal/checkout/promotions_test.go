package checkout

import (
	"testing"

	"github.com/yazhsab/planext4u-backend/internal/commerce"
)

func TestGovernedPromotionUsesExactVendorDiscountAllocationAndPurchasedCommission(t *testing.T) {
	line := func(vendor, variant string, minor int64) commerce.CartLine {
		return commerce.CartLine{ItemID: "item-" + variant, VariantID: variant, VendorID: vendor, LineTotal: commerce.Money{AmountMinor: minor, Currency: "INR"}}
	}
	for _, tc := range []struct {
		name        string
		items       []commerce.CartLine
		commissions []int64
		discount    int64
		valid       bool
	}{
		{"exact zero net payable", []commerce.CartLine{line("a", "1", 10000)}, []int64{1500}, 8500, true},
		{"one minor negative net", []commerce.CartLine{line("a", "1", 10000)}, []int64{1500}, 8501, false},
		{"other vendor cannot subsidize", []commerce.CartLine{line("a", "1", 10000), line("b", "2", 10000)}, []int64{1500, 0}, 18000, false},
		{"same vendor aggregate matches source", []commerce.CartLine{line("a", "1", 100), line("a", "2", 100)}, []int64{100, 0}, 100, true},
		{"largest remainder boundary", []commerce.CartLine{line("a", "1", 3), line("b", "2", 2)}, []int64{2, 1}, 2, true},
		{"largest remainder negative vendor", []commerce.CartLine{line("a", "1", 3), line("b", "2", 2)}, []int64{3, 0}, 2, false},
		{"fully free goods unsupported", []commerce.CartLine{line("a", "1", 100)}, []int64{0}, 100, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			terms := make([]LineCommercialTerms, len(tc.items))
			for i, l := range tc.items {
				terms[i] = LineCommercialTerms{ItemID: l.ItemID, VariantID: l.VariantID, VendorID: l.VendorID, Commission: money(tc.commissions[i], "INR")}
			}
			if got := promotionPayables(tc.items, terms, tc.discount, "INR"); got != tc.valid {
				t.Fatal(got, tc.valid)
			}
		})
	}
}
