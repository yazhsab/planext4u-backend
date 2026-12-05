package payment

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

func TestWalletRefundFinalizationRequiresActualScopedFullReceipt(t *testing.T) {
	now := time.Now().UTC()
	clock := func() time.Time { return now }
	points, err := wallet.NewService(clock, wallet.RewardPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	payments, err := NewService(clock, nil)
	if err != nil {
		t.Fatal(err)
	}
	scope := Scope{TenantID: "tenant-one", Country: "IN", CustomerID: "customer-one"}
	ws := wallet.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}
	source := "booking-source-one"
	if _, _, err = points.Credit(ws, "refund-fixture-credit-0001", "FIXTURE", "synthetic-credit", 1000, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	debit, _, err := points.Redeem(ws, "refund-original-debit-0001", source, 100)
	if err != nil {
		t.Fatal(err)
	}
	value, _, err := payments.Create(scope, "refund-wallet-payment-0001", source, MethodWallet, Money{AmountMinor: 10000, Currency: "INR"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = payments.FinalizeWalletRefund(t.Context(), scope, value.ID, debit.ID, value.Amount); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("missing authority accepted: %v", err)
	}
	if err = payments.SetWalletRefundAuthority(points); err != nil {
		t.Fatal(err)
	}
	if _, err = payments.FinalizeWalletRefund(t.Context(), scope, value.ID, debit.ID, value.Amount); !errors.Is(err, ErrReconciliation) {
		t.Fatalf("unreversed debit accepted: %v", err)
	}
	if _, _, err = points.RefundDebit(ws, "refund-partial-points-0001", debit.ID, source, 40); err != nil {
		t.Fatal(err)
	}
	if _, err = payments.FinalizeWalletRefund(t.Context(), scope, value.ID, debit.ID, value.Amount); !errors.Is(err, ErrReconciliation) {
		t.Fatalf("partial reversal accepted: %v", err)
	}
	if _, _, err = points.ReverseDebit(ws, "refund-remaining-points-0001", debit.ID, source); err != nil {
		t.Fatal(err)
	}
	receipt, err := points.VerifyFullDebitRefund(t.Context(), ws, debit.ID, source)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Reversals[0].OriginalExpiryAt != nil {
		*receipt.Reversals[0].OriginalExpiryAt = now.Add(-time.Hour)
	}
	fresh, err := points.VerifyFullDebitRefund(t.Context(), ws, debit.ID, source)
	if err != nil || fresh.Reversals[0].OriginalExpiryAt.Before(now) {
		t.Fatalf("caller mutated immutable receipt: %+v %v", fresh, err)
	}
	for range 2 {
		result, err := payments.FinalizeWalletRefund(t.Context(), scope, value.ID, debit.ID, value.Amount)
		if err != nil || result.Status != StatusRefunded || result.RefundAmount == nil || *result.RefundAmount != value.Amount || result.ProviderRefundReference != "" {
			t.Fatalf("actual wallet refund: %+v %v", result, err)
		}
	}
	other := scope
	other.CustomerID = "another-customer"
	if _, err = payments.FinalizeWalletRefund(t.Context(), other, value.ID, debit.ID, value.Amount); !errors.Is(err, ErrPaymentNotFound) {
		t.Fatalf("other customer proof accepted: %v", err)
	}
	duplicate, _, err := payments.Create(scope, "refund-duplicate-payment-0001", source, MethodWallet, value.Amount)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = payments.FinalizeWalletRefund(t.Context(), scope, duplicate.ID, debit.ID, duplicate.Amount); !errors.Is(err, ErrReconciliation) {
		t.Fatalf("receipt reused for different payment: %v", err)
	}
	bad := fresh
	bad.Debit.SourceReference = "different-source"
	_ = payments.SetWalletRefundAuthority(walletReceiptFake{receipt: bad})
	if _, err = payments.FinalizeWalletRefund(t.Context(), scope, value.ID, debit.ID, value.Amount); !errors.Is(err, ErrReconciliation) {
		t.Fatalf("authority response link was trusted: %v", err)
	}
}

type walletReceiptFake struct{ receipt wallet.FullDebitRefund }

func (f walletReceiptFake) VerifyFullDebitRefund(context.Context, wallet.Scope, string, string) (wallet.FullDebitRefund, error) {
	return f.receipt, nil
}
