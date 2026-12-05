package food

import (
	"context"
	"errors"
	"testing"

	pay "github.com/yazhsab/planext4u-backend/internal/payment"
)

type payerPaymentFake struct {
	PaymentService
	calls int
	scope pay.Scope
	payer pay.Payer
}

func (fake *payerPaymentFake) CreateWithPayer(_ context.Context, scope pay.Scope, _, reference string, method pay.Method, amount pay.Money, payer pay.Payer) (pay.Payment, bool, error) {
	fake.calls++
	fake.scope, fake.payer = scope, payer
	return pay.Payment{ID: "payment", OrderReference: reference, Method: method, Amount: amount, Status: pay.StatusAuthorisationPending}, false, nil
}

func TestFoodOnlinePayerUsesScopedIdentityAndFailsClosed(t *testing.T) {
	payments := &payerPaymentFake{}
	service := &PostgresService{payments: payments}
	actor := Actor{TenantID: "tenant", Country: "NG", Subject: "customer", Roles: []string{"CUSTOMER"}}
	amount := pay.Money{AmountMinor: 10000, Currency: "NGN"}
	if _, _, err := service.createFoodPayment(t.Context(), actor, "key", "food-order", pay.MethodPaystack, amount); !errors.Is(err, pay.ErrProviderUnavailable) || payments.calls != 0 {
		t.Fatalf("unconfigured payer initialized checkout: calls=%d err=%v", payments.calls, err)
	}
	service.SetPayerResolver(func(_ context.Context, actual Actor) (pay.Payer, error) {
		if actual.TenantID != actor.TenantID || actual.Country != actor.Country || actual.Subject != actor.Subject {
			t.Fatalf("identity lookup crossed customer: %+v", actual)
		}
		return pay.Payer{Email: "owned@example.test"}, nil
	})
	value, _, err := service.createFoodPayment(t.Context(), actor, "key", "food-order", pay.MethodPaystack, amount)
	if err != nil || payments.calls != 1 || payments.payer.Email != "owned@example.test" || payments.scope.CustomerID != actor.Subject || value.Status != pay.StatusAuthorisationPending {
		t.Fatalf("scoped online payer: payment=%+v scope=%+v payer=%+v err=%v", value, payments.scope, payments.payer, err)
	}
	service.SetPayerResolver(func(context.Context, Actor) (pay.Payer, error) { return pay.Payer{}, pay.ErrPaymentNotFound })
	if _, _, err := service.createFoodPayment(t.Context(), actor, "key", "food-order", pay.MethodPaystack, amount); !errors.Is(err, pay.ErrPaymentNotFound) || payments.calls != 1 {
		t.Fatalf("failed identity lookup initialized provider: calls=%d err=%v", payments.calls, err)
	}
	service.SetPayerResolver(func(context.Context, Actor) (pay.Payer, error) { return pay.Payer{}, nil })
	if _, _, err := service.createFoodPayment(t.Context(), actor, "key", "food-order", pay.MethodPaystack, amount); !errors.Is(err, pay.ErrInvalidRequest) || payments.calls != 1 {
		t.Fatalf("empty owned email initialized Paystack: calls=%d err=%v", payments.calls, err)
	}
}
