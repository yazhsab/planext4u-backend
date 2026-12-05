package qcommerce

import (
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"testing"
)

func TestDispatchEarningExactRoundingBoundsAndNoSilentCap(t *testing.T) {
	for _, c := range []struct {
		base, rate, max, distance, want int64
		fail                            bool
	}{
		{1000, 100, 10000, 0, 1000, false}, {1000, 100, 10000, 1, 1001, false}, {1000, 100, 10000, 10, 1001, false}, {1000, 100, 10000, 11, 1002, false}, {1000, 100, 1100, 1000, 1100, false},
		{1000, 100, 1100, 1001, 0, true}, {0, 0, 10000, 1, 0, true}, {-1, 100, 10000, 1, 0, true}, {0, financial.MaxSafeMinor, financial.MaxSafeMinor, 20015120, 0, true},
		{1, 0, financial.MaxSafeMinor, 20015121, 0, true}, {1, 0, financial.MaxSafeMinor, 20015120, 1, false},
	} {
		got, e := DispatchEarning(c.base, c.rate, c.max, c.distance)
		if (e != nil) != c.fail || !c.fail && got != c.want {
			t.Fatalf("%+v got%d %v", c, got, e)
		}
	}
}
