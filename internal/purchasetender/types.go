// Package purchasetender conserves original monetary, reward point and external
// tender for newly authorized food purchases and service booking deposits.
package purchasetender

import (
	"errors"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

var (
	ErrInvalid           = errors.New("invalid original purchase tender")
	ErrPointsUnavailable = errors.New("governed point redemption is unavailable")
	ErrPointsCap         = errors.New("original point redemption exceeds the accepted tier cap")
)

const Version = "purchase-tender-v1"

type Input struct {
	Gross                       payment.Money
	CapBasisMinor               int64
	PointValueMinor             int64
	WalletPoints                int64
	WalletRedemptionBasisPoints *int64
	VendorTier                  string
	CashWalletMinor             int64
	Method                      payment.Method
}
type Plan struct {
	Version                     string         `json:"version"`
	Gross                       payment.Money  `json:"gross"`
	CapBasisMinor               int64          `json:"cap_basis_minor"`
	VendorTier                  string         `json:"vendor_tier"`
	WalletPoints                int64          `json:"wallet_points"`
	PointValueMinor             int64          `json:"point_value_minor"`
	WalletRedemptionBasisPoints *int64         `json:"wallet_redemption_basis_points,omitempty"`
	WalletApplied               payment.Money  `json:"wallet_applied"`
	CashWalletApplied           payment.Money  `json:"cash_wallet_applied"`
	ExternalDue                 payment.Money  `json:"external_due"`
	PaymentMethod               payment.Method `json:"payment_method"`
}
