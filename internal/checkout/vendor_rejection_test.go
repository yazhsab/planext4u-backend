package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/yazhsab/planext4u-backend/internal/inventory"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
	"testing"
	"time"
)

type rejectionProvider struct {
	checkoutPaymentProvider
	calls     int
	ambiguous bool
}

func (provider *rejectionProvider) Refund(ctx context.Context, input payment.ProviderRefundRequest) (payment.ProviderRefundSubmission, error) {
	provider.calls++
	if provider.ambiguous {
		return payment.ProviderRefundSubmission{}, errors.New("ambiguous remote timeout")
	}
	return provider.checkoutPaymentProvider.Refund(ctx, input)
}
func rejectionFixture(t *testing.T) (checkoutFixture, *time.Time, *rejectionProvider) {
	t.Helper()
	now := time.Date(2026, 8, 27, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	fixture := newCheckoutFixtureWithClock(t, WalletHybrid, clock)
	provider := &rejectionProvider{}
	fixture.payment, _ = payment.NewServiceWithProviders(clock, map[payment.Method][]byte{payment.MethodRazorpay: fixture.secret}, map[payment.Method]payment.ProviderInitializer{payment.MethodRazorpay: provider})
	fixture.service.deps.Payment = fixture.payment
	return fixture, &now, provider
}
func placeForRejection(t *testing.T, fixture checkoutFixture, method payment.Method) PlaceResult {
	t.Helper()
	quoted, _, err := fixture.service.Quote(context.Background(), fixture.scope, "vendor-rejection-quote-001", QuoteRequest{CartRevision: 1, AddressID: "address-home-001", DeliverySlot: "slot-standard-001", WalletPoints: 400})
	if err != nil {
		t.Fatal(err)
	}
	placed, _, err := fixture.service.Place(context.Background(), fixture.scope, "vendor-rejection-place-001", quoted.ID, method)
	if err != nil {
		t.Fatal(err)
	}
	if placed.Order.Status == order.StatusPendingPayment {
		body, _ := json.Marshal(payment.ProviderEvent{EventID: "vendor-rejection-capture-01", PaymentID: placed.Payment.ID, ProviderReference: placed.Payment.ProviderReference, Status: payment.StatusCaptured, AmountMinor: placed.Payment.Amount.AmountMinor, Currency: "INR"})
		if _, _, err = fixture.payment.HandleWebhook(method, payment.Sign(fixture.secret, body), body); err != nil {
			t.Fatal(err)
		}
		placed.Order, _, err = fixture.service.FinalizeCapturedPayment(fixture.scope, "vendor-rejection-finalize-1", placed.Payment.ID)
		if err != nil {
			t.Fatal(err)
		}
	}
	return placed
}
func assertRejectionRestored(t *testing.T, fixture checkoutFixture) {
	t.Helper()
	available, _ := fixture.inventory.Available(inventory.Scope{TenantID: fixture.scope.TenantID, Country: fixture.scope.Country}, "variant-local-001")
	account, _ := fixture.wallet.Account(wallet.Scope{TenantID: fixture.scope.TenantID, Country: fixture.scope.Country, CustomerID: fixture.scope.CustomerID})
	if available != 10 || account.Balance != 1000 || !wallet.Verify(account) {
		t.Fatalf("stock/wallet not restored exactly once: available=%d balance=%d", available, account.Balance)
	}
}
func TestVendorCODRejectionDurablyCancelsPaymentAndRestoresStockAndWallet(t *testing.T) {
	fixture, _, provider := rejectionFixture(t)
	placed := placeForRejection(t, fixture, payment.MethodCOD)
	rejected, replay, err := fixture.service.RejectVendorOrder(t.Context(), fixture.scope, "vendor-reject-command-0001", placed.Order.ID, placed.Order.Revision, "No capacity to fulfill")
	if err != nil || replay || rejected.Status != order.StatusRejected {
		t.Fatalf("reject: %+v %v", rejected, err)
	}
	if count, err := fixture.service.ProcessVendorRejections(t.Context(), 10); err != nil || count != 1 {
		t.Fatalf("compensate: count=%d err=%v", count, err)
	}
	assertRejectionRestored(t, fixture)
	if value, err := fixture.payment.Get(payment.Scope{TenantID: fixture.scope.TenantID, Country: fixture.scope.Country, CustomerID: fixture.scope.CustomerID}, placed.Payment.ID); err != nil || value.Status != payment.StatusCancelled || provider.calls != 0 {
		t.Fatalf("COD payment: %+v %v", value, err)
	}
	if _, replay, err := fixture.service.RejectVendorOrder(t.Context(), fixture.scope, "vendor-reject-command-0001", placed.Order.ID, placed.Order.Revision, "No capacity to fulfill"); err != nil || !replay {
		t.Fatalf("rejection replay: %v", err)
	}
	if count, err := fixture.service.ProcessVendorRejections(t.Context(), 10); err != nil || count != 0 {
		t.Fatalf("completed intent repeated: %d %v", count, err)
	}
}
func TestVendorCapturedRejectionWaitsForActualRefundWithoutDuplicatePost(t *testing.T) {
	for _, ambiguous := range []bool{false, true} {
		t.Run(map[bool]string{false: "submitted", true: "ambiguous_timeout"}[ambiguous], func(t *testing.T) {
			fixture, now, provider := rejectionFixture(t)
			provider.ambiguous = ambiguous
			placed := placeForRejection(t, fixture, payment.MethodRazorpay)
			if _, _, err := fixture.service.RejectVendorOrder(t.Context(), fixture.scope, "vendor-reject-captured-001", placed.Order.ID, placed.Order.Revision, "Vendor cannot fulfill"); err != nil {
				t.Fatal(err)
			}
			count, err := fixture.service.ProcessVendorRejections(t.Context(), 10)
			if count != 0 || (ambiguous && err == nil) {
				t.Fatalf("premature refund completion: count=%d err=%v", count, err)
			}
			assertRejectionRestored(t, fixture)
			*now = now.Add(4 * time.Second)
			if count, err := fixture.service.ProcessVendorRejections(t.Context(), 10); err != nil || count != 0 || provider.calls != 1 {
				t.Fatalf("pending refund submitted twice: count=%d calls=%d err=%v", count, provider.calls, err)
			}
			// Even an explicit stale-worker call cannot resubmit after an ambiguous result.
			if _, err := fixture.payment.RequestRefundOnce(t.Context(), payment.Scope{TenantID: fixture.scope.TenantID, Country: fixture.scope.Country, CustomerID: fixture.scope.CustomerID}, placed.Payment.ID, placed.Payment.Amount, "Vendor rejected order"); err != nil || provider.calls != 1 {
				t.Fatalf("single-submission guard: calls=%d err=%v", provider.calls, err)
			}
			body, _ := json.Marshal(payment.ProviderEvent{EventID: "vendor-rejection-refunded-01", PaymentID: placed.Payment.ID, ProviderReference: placed.Payment.ProviderReference, Status: payment.StatusRefunded, AmountMinor: placed.Payment.Amount.AmountMinor, Currency: "INR"})
			if _, _, err := fixture.payment.HandleWebhook(payment.MethodRazorpay, payment.Sign(fixture.secret, body), body); err != nil {
				t.Fatal(err)
			}
			if current, _, err := fixture.service.FinalizeProviderRefund("vendor-refund-finalize-001", placed.Payment.ID); err != nil || current.Status != order.StatusRejected {
				t.Fatalf("refund confirmation: %+v %v", current, err)
			}
			*now = now.Add(8 * time.Second)
			if count, err := fixture.service.ProcessVendorRejections(t.Context(), 10); err != nil || count != 1 {
				t.Fatalf("confirmed refund did not complete: %d %v", count, err)
			}
			assertRejectionRestored(t, fixture)
		})
	}
}
