package booking

import (
	"context"
	"errors"
	"testing"

	"github.com/yazhsab/planext4u-backend/internal/payment"
)

type payerPaymentFake struct {
	PaymentService
	calls int
	scope payment.Scope
	payer payment.Payer
}

func (fake *payerPaymentFake) CreateWithPayer(_ context.Context, scope payment.Scope, _, reference string, method payment.Method, amount payment.Money, payer payment.Payer) (payment.Payment, bool, error) {
	fake.calls++
	fake.scope, fake.payer = scope, payer
	return payment.Payment{ID: "payment", OrderReference: reference, Method: method, Amount: amount, Status: payment.StatusAuthorisationPending}, false, nil
}

func TestBookingOnlinePayerUsesScopedIdentityAndFailsClosed(t *testing.T) {
	payments := &payerPaymentFake{}
	service := &PostgresService{payments: payments}
	scope := Scope{TenantID: "tenant", Country: "NG", CustomerID: "customer"}
	amount := payment.Money{AmountMinor: 10000, Currency: "NGN"}
	if _, _, err := service.createBookingPayment(t.Context(), scope, "key", "booking", payment.MethodPaystack, amount); !errors.Is(err, payment.ErrProviderUnavailable) || payments.calls != 0 {
		t.Fatalf("unconfigured payer initialized checkout: calls=%d err=%v", payments.calls, err)
	}
	service.SetPayerResolver(func(_ context.Context, actual Scope) (payment.Payer, error) {
		if actual != scope {
			t.Fatalf("identity lookup crossed customer: %+v", actual)
		}
		return payment.Payer{Email: "owned@example.test"}, nil
	})
	value, _, err := service.createBookingPayment(t.Context(), scope, "key", "booking", payment.MethodPaystack, amount)
	if err != nil || payments.calls != 1 || payments.payer.Email != "owned@example.test" || payments.scope.CustomerID != scope.CustomerID || value.Status != payment.StatusAuthorisationPending {
		t.Fatalf("scoped online payer: payment=%+v scope=%+v payer=%+v err=%v", value, payments.scope, payments.payer, err)
	}
	service.SetPayerResolver(func(context.Context, Scope) (payment.Payer, error) {
		return payment.Payer{}, payment.ErrPaymentNotFound
	})
	if _, _, err := service.createBookingPayment(t.Context(), scope, "key", "booking", payment.MethodPaystack, amount); !errors.Is(err, payment.ErrPaymentNotFound) || payments.calls != 1 {
		t.Fatalf("failed identity lookup initialized provider: calls=%d err=%v", payments.calls, err)
	}
	service.SetPayerResolver(func(context.Context, Scope) (payment.Payer, error) { return payment.Payer{}, nil })
	if _, _, err := service.createBookingPayment(t.Context(), scope, "key", "booking", payment.MethodPaystack, amount); !errors.Is(err, payment.ErrInvalidRequest) || payments.calls != 1 {
		t.Fatalf("empty owned email initialized Paystack: calls=%d err=%v", payments.calls, err)
	}
}
