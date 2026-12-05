package settlementsource

import (
	"encoding/json"
	"testing"

	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/purchasetender"
	"github.com/yazhsab/planext4u-backend/internal/supplierterms"
)

func TestPurchasedSupplierTenderBindsOriginalDepositAndGovernedPointTerms(t *testing.T) {
	rate, pointValue := int64(4000), int64(100)
	supplier := supplierterms.Snapshot{Tier: "PAN_INDIA_DIAMOND", WalletRedemptionBasisPoints: &rate}
	due := order.Money{AmountMinor: 10000, Currency: "INR"}
	plan, err := purchasetender.New(purchasetender.Input{
		Gross:         payment.Money{AmountMinor: due.AmountMinor, Currency: due.Currency},
		CapBasisMinor: due.AmountMinor, VendorTier: supplier.Tier,
		WalletPoints: 10, PointValueMinor: pointValue, WalletRedemptionBasisPoints: &rate,
		CashWalletMinor: 4000, Method: payment.MethodRazorpay,
	})
	if err != nil {
		t.Fatal(err)
	}
	encode := func(v purchasetender.Plan) []byte { b, _ := json.Marshal(v); return b }
	if !purchasedTenderMatches(encode(plan), due, due.AmountMinor, supplier, "RAZORPAY", 10, &pointValue) {
		t.Fatal("exact original initial tender was rejected")
	}
	if purchasedTenderMatches(encode(plan), order.Money{AmountMinor: 50000, Currency: "INR"}, due.AmountMinor, supplier, "RAZORPAY", 10, &pointValue) {
		t.Fatal("deposit tender was accepted as the full service price")
	}
	for name, mutate := range map[string]func(*purchasetender.Plan){
		"different cap basis": func(p *purchasetender.Plan) { p.CapBasisMinor++ },
		"different supplier tier": func(p *purchasetender.Plan) {
			p.VendorTier = "PAN_INDIA_PLATINUM"
		},
		"different governed cap": func(p *purchasetender.Plan) {
			other := int64(3000)
			p.VendorTier, p.WalletRedemptionBasisPoints = "PAN_INDIA_PLATINUM", &other
		},
		"conversion conserving amount but changing points": func(p *purchasetender.Plan) {
			p.PointValueMinor, p.WalletPoints = 50, 20
		},
		"cash and external reallocation": func(p *purchasetender.Plan) {
			p.CashWalletApplied.AmountMinor--
		},
	} {
		t.Run(name, func(t *testing.T) {
			changed := plan
			mutate(&changed)
			if purchasedTenderMatches(encode(changed), due, due.AmountMinor, supplier, "RAZORPAY", 10, &pointValue) {
				t.Fatal("changed original purchase authority remained eligible")
			}
		})
	}
	for _, raw := range [][]byte{[]byte(`null`), []byte(`{}`), []byte(`{"version":"purchase-tender-v1","wallet_points":"10"}`)} {
		if purchasedTenderMatches(raw, due, due.AmountMinor, supplier, "RAZORPAY", 10, &pointValue) {
			t.Fatalf("malformed present plan became legacy authority: %s", raw)
		}
	}
	changedPointValue := int64(101)
	if purchasedTenderMatches(encode(plan), due, due.AmountMinor, supplier, "RAZORPAY", 10, &changedPointValue) {
		t.Fatal("current conversion replaced the original purchased point value")
	}
	if purchasedTenderMatches(encode(plan), due, due.AmountMinor, supplier, "PAYSTACK", 10, &pointValue) {
		t.Fatal("different original payment method remained eligible")
	}
}

func TestPurchasedSupplierTenderAllowsZeroPointsWithoutInventingACap(t *testing.T) {
	pointValue := int64(100)
	supplier := supplierterms.Snapshot{Tier: "LOCAL_BASIC"}
	due := order.Money{AmountMinor: 10000, Currency: "INR"}
	plan, err := purchasetender.New(purchasetender.Input{
		Gross:         payment.Money{AmountMinor: due.AmountMinor, Currency: due.Currency},
		CapBasisMinor: due.AmountMinor, VendorTier: supplier.Tier,
		PointValueMinor: pointValue, CashWalletMinor: due.AmountMinor, Method: payment.MethodWallet,
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(plan)
	if !purchasedTenderMatches(raw, due, due.AmountMinor, supplier, "WALLET", 0, &pointValue) {
		t.Fatal("cash-only zero external invoice required an invented reward cap")
	}
	if purchasedTenderMatches(raw, due, due.AmountMinor, supplier, "WALLET", 1, &pointValue) {
		t.Fatal("cash-only plan fabricated a reward point receipt")
	}
}
