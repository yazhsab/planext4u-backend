package checkout

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/inventory"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

type countingOutcomeProvider struct {
	checkoutPaymentProvider
	refunds int
}

func (p *countingOutcomeProvider) Refund(_ context.Context, input payment.ProviderRefundRequest) (payment.ProviderRefundSubmission, error) {
	p.refunds++
	return payment.ProviderRefundSubmission{ProviderRefundReference: "refund-provider-" + input.PaymentID, Status: payment.StatusRefundSubmitted}, nil
}
func TestExpiredCheckoutCancelsBeforeLateCaptureAndRefundsOnce(t *testing.T) {
	now := time.Date(2026, 11, 4, 8, 0, 0, 0, time.UTC)
	fixture := newCheckoutFixtureWithClock(t, WalletHybrid, func() time.Time { return now })
	provider := &countingOutcomeProvider{}
	pay, err := payment.NewServiceWithProviders(func() time.Time { return now }, map[payment.Method][]byte{payment.MethodRazorpay: fixture.secret}, map[payment.Method]payment.ProviderInitializer{payment.MethodRazorpay: provider})
	if err != nil {
		t.Fatal(err)
	}
	fixture.payment = pay
	fixture.service.deps.Payment = pay
	quote, _, err := fixture.service.Quote(t.Context(), fixture.scope, "late-capture-quote-0001", QuoteRequest{CartRevision: 1, AddressID: "address-home-001", DeliverySlot: "slot-standard-001", WalletPoints: 400})
	if err != nil {
		t.Fatal(err)
	}
	placed, _, err := fixture.service.Place(t.Context(), fixture.scope, "late-capture-place-0001", quote.ID, payment.MethodRazorpay)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	fixture.inventory.Expire()
	payScope := payment.Scope{TenantID: fixture.scope.TenantID, Country: fixture.scope.Country, CustomerID: fixture.scope.CustomerID}
	cancelled, err := pay.CancelUncaptured(payScope, placed.Payment.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.service.ApplyProviderOutcome(t.Context(), "expired-checkout-outcome-001", cancelled); err != nil {
		t.Fatal(err)
	}
	current, err := fixture.orders.Get(orderScope(fixture.scope), placed.Order.ID)
	if err != nil || current.Status != order.StatusCancelled {
		t.Fatalf("expired order: %+v %v", current, err)
	}
	account, _ := fixture.wallet.Account(wallet.Scope{TenantID: fixture.scope.TenantID, Country: fixture.scope.Country, CustomerID: fixture.scope.CustomerID})
	if account.Balance != 1000 {
		t.Fatalf("wallet not restored: %+v", account)
	}
	event := payment.ProviderEvent{EventID: "late-provider-capture-001", PaymentID: placed.Payment.ID, ProviderReference: placed.Payment.ProviderReference, ProviderTransactionReference: "pay-late-capture-001", Status: payment.StatusCaptured, AmountMinor: placed.Payment.Amount.AmountMinor, Currency: "INR"}
	body, _ := json.Marshal(event)
	captured, _, err := pay.HandleWebhook(payment.MethodRazorpay, payment.Sign(fixture.secret, body), body)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.service.ApplyProviderOutcome(t.Context(), "late-provider-outcome-001", captured); err != nil {
		t.Fatal(err)
	}
	if err := fixture.service.ApplyProviderOutcome(t.Context(), "late-provider-outcome-001", captured); err != nil {
		t.Fatal(err)
	}
	actual, _ := pay.Get(payScope, placed.Payment.ID)
	if actual.Status != payment.StatusRefundSubmitted || provider.refunds != 1 {
		t.Fatalf("duplicate/false refund: %+v calls=%d", actual, provider.refunds)
	}
	current, _ = fixture.orders.Get(orderScope(fixture.scope), placed.Order.ID)
	if current.Status != order.StatusCancelled {
		t.Fatalf("expired stock was sold: %+v", current)
	}
	if available, _ := fixture.inventory.Available(inventory.Scope{TenantID: fixture.scope.TenantID, Country: fixture.scope.Country}, "variant-local-001"); available != 10 {
		t.Fatalf("stock changed: %d", available)
	}
	account, _ = fixture.wallet.Account(wallet.Scope{TenantID: fixture.scope.TenantID, Country: fixture.scope.Country, CustomerID: fixture.scope.CustomerID})
	if account.Balance != 1000 {
		t.Fatalf("duplicate wallet credit: %+v", account)
	}
}
func TestAcceptedNonCheckoutPaymentDoesNotTryToCreateCommerceOrder(t *testing.T) {
	fixture := newCheckoutFixture(t, WalletHybrid)
	scope := payment.Scope{TenantID: fixture.scope.TenantID, Country: fixture.scope.Country, CustomerID: fixture.scope.CustomerID}
	value, _, err := fixture.payment.Create(scope, "food-provider-pay-00001", "food-owned-order-001", payment.MethodCOD, payment.Money{AmountMinor: 500, Currency: "INR"})
	if err != nil {
		t.Fatal(err)
	}
	value, err = fixture.payment.MarkCODCollected(scope, value.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.service.ApplyProviderOutcome(t.Context(), "food-provider-event-00001", value); err != nil {
		t.Fatalf("valid domain payment rejected: %v", err)
	}
	orders, _ := fixture.orders.List(orderScope(fixture.scope))
	if len(orders) != 0 {
		t.Fatal("food receipt created commerce order")
	}
}
