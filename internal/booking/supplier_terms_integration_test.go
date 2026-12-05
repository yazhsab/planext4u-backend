//go:build integration

package booking

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/bookingbalance"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/settlementsource"
	"github.com/yazhsab/planext4u-backend/internal/supplierterms"
)

func TestPostgresBookingSupplierAdvanceRequiresActualAuthorizedFinalReceipt(t *testing.T) {
	ctx, pool := integrationfixture.Database(t, "SUPPLIER_TERMS_DATABASE_TEST_URL")
	f := newBookingCreateFixture(t, pool)
	var providerID string
	if err := pool.QueryRow(ctx, `UPDATE booking.offerings SET payment_mode='ADVANCE' WHERE id=$1 RETURNING provider_id::text`, f.offeringID).Scan(&providerID); err != nil {
		t.Fatal(err)
	}
	if err := f.service.ReleaseHold(f.scope, f.holdID); err != nil {
		t.Fatal(err)
	}
	hold, _, err := f.service.Hold(f.scope, "review-advance-price-before-paying", f.slotID, "600001")
	if err != nil || hold.PriceQuote == nil {
		t.Fatal(err)
	}
	f.holdID = hold.ID
	f.holdQuoteFingerprint = hold.PriceQuote.Fingerprint
	policyService, _, _ := integrationfixture.SupplierAuthority(t, ctx, pool, f.clock, f.scope.TenantID, f.scope.CustomerID, providerID, "BOOKING")
	f.service.SetSupplierTermsAuthorizer(policyService)
	current, _, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodWallet))
	if err != nil || current.AmountDue.AmountMinor != 10000 {
		t.Fatal(current.AmountDue, err)
	}
	current = completeSupplierBooking(t, f, current, providerID)
	scope := settlementsource.Scope{TenantID: f.scope.TenantID, Country: "IN", AccountID: providerID, ApplicationRole: "VENDOR"}
	tx, _ := pool.Begin(ctx)
	_, err = settlementsource.LoadSupplierPayable(ctx, tx, scope, "BOOKING", current.ID)
	tx.Rollback(ctx)
	if !errors.Is(err, settlementsource.ErrIneligible) {
		t.Fatal("completed advance alone funded full supplier payout", err)
	}
	balance, err := bookingbalance.NewService(pool, f.payments, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	balance.SetPayerResolver(func(context.Context, bookingbalance.Scope) (payment.Payer, error) {
		return payment.Payer{Name: "Synthetic customer"}, nil
	})
	bs := bookingbalance.Scope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID}
	view, err := balance.Get(ctx, bs, current.ID)
	if err != nil || view.Balance.AmountMinor != 40000 {
		t.Fatal(view, err)
	}
	view, _, err = balance.Collect(ctx, bs, "supplier-original-final-consent", current.ID, bookingbalance.Request{ExpectedRevision: view.BookingRevision, PaymentMethod: payment.MethodRazorpay})
	if err != nil || view.Payment == nil {
		t.Fatal(view, err)
	}
	f.capture(t, *view.Payment)
	paid, err := f.payments.Get(payment.Scope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID}, view.Payment.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = balance.ApplyProviderOutcome(ctx, paid); err != nil {
		t.Fatal(err)
	}
	entry, proof := integrationfixture.CreditSupplier(t, ctx, pool, scope, "BOOKING", current.ID, f.clock())
	if entry.GrossMinor != 50000 || proof.AmountMinor != 45000 {
		t.Fatal("advance/full earned supplier amount confused", entry, proof)
	}
	if _, err = f.payments.RequestRefundOnce(ctx, payment.Scope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID}, paid.ID, paid.Amount, "Original final payment refund requested"); err != nil {
		t.Fatal(err)
	}
	tx, _ = pool.Begin(ctx)
	defer tx.Rollback(ctx)
	if _, err = settlementsource.Validate(ctx, tx, scope, []settlementsource.Entry{entry}); !errors.Is(err, settlementsource.ErrIneligible) {
		t.Fatal("refunding final receipt still funded supplier payout", err)
	}
}

func TestPostgresBookingSupplierAuthorizationPreservesHostedPaymentExpiry(t *testing.T) {
	ctx, pool := integrationfixture.Database(t, "SUPPLIER_TERMS_DATABASE_TEST_URL")
	f := newBookingCreateFixture(t, pool)
	var providerID string
	if err := pool.QueryRow(ctx, `SELECT provider_id::text FROM booking.offerings WHERE id=$1`, f.offeringID).Scan(&providerID); err != nil {
		t.Fatal(err)
	}
	policyService, _, _ := integrationfixture.SupplierAuthority(t, ctx, pool, f.clock, f.scope.TenantID, f.scope.CustomerID, providerID, "BOOKING")
	f.service.SetSupplierTermsAuthorizer(policyService)
	f.service.SetPayerResolver(func(context.Context, Scope) (payment.Payer, error) {
		f.advance(11 * time.Minute)
		return payment.Payer{Name: "Synthetic customer"}, nil
	})
	if _, _, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodRazorpay)); !errors.Is(err, ErrCreationPending) {
		t.Fatal(err)
	}
	if f.provider.inits.Load() != 0 {
		t.Fatal("supplier authorizer dropped hosted consent expiry")
	}
	if _, err := f.service.RecoverCreateIntents(ctx, 10); err != nil {
		t.Fatal(err)
	}
	f.assertMoney(t, 0, 0, 1000)
}

