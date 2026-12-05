package purchasetender

import (
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

func New(v Input) (Plan, error) {
	if v.Gross.AmountMinor <= 0 || v.Gross.AmountMinor > financial.MaxSafeMinor || (v.Gross.Currency != "INR" && v.Gross.Currency != "NGN") || v.CapBasisMinor < 0 || v.CapBasisMinor > financial.MaxSafeMinor || v.PointValueMinor < 1 || v.PointValueMinor > financial.MaxSafeMinor || v.WalletPoints < 0 || v.WalletPoints > financial.MaxSafeMinor/v.PointValueMinor || v.CashWalletMinor < 0 || v.CashWalletMinor > v.Gross.AmountMinor {
		return Plan{}, ErrInvalid
	}
	pointsMinor := v.WalletPoints * v.PointValueMinor
	if pointsMinor > v.Gross.AmountMinor || v.CashWalletMinor > v.Gross.AmountMinor-pointsMinor {
		return Plan{}, ErrInvalid
	}
	if v.WalletPoints > 0 {
		if v.WalletRedemptionBasisPoints == nil || !financial.ValidRedemptionTerms(v.VendorTier, *v.WalletRedemptionBasisPoints) {
			return Plan{}, ErrPointsUnavailable
		}
		cap, err := financial.BasisPoints(v.CapBasisMinor, *v.WalletRedemptionBasisPoints, false)
		if err != nil {
			return Plan{}, ErrInvalid
		}
		if pointsMinor > cap {
			return Plan{}, ErrPointsCap
		}
	}
	external := v.Gross.AmountMinor - pointsMinor - v.CashWalletMinor
	if external == 0 {
		if v.Method != payment.MethodWallet {
			return Plan{}, ErrInvalid
		}
	} else if (v.Gross.Currency == "INR" && v.Method != payment.MethodRazorpay) || (v.Gross.Currency == "NGN" && v.Method != payment.MethodPaystack) {
		return Plan{}, ErrInvalid
	}
	money := func(n int64) payment.Money { return payment.Money{AmountMinor: n, Currency: v.Gross.Currency} }
	p := Plan{Version: Version, Gross: v.Gross, CapBasisMinor: v.CapBasisMinor, VendorTier: v.VendorTier, WalletPoints: v.WalletPoints, PointValueMinor: v.PointValueMinor, WalletApplied: money(pointsMinor), CashWalletApplied: money(v.CashWalletMinor), ExternalDue: money(external), PaymentMethod: v.Method}
	if v.WalletRedemptionBasisPoints != nil {
		rate := *v.WalletRedemptionBasisPoints
		p.WalletRedemptionBasisPoints = &rate
	}
	return p, nil
}

func (p Plan) Validate() error {
	got, err := New(Input{Gross: p.Gross, CapBasisMinor: p.CapBasisMinor, PointValueMinor: p.PointValueMinor, WalletPoints: p.WalletPoints, WalletRedemptionBasisPoints: p.WalletRedemptionBasisPoints, VendorTier: p.VendorTier, CashWalletMinor: p.CashWalletApplied.AmountMinor, Method: p.PaymentMethod})
	if err != nil {
		return err
	}
	if p.Version != Version || p.WalletApplied != got.WalletApplied || p.CashWalletApplied != got.CashWalletApplied || p.ExternalDue != got.ExternalDue {
		return ErrInvalid
	}
	return nil
}
