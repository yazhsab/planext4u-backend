package qcommerce

import (
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"math/bits"
)

// DispatchEarning prorates the approved per-kilometre rate by the route's
// rounded-up metre distance and rounds the resulting minor-unit charge up.
func DispatchEarning(base, perKM, maximum, distanceMeters int64) (int64, error) {
	if base < 0 || perKM < 0 || maximum < 1 || maximum > financial.MaxSafeMinor || base > maximum || perKM > financial.MaxSafeMinor || distanceMeters < 0 || distanceMeters > 20015120 {
		return 0, ErrInvalid
	}
	hi, lo := bits.Mul64(uint64(perKM), uint64(distanceMeters))
	if hi >= 1000 {
		return 0, ErrInvalid
	}
	q, r := bits.Div64(hi, lo, 1000)
	remaining := uint64(maximum - base)
	if q > remaining || r > 0 && q == remaining {
		return 0, ErrUnavailable
	}
	if r > 0 {
		q++
	}
	if q > remaining {
		return 0, ErrUnavailable
	}
	total := base + int64(q)
	if total < 1 {
		return 0, ErrInvalid
	}
	return total, nil
}
