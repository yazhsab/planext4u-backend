package checkout

import (
	"testing"

	"github.com/yazhsab/planext4u-backend/internal/commerce"
)

func TestCheckoutLargeCartDiscountAndTaxAllocation(t *testing.T) {
	items := []commerce.CartLine{
		{LineTotal: commerce.Money{AmountMinor: 4_000_000_000_000, Currency: "INR"}},
		{LineTotal: commerce.Money{AmountMinor: 6_000_000_000_000, Currency: "INR"}},
	}
	got, err := allocate(items, 1_000_000_000)
	if err != nil || got[0] != 400_000_000 || got[1] != 600_000_000 {
		t.Fatalf("cart allocation corrupted: %v %v", got, err)
	}
}
