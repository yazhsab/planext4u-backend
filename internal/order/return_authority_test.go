package order

import (
	"errors"
	"fmt"
	"testing"

	"github.com/yazhsab/planext4u-backend/internal/financial"
)

func TestVerifiedReturnAllocationsPreserveWholePointRoundingAndNonrefundableFees(t *testing.T) {
	s := cashSnapshot(t, 12001)
	s.CommercialPolicyVersion = financial.Version
	cases := []ReturnCase{}
	for _, line := range s.Lines {
		for i := range line.Quantity {
			cases = append(cases, ReturnCase{ID: fmt.Sprintf("return-z-first-%s-%d", line.VariantID, i), Status: StatusRefunded, Lines: []ReturnLine{{VariantID: line.VariantID, Quantity: 1}}, RefundAmount: Money{AmountMinor: 9500, Currency: "INR"}})
		}
	}
	allocations, err := VerifiedReturnAllocations(s, cases)
	if err != nil || len(allocations) != 4 {
		t.Fatal(allocations, err)
	}
	var refunded, points, cash, external int64
	for i, a := range allocations {
		if a.ReturnID != cases[i].ID || a.Amount.AmountMinor != 9500 || a.WalletPoints != []int64{1, 2, 2, 2}[i] || a.WalletMinor != a.WalletPoints*100 || a.ProviderMinor+a.WalletMinor+a.CashMinor != 9500 {
			t.Fatal("unit tender was repriced or points rounded independently", i, a)
		}
		refunded += a.Amount.AmountMinor
		points += a.WalletPoints
		cash += a.CashMinor
		external += a.ProviderMinor
	}
	if refunded != 38000 || points != 7 || cash >= 12001 || external > s.Total.AmountMinor || s.Total.AmountMinor+s.WalletApplied.AmountMinor+s.CashTender.Amount.AmountMinor-refunded != 1015 {
		t.Fatal("full item return refunded original retained fees or invented tender", refunded, points, cash, external)
	}
	for _, mutate := range []func([]ReturnCase){func(v []ReturnCase) { v[1].ID = v[0].ID }, func(v []ReturnCase) { v[1].RefundAmount.AmountMinor++ }, func(v []ReturnCase) { v[1].Status = StatusReturned }, func(v []ReturnCase) { v[1].Lines = []ReturnLine{{VariantID: s.Lines[0].VariantID, Quantity: 3}} }, func(v []ReturnCase) {
		v[1].Lines = []ReturnLine{{VariantID: s.Lines[0].VariantID, Quantity: 1}, {VariantID: s.Lines[0].VariantID, Quantity: 1}}
	}} {
		changed := append([]ReturnCase{}, cases...)
		mutate(changed)
		if _, e := VerifiedReturnAllocations(s, changed); !errors.Is(e, ErrInvalidRequest) {
			t.Fatal("incomplete, duplicate or repriced return accepted", e)
		}
	}
	legacy := s
	legacy.CommercialPolicyVersion = "legacy-commercial"
	if _, err = VerifiedReturnAllocations(legacy, cases); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal("legacy terms guessed", err)
	}
}
