package food

import (
	"context"
	"errors"
	"testing"

	pay "github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

type compensationPaymentFake struct {
	PaymentService
	value        pay.Payment
	scope        pay.Scope
	refunds      int
	cancels      int
	ambiguous    bool
	beforeRefund func()
}

func (fake *compensationPaymentFake) Get(scope pay.Scope, id string) (pay.Payment, error) {
	if scope != fake.scope || id != fake.value.ID {
		return pay.Payment{}, pay.ErrPaymentNotFound
	}
	return fake.value, nil
}
func (fake *compensationPaymentFake) RequestRefundOnce(_ context.Context, scope pay.Scope, id string, amount pay.Money, _ string) (pay.Payment, error) {
	if scope != fake.scope || id != fake.value.ID {
		return pay.Payment{}, pay.ErrPaymentNotFound
	}
	if fake.beforeRefund != nil {
		fake.beforeRefund()
	}
	fake.refunds++
	fake.value.RefundAmount = &amount
	fake.value.Status = pay.StatusRefundSubmitted
	if fake.ambiguous {
		fake.value.Status = pay.StatusRefundFailed
		return fake.value, pay.ErrProviderUnavailable
	}
	return fake.value, nil
}
func (fake *compensationPaymentFake) CancelUncaptured(scope pay.Scope, id string) (pay.Payment, error) {
	if scope != fake.scope || id != fake.value.ID {
		return pay.Payment{}, pay.ErrPaymentNotFound
	}
	fake.cancels++
	fake.value.Status = pay.StatusCancelled
	return fake.value, nil
}

type compensationWalletFake struct {
	WalletService
	keys   []string
	scopes []wallet.Scope
}

func (fake *compensationWalletFake) ReverseDebit(scope wallet.Scope, key, _, _ string) (wallet.LedgerEntry, bool, error) {
	fake.keys = append(fake.keys, key)
	fake.scopes = append(fake.scopes, scope)
	if len(fake.keys) > 1 {
		return wallet.LedgerEntry{}, true, wallet.ErrAlreadyReversed
	}
	return wallet.LedgerEntry{ID: "reversal"}, false, nil
}

func compensationFixture() (Order, *compensationPaymentFake) {
	value := Order{ID: "order-id", CustomerID: "customer-id", Status: StatusRejected, Total: Money{AmountMinor: 1000, Currency: "INR"}, Payment: Payment{Method: string(pay.MethodRazorpay), Reference: "payment-id", Status: string(pay.StatusCaptured), RefundState: "PENDING"}, tenantID: "tenant-id", country: "IN"}
	payments := &compensationPaymentFake{scope: pay.Scope{TenantID: value.tenantID, Country: value.country, CustomerID: value.CustomerID}, value: pay.Payment{ID: value.Payment.Reference, OrderReference: value.ID, Method: pay.MethodRazorpay, Status: pay.StatusCaptured, Amount: pay.Money{AmountMinor: value.Total.AmountMinor, Currency: value.Total.Currency}}}
	return value, payments
}

func TestFoodCompensationNeverRepeatsAmbiguousRefundOrClaimsSettlement(t *testing.T) {
	value, payments := compensationFixture()
	payments.ambiguous = true
	done, err := compensateFood(t.Context(), payments, nil, &value)
	if done || !errors.Is(err, pay.ErrProviderUnavailable) || payments.refunds != 1 || value.Payment.Status != string(pay.StatusRefundFailed) || value.Payment.RefundState != "RECONCILIATION_REQUIRED" {
		t.Fatalf("ambiguous result: done=%t refunds=%d payment=%+v err=%v", done, payments.refunds, value.Payment, err)
	}
	for range 3 {
		done, err = compensateFood(t.Context(), payments, nil, &value)
		if done || err != nil || payments.refunds != 1 || value.Payment.RefundState != "RECONCILIATION_REQUIRED" {
			t.Fatalf("unsafe replay: done=%t refunds=%d payment=%+v err=%v", done, payments.refunds, value.Payment, err)
		}
	}
	payments.value.Status = pay.StatusRefunded // Signed callback authority.
	done, err = compensateFood(t.Context(), payments, nil, &value)
	if !done || err != nil || payments.refunds != 1 || value.Payment.RefundState != "REFUNDED" {
		t.Fatalf("authoritative settlement: done=%t payment=%+v err=%v", done, value.Payment, err)
	}
}

func TestFoodCompensationUsesStableWalletAuthorityAndCancelsUncaptured(t *testing.T) {
	value, payments := compensationFixture()
	value.walletDebitID, value.Payment.Method = "ledger-debit", string(pay.MethodWallet)
	payments.value.Method = pay.MethodWallet
	wallets := &compensationWalletFake{}
	for range 2 {
		done, err := compensateFood(t.Context(), payments, wallets, &value)
		if !done || err != nil || value.Payment.RefundState != "WALLET_REVERSED" || value.Payment.Status != string(pay.StatusCaptured) {
			t.Fatalf("wallet result: done=%t payment=%+v err=%v", done, value.Payment, err)
		}
	}
	if payments.refunds != 0 || wallets.keys[0] != wallets.keys[1] || wallets.scopes[0].TenantID != value.tenantID || wallets.scopes[0].CustomerID != value.CustomerID {
		t.Fatalf("unstable/unscoped wallet reversal: %+v", wallets)
	}
	value, payments = compensationFixture()
	value.Payment.Method, payments.value.Method, payments.value.Status = string(pay.MethodCOD), pay.MethodCOD, pay.StatusAuthorised
	done, err := compensateFood(t.Context(), payments, nil, &value)
	if !done || err != nil || payments.cancels != 1 || value.Payment.RefundState != "CANCELLED" {
		t.Fatalf("uncaptured cancellation: done=%t payment=%+v err=%v", done, value.Payment, err)
	}
}

func TestFoodCompensationRejectsMismatchedPaymentAndCancellation(t *testing.T) {
	value, payments := compensationFixture()
	payments.value.OrderReference = "other-order"
	if _, err := compensateFood(t.Context(), payments, nil, &value); !errors.Is(err, pay.ErrReconciliation) || payments.refunds != 0 {
		t.Fatalf("mismatched authority: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := compensateFood(ctx, payments, nil, &value); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation ignored: %v", err)
	}
}
