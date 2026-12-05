package checkout

import (
	"errors"
	"testing"

	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

func TestPerUnitWalletRedemptionKeepsEveryPartialRefundFunded(t *testing.T) {
	line := order.LineSnapshot{VariantID: "variant-return", Quantity: 2, UnitPrice: order.Money{AmountMinor: 150, Currency: "INR"}, LineTotal: order.Money{AmountMinor: 300, Currency: "INR"}, WalletRedemptionBasisPoints: 10000}
	capacity, err := order.WalletPointCap([]order.LineSnapshot{line}, 100, "INCLUSIVE")
	if err != nil || capacity != 2 {
		t.Fatalf("unreturnable wallet redemption was not capped: %d %v", capacity, err)
	}
	if _, err := order.AllocateWalletPoints([]order.LineSnapshot{line}, 3, 100, "INCLUSIVE"); !errors.Is(err, order.ErrInvalidRequest) {
		t.Fatalf("all-wallet150 minor units cannot be returned as integer100-minor-unit points: %v", err)
	}
	allocated, err := order.AllocateWalletPoints([]order.LineSnapshot{line}, 2, 100, "INCLUSIVE")
	if err != nil {
		t.Fatal(err)
	}
	value := order.Order{Snapshot: order.CheckoutSnapshot{Lines: allocated, ProductTaxTreatment: "INCLUSIVE", WalletAllocationVersion: order.WalletAllocationPerUnit, WalletPointValueMinor: 100, WalletApplied: order.Money{AmountMinor: 200, Currency: "INR"}, Total: order.Money{AmountMinor: 100, Currency: "INR"}}}
	first := order.ReturnCase{ID: "return-first", Status: order.StatusReturnApproved, Lines: []order.ReturnLine{{VariantID: line.VariantID, Quantity: 1}}, RefundAmount: order.Money{AmountMinor: 150, Currency: "INR"}}
	value.Return = &first
	value.Returns = []order.ReturnCase{first}
	service := &Service{config: Configuration{Policies: []PricingPolicy{{Country: "IN", WalletPointValueMinor: 1000}}}}
	var pointsTotal, cashTotal int64
	for i := 0; i < 2; i++ {
		if i == 1 {
			value.Returns[0].Status = order.StatusRefunded
			second := first
			second.ID = "return-second"
			value.Return = &second
			value.Returns = append(value.Returns, second)
		}
		points, minor, err := service.refundTenderSplit(value, process{}, payment.MethodRazorpay)
		if err != nil || points != 1 || minor != 100 {
			t.Fatalf("partial return uses historic per-unit point allocation: points=%d minor=%d err=%v", points, minor, err)
		}
		cash := value.Return.RefundAmount.AmountMinor - minor
		if cash < 0 {
			t.Fatal("negative external refund")
		}
		pointsTotal += points
		cashTotal += cash
	}
	if pointsTotal != 2 || cashTotal != 100 {
		t.Fatalf("partial refunds exceed tender paid: points=%d cash=%d", pointsTotal, cashTotal)
	}
}

func TestReturnWalletPointsHandleOddDiscountsAndInclusiveTax(t *testing.T) {
	line := order.LineSnapshot{VariantID: "variant-odd-return", Quantity: 3, UnitPrice: order.Money{AmountMinor: 200, Currency: "INR"}, LineTotal: order.Money{AmountMinor: 600, Currency: "INR"}, DiscountMinor: 1, TaxMinor: 5, WalletRedemptionBasisPoints: 10000}
	allocated, err := order.AllocateWalletPoints([]order.LineSnapshot{line}, 3, 100, "INCLUSIVE")
	if err != nil {
		t.Fatal(err)
	}
	value := order.Order{Snapshot: order.CheckoutSnapshot{Lines: allocated, ProductTaxTreatment: "INCLUSIVE", WalletAllocationVersion: order.WalletAllocationPerUnit, WalletPointValueMinor: 100, WalletApplied: order.Money{AmountMinor: 300, Currency: "INR"}, Total: order.Money{AmountMinor: 299, Currency: "INR"}}}
	var pointsTotal, cashTotal int64
	for i, gross := range []int64{200, 200, 199} {
		for j := range value.Returns {
			value.Returns[j].Status = order.StatusRefunded
		}
		item := order.ReturnCase{ID: string(rune('a'+i)) + "-return-case", Status: order.StatusReturnApproved, Lines: []order.ReturnLine{{VariantID: line.VariantID, Quantity: 1}}, RefundAmount: order.Money{AmountMinor: gross, Currency: "INR"}}
		value.Return = &item
		value.Returns = append(value.Returns, item)
		points, minor, err := shipmentReturnWallet(value)
		if err != nil || points != 1 || minor != 100 {
			t.Fatalf("odd discount return: %d %d %v", points, minor, err)
		}
		pointsTotal += points
		cashTotal += gross - minor
	}
	if pointsTotal != 3 || cashTotal != 299 {
		t.Fatalf("odd pricing over-refunded: points=%d cash=%d", pointsTotal, cashTotal)
	}
}

func TestWalletAllocationCannotBorrowAnotherMerchantsCommercialAllowance(t *testing.T) {
	lines := []order.LineSnapshot{{VariantID: "restricted", Quantity: 1, UnitPrice: order.Money{AmountMinor: 10000, Currency: "INR"}, LineTotal: order.Money{AmountMinor: 10000, Currency: "INR"}, WalletRedemptionBasisPoints: 1000}, {VariantID: "unrestricted", Quantity: 1, UnitPrice: order.Money{AmountMinor: 1000, Currency: "INR"}, LineTotal: order.Money{AmountMinor: 1000, Currency: "INR"}, WalletRedemptionBasisPoints: 10000}}
	allocated, err := order.AllocateWalletPoints(lines, 20, 100, "INCLUSIVE")
	if err != nil {
		t.Fatal(err)
	}
	if allocated[0].WalletPoints != 10 || allocated[1].WalletPoints != 10 {
		t.Fatalf("merchant limit was exceeded: %+v", allocated)
	}
}