func TestPostgresBookingOriginalSupplierTermsFreezeFullPriceAcrossRecovery(t *testing.T) {
	ctx, pool := integrationfixture.Database(t, "SUPPLIER_TERMS_DATABASE_TEST_URL")
	f := newBookingCreateFixture(t, pool)
	policyService, _ := supplierterms.NewService(pool, f.clock)
	f.service.SetSupplierTermsAuthorizer(policyService)
	if _, _, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodWallet)); !errors.Is(err, supplierterms.ErrUnavailable) {
		t.Fatal("missing agreement charged customer", err)
	}
	f.assertMoney(t, 0, 0, 1000)
	var providerID string
	if err := pool.QueryRow(ctx, `SELECT provider_id::text FROM booking.offerings WHERE id=$1`, f.offeringID).Scan(&providerID); err != nil {
		t.Fatal(err)
	}
	policyService, auth, policy := integrationfixture.SupplierAuthority(t, ctx, pool, f.clock, f.scope.TenantID, f.scope.CustomerID, providerID, "BOOKING")
	f.service.SetSupplierTermsAuthorizer(policyService)
	f.service.wallet = &lostBookingDebit{PostgresService: f.points}
	if _, _, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodWallet)); !errors.Is(err, ErrCreationPending) {
		t.Fatal("lost acknowledgement not recoverable", err)
	}
	var before []byte
	if err := pool.QueryRow(ctx, `SELECT authorized_terms->'Supplier' FROM booking.creation_intents WHERE tenant_id=$1`, f.scope.TenantID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	var frozen supplierterms.Snapshot
	if json.Unmarshal(before, &frozen) != nil || frozen.PayeeID != providerID || frozen.GrossMinor != 50000 || frozen.CommissionMinor != 5000 || frozen.NetMinor != 45000 || frozen.TaxMinor != 0 {
		t.Fatal("original fullprice supplier terms wrong", frozen)
	}
	policy.ExpectedRevision = 1
	policy.Version = "supplier-agreement-v2"
	policy.Active = false
	policy.TierRates[0].CommissionBasisPoints = 2000
	auth.ChangeID = uuid.NewString()
	integrationfixture.PublishSupplier(t, ctx, policyService, auth, policy)
	f.restart(t)
	f.service.SetSupplierTermsAuthorizer(policyService)
	f.advance(3 * time.Second)
	if n, err := f.service.RecoverCreateIntents(ctx, 10); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	current, replay, err := f.service.Create(ctx, f.scope, f.key, f.request(payment.MethodWallet))
	if err != nil || !replay {
		t.Fatal(err)
	}
	f.assertMoney(t, 1, 1, 500)
	current = completeSupplierBooking(t, f, current, providerID)
	scope := settlementsource.Scope{TenantID: f.scope.TenantID, Country: "IN", AccountID: providerID, ApplicationRole: "VENDOR"}
	entry, proof := integrationfixture.CreditSupplier(t, ctx, pool, scope, "BOOKING", current.ID, f.clock())
	if proof.AmountMinor != 45000 || entry.CommissionMinor != 5000 || entry.TaxMinor != 0 {
		t.Fatal("newdisabledpolicy repriced original service", entry, proof)
	}
	tx, _ := pool.Begin(ctx)
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `UPDATE booking.bookings SET provider_id=$2 WHERE id=$1`, current.ID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if _, err = settlementsource.Validate(ctx, tx, scope, []settlementsource.Entry{entry}); !errors.Is(err, settlementsource.ErrIneligible) {
		t.Fatal("changed completed provider retained original payable", err)
	}
}

func completeSupplierBooking(t *testing.T, f *bookingCreateFixture, current Booking, providerID string) Booking {
	t.Helper()
	var err error
	provider := Actor{TenantID: f.scope.TenantID, Country: "IN", Subject: providerID, Roles: []string{"VENDOR"}}
	current, _, err = f.service.ProviderTransition(provider, "supplier-booking-accept", current.ID, current.Revision, StatusAccepted, "Accepted original service")
	if err != nil {
		t.Fatal(err)
	}
	customer := Actor{TenantID: f.scope.TenantID, Country: "IN", Subject: f.scope.CustomerID, Roles: []string{"CUSTOMER"}}
	loaded, err := f.service.Get(customer, current.ID)
	if err != nil || loaded.StartOTP == "" {
		t.Fatal(err)
	}
	for _, status := range []Status{StatusProviderEnRoute, StatusArrived, StatusStartOTPRequired} {
		current, _, err = f.service.ProviderTransition(provider, "supplier-booking-"+string(status), current.ID, current.Revision, status, "Original provider progress")
		if err != nil {
			t.Fatal(err)
		}
	}
	current, _, err = f.service.Start(provider, "supplier-booking-start-original", current.ID, current.Revision, loaded.StartOTP)
	if err != nil {
		t.Fatal(err)
	}
	current, _, err = f.service.ProviderTransition(provider, "supplier-booking-work-evidence", current.ID, current.Revision, StatusCompletionEvidenceRequired, "Original service completed")
	if err != nil {
		t.Fatal(err)
	}
	photo := uuid.NewString()
	f.service.SetMediaValidator(bookingMediaAuthorityFunc(func(_ context.Context, tenant, country, owner, asset string, purpose media.Purpose, resources ...string) error {
		if tenant != f.scope.TenantID || country != "IN" || owner != providerID || asset != photo || purpose != media.PurposeServiceCompletion || len(resources) != 1 || resources[0] != current.ID {
			return media.ErrConflict
		}
		return nil
	}))
	current, _, err = f.service.Complete(provider, "supplier-booking-complete-photo", current.ID, current.Revision, photo)
	if err != nil {
		t.Fatal(err)
	}
	current, _, err = f.service.ConfirmCompletion(f.scope, "supplier-booking-customer-confirm", current.ID, current.Revision)
	if err != nil {
		t.Fatal(err)
	}

	return current
}
