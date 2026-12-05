package purchasetender

import (
	"errors"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"math/rand"
	"testing"
)

func TestOriginalTenderRequiresExplicitTierCapAndConservesEveryMinorUnit(t *testing.T) {
	rng := rand.New(rand.NewSource(33041))
	for _, tier := range financial.VendorTiers() {
		for range 200 {
			gross := int64(rng.Intn(900000) + 10000)
			pointValue := int64(rng.Intn(100) + 1)
			rate := tier.MinimumBasisPoints
			cap, _ := financial.BasisPoints(gross, rate, false)
			points := int64(rng.Intn(int(cap/pointValue + 1)))
			remaining := gross - points*pointValue
			cash := int64(rng.Intn(int(remaining + 1)))
			method := payment.MethodRazorpay
			if cash == remaining {
				method = payment.MethodWallet
			}
			p, err := New(Input{Gross: payment.Money{AmountMinor: gross, Currency: "INR"}, CapBasisMinor: gross, PointValueMinor: pointValue, WalletPoints: points, WalletRedemptionBasisPoints: &rate, VendorTier: tier.Name, CashWalletMinor: cash, Method: method})
			if err != nil || p.Validate() != nil || p.ExternalDue.AmountMinor+p.WalletApplied.AmountMinor+p.CashWalletApplied.AmountMinor != gross {
				t.Fatal(tier, p, err)
			}
			bad := p
			bad.ExternalDue.AmountMinor++
			if !errors.Is(bad.Validate(), ErrInvalid) {
				t.Fatal("changed reviewed external charge accepted")
			}
		}
	}
}
func TestMissingRateOrLegacyMethodCannotBypassNewPointCap(t *testing.T) {
	v := Input{Gross: payment.Money{AmountMinor: 10000, Currency: "INR"}, CapBasisMinor: 10000, PointValueMinor: 100, WalletPoints: 100, VendorTier: "PAN_INDIA_DIAMOND", Method: payment.MethodWallet}
	if _, err := New(v); !errors.Is(err, ErrPointsUnavailable) {
		t.Fatal(err)
	}
	rate := int64(4000)
	v.WalletRedemptionBasisPoints = &rate
	if _, err := New(v); !errors.Is(err, ErrPointsCap) {
		t.Fatal("wallet-only bypassed country agreement", err)
	}
	v.WalletPoints = 0
	v.CashWalletMinor = 10000
	v.WalletRedemptionBasisPoints = nil
	if _, err := New(v); err != nil {
		t.Fatal("missing points rate blocked genuine cash", err)
	}
	// An advance can be fully paid in points while remaining below the full
	// service's cap; the later remainder still needs independent collection.
	v.CashWalletMinor = 0
	v.WalletPoints = 100
	v.CapBasisMinor = 50000
	v.WalletRedemptionBasisPoints = &rate
	if p, err := New(v); err != nil || p.ExternalDue.AmountMinor != 0 {
		t.Fatal(p, err)
	}
	for _, change := range []func(*Input){func(x *Input) { x.WalletPoints = financial.MaxSafeMinor }, func(x *Input) { x.CashWalletMinor = -1 }, func(x *Input) { x.Gross.Currency = "NGN"; x.Method = payment.MethodRazorpay }, func(x *Input) { x.PointValueMinor = 0 }} {
		bad := v
		change(&bad)
		if _, err := New(bad); err == nil {
			t.Fatal("invalid monetary authorization", bad)
		}
	}
}
