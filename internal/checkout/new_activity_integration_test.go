//go:build integration

package checkout

import (
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/qcommerce"
	"testing"
)

func TestPostgresCatalogNewActivityBlocksNewQuotesAndPurchasesButPreservesPurchasedTerms(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "CHECKOUT_NEW_ACTIVITY_DATABASE_TEST_URL")
	f := newPGPlaceFixture(t, root)
	installQcommerceFixture(t, ctx, f)
	cfg := integrationfixture.RuntimePool(t, ctx, root, "planext4u_commerce_runtime").Config()
	cfg.MaxConns = 1
	owner, e := pgxpool.NewWithConfig(ctx, cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer owner.Close()
	f.store.pool = owner
	geo, _ := commercialgeo.NewService(owner, f.clock)
	qops, _ := qcommerce.NewService(owner, f.clock)
	for _, enable := range []func() error{func() error { return geo.EnableNewActivity(ctx) }, func() error { return qops.EnableNewActivity(ctx) }, func() error { return f.store.EnableNewActivity(ctx) }} {
		if e := enable(); e != nil {
			t.Fatal(e)
		}
	}
	f.service.deps.Geography = geo
	f.service.deps.QCommerce = qops
	configureGeography(f.store, geo)
	configureQCommerce(f.store, qops)
	request := QuoteRequest{CartRevision: 1, AddressID: f.quote.Address.ID, DeliverySlot: f.quote.Delivery.ID, WalletPoints: 0}
	originalQuote, _, e := f.service.Quote(ctx, f.scope, "new-activity-original-quote", request)
	if e != nil {
		t.Fatal(e)
	}
	placed, _, e := f.service.Place(ctx, f.scope, f.key, originalQuote.ID, payment.MethodCOD)
	if e != nil {
		t.Fatal(e)
	}
	f.assertExactlyOnce(t, ctx, 1, 0, 1, 1, 1000, 8)
	vendor := originalQuote.Items[0].VendorID
	deletion := uuid.NewString()
	if _, e = root.Exec(ctx, `INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,'SCHEDULED',clock_timestamp()-interval '1 hour',clock_timestamp()-interval '1 second')`, deletion, vendor); e != nil {
		t.Fatal(e)
	}
	if _, _, e = f.service.Quote(ctx, f.scope, "new-activity-deleted-vendor", request); e == nil {
		t.Fatal("new quote exposed an unavailable seller")
	}
	if _, _, e = f.service.Place(ctx, f.scope, "new-activity-deleted-vendor-place", originalQuote.ID, payment.MethodCOD); e == nil {
		t.Fatal("old quote authorized a new purchase after deletion")
	}
	replay, replayed, e := f.service.Place(ctx, f.scope, f.key, originalQuote.ID, payment.MethodCOD)
	if e != nil || !replayed || replay.Order.ID != placed.Order.ID || replay.Payment.ID != placed.Payment.ID {
		t.Fatal("original purchased authority changed", replayed, e)
	}
	f.assertExactlyOnce(t, ctx, 1, 0, 1, 1, 1000, 8)
	// The remaining routing subcase uses a separate buyer/vendor/facility source,
	// retaining the original deletion receipt and purchased order above.
	other := newPGPlaceFixture(t, root)
	_, _, otherFacility := installQcommerceFixture(t, ctx, other)
	cfg2 := integrationfixture.RuntimePool(t, ctx, root, "planext4u_commerce_runtime").Config()
	cfg2.MaxConns = 1
	otherOwner, e := pgxpool.NewWithConfig(ctx, cfg2)
	if e != nil {
		t.Fatal(e)
	}
	defer otherOwner.Close()
	other.store.pool = otherOwner
	otherGeo, _ := commercialgeo.NewService(otherOwner, other.clock)
	otherQ, _ := qcommerce.NewService(otherOwner, other.clock)
	if e = otherGeo.EnableNewActivity(ctx); e != nil {
		t.Fatal(e)
	}
	if e = otherQ.EnableNewActivity(ctx); e != nil {
		t.Fatal(e)
	}
	if e = other.store.EnableNewActivity(ctx); e != nil {
		t.Fatal(e)
	}
	other.service.deps.Geography = otherGeo
	other.service.deps.QCommerce = otherQ
	configureGeography(other.store, otherGeo)
	configureQCommerce(other.store, otherQ)
	rider := otherFacility.RiderIDs[0]
	if _, e = root.Exec(ctx, `INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,'COMPLETED',clock_timestamp()-interval '1 hour',clock_timestamp()+interval '1 hour')`, uuid.NewString(), rider); e != nil {
		t.Fatal(e)
	}
	qrequest := QuoteRequest{CartRevision: 1, AddressID: other.quote.Address.ID, DeliverySlot: other.quote.Delivery.ID, FulfillmentMode: FulfillmentQCommerce}
	if _, _, e = other.service.Quote(ctx, other.scope, "new-activity-deleted-rider", qrequest); e == nil {
		t.Fatal("new Q route included a deleted dedicated rider")
	}
	other.assertExactlyOnce(t, ctx, 0, 0, 0, 0, 1000, 10)
	// Missing source is a dependency failure, never a legacy fallback.
	if _, e = root.Exec(ctx, `REVOKE EXECUTE ON FUNCTION identity.participant_can_start_activity(text,text,text) FROM planext4u_commerce_runtime`); e != nil {
		t.Fatal(e)
	}
	if e = other.store.Ready(ctx); e == nil {
		t.Fatal("activity source grant outage passed readiness")
	}
	if _, _, e = other.service.Quote(ctx, other.scope, "new-activity-unavailable", QuoteRequest{CartRevision: 1, AddressID: other.quote.Address.ID, DeliverySlot: other.quote.Delivery.ID}); e == nil || errors.Is(e, ErrInvalidRequest) {
		t.Fatal("source outage was treated as valid request/legacy authority", e)
	}
}
