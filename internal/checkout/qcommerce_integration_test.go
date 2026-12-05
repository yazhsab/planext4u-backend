//go:build integration

package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/catalog"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/inventory"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/organization"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/qcommerce"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

func TestPostgresQcommerceCheckoutBindsAuthorityPhysicalStockCashAndPrivateRecovery(t *testing.T) {
	raw := os.Getenv("CHECKOUT_QCOMMERCE_DATABASE_TEST_URL")
	if raw == "" {
		t.Skip("CHECKOUT_QCOMMERCE_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	pool, e := pgxpool.New(ctx, raw)
	if e != nil {
		t.Fatal(e)
	}
	defer pool.Close()
	all, e := migrations.Discover("../../migrations")
	if e != nil {
		t.Fatal(e)
	}
	conn, e := pool.Acquire(ctx)
	if e != nil {
		t.Fatal(e)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	e = runner.Up(ctx, all, "all")
	conn.Release()
	if e != nil {
		t.Fatal(e)
	}
	f := newPGPlaceFixture(t, pool)
	qops, facility, facilityInput := installQcommerceFixture(t, ctx, f)
	cash, e := walletcash.NewService(pool, f.payments, f.clock)
	if e != nil {
		t.Fatal(e)
	}
	cash.SetPayerResolver(func(context.Context, walletcash.Scope) (payment.Payer, error) {
		return payment.Payer{Name: "Synthetic customer"}, nil
	})
	f.service.deps.CashWallet = cash
	topup, _, e := cash.CreateTopup(ctx, cashScope(f.scope), "qcommerce-actual-cash-funding", walletcash.TopupRequest{AmountMinor: 3000, Currency: "INR", PaymentMethod: payment.MethodRazorpay})
	if e != nil || topup.Payment == nil {
		t.Fatal(e)
	}
	f.capture(t, *topup.Payment)
	paid, e := f.payments.Get(paymentScope(f.scope), topup.Payment.ID)
	if e != nil {
		t.Fatal(e)
	}
	if e = cash.ApplyProviderOutcome(ctx, paid); e != nil {
		t.Fatal(e)
	}
	request := QuoteRequest{CartRevision: 1, AddressID: f.quote.Address.ID, DeliverySlot: f.quote.Delivery.ID, WalletPoints: 400, CashWalletMinor: 3000, FulfillmentMode: FulfillmentQCommerce}
	quote, _, e := f.service.Quote(ctx, f.scope, "qcommerce-physical-cash-quote", request)
	if e != nil || quote.QCommerceRoute == nil || quote.QCommerceRoute.Facility.ID != facility {
		t.Fatalf("physical quote %#v %v", quote.QCommerceRoute, e)
	}
	if quoteCash(quote) != 3000 || quote.WalletPointsRedeemed != 400 {
		t.Fatal("mixed tenders changed")
	}
	intent := placeIntent{ID: uuid.NewString(), Key: "qcommerce-tamper-probe", Fingerprint: quote.ID + "\x00COD", Scope: f.scope, Quote: cloneQuote(quote), Method: "COD", Reference: uuid.NewString(), ReservationExpiresAt: f.clock().Add(time.Minute)}
	for _, mutate := range []func(*placeIntent){func(i *placeIntent) { i.Quote.QCommerceRoute.Lines[0].Quantity++ }, func(i *placeIntent) { i.Quote.QCommerceRoute.CustomerID = uuid.NewString() }, func(i *placeIntent) { i.Quote.QCommerceRoute = nil }} {
		bad := intent
		bad.ID = uuid.NewString()
		bad.Key = "qcommerce-tamper-" + uuid.NewString()
		bad.Quote = cloneQuote(quote)
		mutate(&bad)
		if _, _, e = f.store.createPlaceIntent(ctx, bad); e == nil {
			t.Fatal("tampered route created financial authorization")
		}
	}
	var count int
	if e = pool.QueryRow(ctx, `SELECT count(*) FROM commerce.checkout_place_intents WHERE tenant_id=$1`, f.scope.TenantID).Scan(&count); e != nil || count != 0 {
		t.Fatalf("failed route persisted intent %d %v", count, e)
	}
	placed, _, e := f.service.Place(ctx, f.scope, f.key, quote.ID, payment.MethodCOD)
	if e != nil {
		t.Fatal(e)
	}
	if placed.Reservation.FacilityID != facility || placed.Reservation.State != inventory.StateCommitted || placed.Order.Snapshot.QCommerceRoute == nil || placed.Order.Snapshot.QCommerceRoute.Facility.ID != facility || placed.Order.Snapshot.CashTender == nil || placed.CashWalletDebit == nil {
		t.Fatalf("lost physical/cash source %+v", placed.Order.Snapshot)
	}
	account, e := cash.Account(ctx, cashScope(f.scope))
	if e != nil || account.BalanceMinor != 0 || account.ReservedMinor != 0 {
		t.Fatalf("cash not committed once %#v %v", account, e)
	}
	f.assertExactlyOnce(t, ctx, 1, 1, 2, 1, 600, 10)
	stocks, e := qops.FacilityStock(ctx, f.scope.TenantID, "IN", facility, "", 10)
	if e != nil || len(stocks.Items) != 1 || stocks.Items[0].Available != 8 || !stocks.Items[0].Reconciled {
		t.Fatalf("facility pool %#v %v", stocks, e)
	}
	// The public customer response is an allowlist; the actual restarted order
	// still carries complete route proof for dispatch, never a redacted copy.
	writer := httptest.NewRecorder()
	writeJSON(writer, 200, placed, false)
	for _, secret := range []string{"qcommerce_route", "geography_decisions", "evidence_reference", "rider_ids", "latitude_microdegrees"} {
		if strings.Contains(writer.Body.String(), secret) {
			t.Fatalf("customer response leaked %s", secret)
		}
	}
	f.restart(t)
	loaded, e := f.orders.Get(orderScope(f.scope), placed.Order.ID)
	if e != nil || loaded.Snapshot.QCommerceRoute == nil || loaded.Snapshot.QCommerceRoute.Fingerprint != quote.QCommerceRoute.Fingerprint || len(loaded.Snapshot.QCommerceRoute.Riders) != 1 || len(loaded.Snapshot.QCommerceRoute.CommercialDecisions) != 1 {
		t.Fatalf("restart lost private dispatch authority %#v %v", loaded.Snapshot.QCommerceRoute, e)
	}
	replayed, replay, e := f.service.Place(ctx, f.scope, f.key, quote.ID, payment.MethodCOD)
	if e != nil || !replay || replayed.Order.ID != placed.Order.ID {
		t.Fatalf("replay %v %v", replay, e)
	}
	f.assertExactlyOnce(t, ctx, 1, 1, 2, 1, 600, 10)
	// A later facility revision cannot reprice or erase an already accepted
	// order. New quotes immediately stop using the revoked location.
	auth := qcommerce.Authorization{ChangeID: uuid.NewString(), TenantID: f.scope.TenantID, Country: "IN", RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Verified facility operational shutdown"}
	facilityInput.ExpectedRevision = 1
	facilityInput.Active = false
	b, _ := json.Marshal(facilityInput)
	if e = qops.Apply(ctx, auth, qcommerce.SetFacility, facility, b); e != nil {
		t.Fatal(e)
	}
	if _, _, e = f.service.Quote(ctx, f.scope, "qcommerce-after-facility-shutdown", request); !errors.Is(e, ErrSlotNotAvailable) {
		t.Fatalf("new quote ignored shutdown: %v", e)
	}
	if _, _, e = f.service.Place(ctx, f.scope, f.key, quote.ID, payment.MethodCOD); e != nil {
		t.Fatalf("accepted purchase changed after revocation: %v", e)
	}
}

func installQcommerceFixture(t *testing.T, ctx context.Context, f *pgPlaceFixture) (*qcommerce.Service, string, qcommerce.FacilityInput) {
	t.Helper()
	pool := f.pool
	vendor := f.quote.Items[0].VendorID
	rider := uuid.NewString()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := pool.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	for i, subject := range []string{vendor, f.scope.CustomerID, rider} {
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,$3)`, subject, f.scope.TenantID, f.clock())
		exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at) VALUES($1,$2,$3)`, subject, []string{"VENDOR", "CUSTOMER", "RIDER"}[i], f.clock())
	}
	exec(`INSERT INTO supply.vendor_applications(id,tenant_id,country,vendor_identity_id,revision,status,business_name,business_type,contact_name,verified,created_at,updated_at) VALUES($1,$2,'IN',$3,1,'APPROVED','Fixture warehouse supplier','PRODUCT','Contact',true,$4,$4)`, uuid.NewString(), f.scope.TenantID, vendor, f.clock())
	exec(`INSERT INTO fulfillment.rider_profiles(id,tenant_id,country,rider_identity_id,revision,status,full_name,phone_masked,vehicle_type,vehicle_number,bank_reference,bank_status,zones,max_concurrent,documents,created_at,updated_at) VALUES($1,$2,'IN',$3,1,'APPROVED','Fixture rider','***1234','BIKE','SYNTHETIC','synthetic-bank-authority','VERIFIED',ARRAY['600001'],2,'[]',$4,$4)`, uuid.NewString(), f.scope.TenantID, rider, f.clock())
	orgh, _ := organization.NewService(pool, f.clock)
	a := organization.Authorization{TenantID: f.scope.TenantID, Country: "IN", RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Independent warehouse source authority fixture", GlobalAuthority: true}
	apply := func(action, id string, in any) {
		t.Helper()
		a.ChangeID = uuid.NewString()
		b, _ := json.Marshal(in)
		if e := orgh.Apply(ctx, a, action, id, b); e != nil {
			t.Fatal(e)
		}
	}
	hq, country, state, city := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	apply(organization.CreateGeography, hq, organization.GeographyInput{ID: hq, Kind: "HQ", Name: "HQ"})
	apply(organization.CreateGeography, country, organization.GeographyInput{ID: country, Kind: "COUNTRY", Code: "IN", ParentID: hq, Name: "India"})
	apply(organization.CreateGeography, state, organization.GeographyInput{ID: state, Kind: "STATE", Code: "TN", ParentID: country, Name: "Tamil Nadu", ZoneCode: "SOUTH"})
	apply(organization.CreateGeography, city, organization.GeographyInput{ID: city, Kind: "CITY", Code: "CHENNAI", ParentID: state, Name: "Chennai", PostalCodes: []string{"600001"}})
	geo, _ := commercialgeo.NewService(pool, f.clock)
	ga := commercialgeo.Authorization{TenantID: a.TenantID, Country: a.Country, RequestedBy: a.RequestedBy, ApprovedBy: a.ApprovedBy, Reason: a.Reason}
	geoApply := func(action, id string, in any) {
		t.Helper()
		ga.ChangeID = uuid.NewString()
		b, _ := json.Marshal(in)
		if e := geo.Apply(ctx, ga, action, id, b); e != nil {
			t.Fatal(e)
		}
	}
	geoApply(commercialgeo.SetVendorReach, vendor, commercialgeo.VendorReachInput{ApplicationRevision: 1, Tier: "PAN_INDIA_DIAMOND", CityID: city, Coordinates: commercialgeo.Coordinates{}, EvidenceReference: "fieldvisit:approved-origin", ValidUntil: f.clock().Add(24 * time.Hour)})
	geoApply(commercialgeo.AttestDeliveryLocation, f.quote.Address.ID, commercialgeo.DeliveryLocationInput{CustomerID: f.scope.CustomerID, AddressRevision: f.quote.Address.Revision, CityID: city, Coordinates: commercialgeo.Coordinates{Longitude: 3000}, EvidenceReference: "geocoder:approved-destination", ValidUntil: f.clock().Add(24 * time.Hour)})
	line := f.quote.Items[0]
	item := catalog.Item{ID: line.ItemID, VendorID: vendor, Available: true, Variants: []catalog.Variant{{ID: line.VariantID, Available: true, Price: catalog.Money{AmountMinor: line.UnitPrice.AmountMinor, Currency: line.UnitPrice.Currency}}}}
	b, _ := json.Marshal(item)
	exec(`INSERT INTO catalog.items(id,tenant_id,country,kind,title,status,version,updated_at) VALUES($1,$2,'IN','ITEM',$3,'PUBLISHED',1,$4)`, item.ID, f.scope.TenantID, b, f.clock())
	qops, _ := qcommerce.NewService(pool, f.clock)
	facility := uuid.NewString()
	fa := qcommerce.Authorization{ChangeID: uuid.NewString(), TenantID: a.TenantID, Country: a.Country, RequestedBy: a.RequestedBy, ApprovedBy: a.ApprovedBy, Reason: a.Reason}
	in := qcommerce.FacilityInput{Kind: "WAREHOUSE", Name: "Central market hub", CityID: city, Coordinates: commercialgeo.Coordinates{Longitude: 1000}, RadiusMeters: 1000, PostalCodes: []string{"600001"}, RiderIDs: []string{rider}, EvidenceReference: "fieldvisit:approved-facility", ValidUntil: f.clock().Add(24 * time.Hour), Active: true}
	b, _ = json.Marshal(in)
	if e := qops.Apply(ctx, fa, qcommerce.SetFacility, facility, b); e != nil {
		t.Fatal(e)
	}
	fa.ChangeID = uuid.NewString()
	b, _ = json.Marshal(qcommerce.ReceiveInput{Reference: "warehouse:approved-physical-receipt", Lines: []inventory.Line{{VariantID: line.VariantID, Quantity: 10}}})
	if e := qops.Apply(ctx, fa, qcommerce.ReceiveStock, facility, b); e != nil {
		t.Fatal(e)
	}
	terms, e := NewStaticCommercialTermsResolver([]CommercialTermsPolicy{{TenantID: a.TenantID, Country: "IN", Version: financial.Version, DefaultVendorTier: "PAN_INDIA_DIAMOND", DefaultCommissionBasisPoints: 1000, DefaultWalletBasisPoints: 4000}})
	if e != nil {
		t.Fatal(e)
	}
	f.service.deps.CommercialTerms = terms
	f.service.deps.Geography = geo
	f.service.deps.QCommerce = qops
	configureGeography(f.store, geo)
	configureQCommerce(f.store, qops)
	return qops, facility, in
}
