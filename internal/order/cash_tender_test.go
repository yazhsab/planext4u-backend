package order

import (
	"math/rand/v2"
	"reflect"
	"testing"
)

func cashSnapshot(t *testing.T, minor int64) CheckoutSnapshot {
	t.Helper()
	s := mixedShipmentSnapshot()
	s.WalletAllocationVersion = WalletAllocationPerUnit
	allocated, err := AllocateWalletPoints(s.Lines, s.WalletApplied.AmountMinor/s.WalletPointValueMinor, s.WalletPointValueMinor, s.ProductTaxTreatment)
	if err != nil {
		t.Fatal(err)
	}
	s.Lines = allocated
	s.Total.AmountMinor -= minor
	s.CashTender, err = AllocateCashTender(s, Money{minor, s.Total.Currency}, "cash-debit-original-authority")
	if err != nil {
		t.Fatalf("cash=%d: %v", minor, err)
	}
	return s
}
func TestCashTenderAllocationsConserveCurrencyPointsAndEveryParcel(t *testing.T) {
	for _, minor := range []int64{1, 999, 10000, 38315} {
		s := cashSnapshot(t, minor)
		if !validSnapshot(s) {
			t.Fatal("invalid purchased cash snapshot", minor)
		}
		shipments, err := PlanShipments(s, "cash-purchase", StatusPlaced, orderClock())
		if err != nil {
			t.Fatal(err)
		}
		var cash, due, points, gross int64
		for _, part := range shipments {
			if part.CashWalletApplied == nil || part.CashWalletApplied.AmountMinor < 0 || part.AmountDue.AmountMinor < 0 {
				t.Fatal("invalid parcel tender", part)
			}
			cash += part.CashWalletApplied.AmountMinor
			due += part.AmountDue.AmountMinor
			points += part.WalletApplied.AmountMinor
			gross += part.Total.AmountMinor
		}
		if cash != minor || due != s.Total.AmountMinor || points != s.WalletApplied.AmountMinor || cash+due+points != gross {
			t.Fatal("parcel tender lost or duplicated money", cash, due, points, gross)
		}
		reversed := cloneSnapshot(s)
		reversed.Lines[0], reversed.Lines[1] = reversed.Lines[1], reversed.Lines[0]
		again, err := AllocateCashTender(reversed, s.CashTender.Amount, s.CashTender.DebitID)
		if err != nil || !reflect.DeepEqual(again, s.CashTender) {
			t.Fatal("presentation order changed purchased allocation", err)
		}
		copy := cloneSnapshot(s)
		copy.CashTender.Units[0].Amounts[0]++
		if validSnapshot(copy) || reflect.DeepEqual(copy.CashTender, s.CashTender) {
			t.Fatal("edited cash allocation accepted or mutated original")
		}
	}
}
func TestCashTenderSequentialPartialReturnsRestoreOnlyPurchasedUnitCurrency(t *testing.T) {
	s := cashSnapshot(t, 12001)
	v := Order{Snapshot: s}
	var returnedCash, refundableCash int64
	for _, unit := range s.CashTender.Units {
		for _, minor := range unit.Amounts {
			refundableCash += minor
		}
	}
	for _, line := range s.Lines {
		for i := range line.Quantity {
			id := line.VariantID + string(rune('a'+i))
			before, _ := refundableLineQuantity(s, line, i)
			after, _ := refundableLineQuantity(s, line, i+1)
			v.Returns = append(v.Returns, ReturnCase{ID: id, Status: StatusRefunded, Lines: []ReturnLine{{VariantID: line.VariantID, Quantity: 1}}, RefundAmount: Money{after - before, s.Total.Currency}})
			minor, err := ReturnCashTender(v, id)
			if err != nil {
				t.Fatal(err)
			}
			points, err := ReturnWalletPoints(v, id)
			if err != nil || minor.AmountMinor+points*s.WalletPointValueMinor > after-before {
				t.Fatal("unit tender exceeded purchased return", minor, points, after-before, err)
			}
			returnedCash += minor.AmountMinor
		}
	}
	if returnedCash != refundableCash || returnedCash >= s.CashTender.Amount.AmountMinor {
		t.Fatal("goods return included fees or lost currency", returnedCash, refundableCash, s.CashTender.Amount)
	}
	bad := cloneSnapshot(s)
	bad.CashTender.DebitID = ""
	v.Snapshot = bad
	if _, err := ReturnCashTender(v, v.Returns[0].ID); err == nil {
		t.Fatal("unlinked monetary debit refunded")
	}
}
func TestCashTenderRandomMinorUnitBoundariesRemainBounded(t *testing.T) {
	random := rand.New(rand.NewPCG(421, 951))
	for range 200 {
		minor := 1 + random.Int64N(38315)
		s := cashSnapshot(t, minor)
		var sum int64
		for _, u := range s.CashTender.Units {
			for _, value := range u.Amounts {
				if value < 0 {
					t.Fatal("negative cash allocation")
				}
				sum += value
			}
		}
		for _, f := range s.CashTender.Fees {
			sum += f.AmountMinor
		}
		if sum != minor || !validSnapshot(s) {
			t.Fatal("cash allocation failed boundary", minor, sum)
		}
	}
}
