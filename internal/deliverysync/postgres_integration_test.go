//go:build integration

package deliverysync

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/order"
)

type fixtureMediaAuthority struct{}

func (fixtureMediaAuthority) Validate(context.Context, string, string, string, string, media.Purpose, ...string) error {
	return nil
}

// Run only against a disposable database. This provisions all owned schemas.
func TestPostgresProductRiderDeliveryUpdatesCustomerOrderExactlyOnce(t *testing.T) {
	databaseURL := os.Getenv("DELIVERY_SYNC_DATABASE_TEST_URL")
	if databaseURL == "" {
		t.Skip("DELIVERY_SYNC_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	connection, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	catalogue, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrations.NewRunner(connection.Conn())
	if err != nil {
		t.Fatal(err)
	}
	if err = runner.Up(ctx, catalogue, "all"); err != nil {
		t.Fatal(err)
	}
	connection.Release()
	now := time.Now().UTC().Truncate(time.Microsecond)
	clock := func() time.Time { return now }
	products, _ := order.NewPostgresService(pool, clock)
	tenant, rider, operator, sourceCustomer, sourceVendor := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	zero := order.Money{Currency: "INR"}
	amount := order.Money{Currency: "INR", AmountMinor: 1000}
	snapshot := order.CheckoutSnapshot{CartRevision: 1, Lines: []order.LineSnapshot{{VariantID: uuid.NewString(), ItemID: uuid.NewString(), ItemName: "Local essentials", VariantName: "Standard", Quantity: 1, UnitPrice: amount, LineTotal: amount, VendorID: sourceVendor, VendorTier: "STANDARD", CommercialRuleSource: "PLAN_DEFAULT"}}, Address: order.AddressSnapshot{AddressID: uuid.NewString(), Label: "Home", PostalCode: "600001", Locality: "Chennai"}, Delivery: order.DeliverySnapshot{SlotID: uuid.NewString(), WindowStart: now, WindowEnd: now.Add(time.Hour), Fee: zero}, Subtotal: amount, Discount: zero, Tax: zero, Fees: zero, ProductTax: zero, ProductTaxTreatment: "INCLUSIVE", PlatformFee: zero, PlatformFeeTax: zero, DeliveryFee: zero, MarketplaceCommission: zero, WalletRedemptionLimit: zero, WalletApplied: zero, Total: amount, PricingPolicyVersion: "pricing-v1", CommercialPolicyVersion: "commercial-v1", ReservationID: uuid.NewString(), PaymentID: uuid.NewString(), PaymentMethod: "RAZORPAY"}
	scope := order.Scope{TenantID: tenant, Country: "IN", CustomerID: sourceCustomer}
	source, _, err := products.Create(scope, "product-rider-create-"+uuid.NewString(), snapshot, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, next := range []order.Status{order.StatusAccepted, order.StatusPacking, order.StatusReadyForHandover} {
		source, _, err = products.Transition(scope, "product-ready-"+uuid.NewString(), source.ID, source.Revision, next, "VENDOR", "Prepared the paid customer order")
		if err != nil {
			t.Fatal(err)
		}
	}
	bridge, err := New(products, &foodStub{}, func(context.Context, string, string, string) (string, error) { return sourceVendor, nil })
	if err != nil {
		t.Fatal(err)
	}
	tasks, _ := fulfillment.NewPostgresService(pool, clock)
	tasks.SetDispatchAuthority(bridge)
	tasks.SetMediaValidator(fixtureMediaAuthority{})
	if _, err = pool.Exec(ctx, `INSERT INTO fulfillment.policies (tenant_id,country,version,offer_ttl_seconds,location_ttl_seconds,chat_after_delivery_seconds,settlement_cooling_seconds,commission_basis_points,tax_basis_points,updated_at) VALUES ($1,'IN','delivery-test-v1',300,120,3600,0,500,500,$2)`, tenant, now); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO fulfillment.rider_profiles (id,tenant_id,country,rider_identity_id,revision,status,full_name,phone_masked,vehicle_type,vehicle_number,bank_reference,bank_status,zones,max_concurrent,documents,created_at,updated_at) VALUES ($1,$2,'IN',$3,1,'APPROVED','Verified Fixture Rider','****1234','BIKE','TN01AB1234','bankref_fixture_only','VERIFIED',ARRAY['600001'],2,'[]',$4,$4)`, uuid.NewString(), tenant, rider, now); err != nil {
		t.Fatal(err)
	}
	riderActor := fulfillment.Actor{TenantID: tenant, Country: "IN", Subject: rider, Roles: []string{"RIDER"}}
	dispatch := fulfillment.Actor{TenantID: tenant, Country: "IN", Subject: operator, Roles: []string{"DISPATCH"}, MFAVerified: true}
	if _, _, err = tasks.StartDuty(riderActor, "product-rider-duty-"+uuid.NewString(), "600001"); err != nil {
		t.Fatal(err)
	}
	seed := fulfillment.TaskSeed{ID: uuid.NewString(), OrderID: source.ID, OrderType: "PRODUCT", RegionID: "CHENNAI", TerritoryID: uuid.NewString(), ZoneID: "600001", Pickup: fulfillment.Stop{Label: "Vendor", AddressToken: "opaque-pickup", Point: fulfillment.Point{Latitude: 13.08, Longitude: 80.27}}, Dropoff: fulfillment.Stop{Label: "Customer", AddressToken: "opaque-dropoff", Point: fulfillment.Point{Latitude: 13.09, Longitude: 80.28}}, DistanceMeters: 1200, Earning: fulfillment.Money{Currency: "INR", AmountMinor: 500}, DeliveryOTP: "123456", CustomerID: sourceCustomer, CounterpartyID: sourceVendor}
	task, err := tasks.SeedTask(dispatch, seed)
	if err != nil {
		t.Fatal(err)
	}
	task, _, err = tasks.OfferTask(dispatch, "product-rider-offer-"+uuid.NewString(), task.ID, task.Revision)
	if err != nil {
		t.Fatal(err)
	}
	task, _, err = tasks.AcceptOffer(riderActor, "product-rider-accept-"+uuid.NewString(), task.ID, task.Revision)
	if err != nil {
		t.Fatal(err)
	}
	task, _, err = tasks.MarkPickedUp(riderActor, "product-rider-pickup-"+uuid.NewString(), task.ID, task.Revision)
	if err != nil {
		t.Fatal(err)
	}
	photo := uuid.NewString()
	integrationfixture.ReadyDeliveryPhoto(t, ctx, pool, riderActor.TenantID, riderActor.Country, riderActor.Subject, task.ID, photo, clock())
	task, _, err = tasks.CompleteDelivery(riderActor, "product-rider-complete-"+uuid.NewString(), task.ID, task.Revision, fulfillment.CompletionRequest{OTP: "123456", BlurredPhotoAssetID: photo})
	if err != nil {
		t.Fatal(err)
	}
	restarted, _ := fulfillment.NewPostgresService(pool, clock)
	if count, err := restarted.ProcessDeliveryEvents(ctx, bridge, 100); err != nil || count != 3 {
		t.Fatalf("sync count=%d err=%v", count, err)
	}
	delivered, err := products.Get(scope, source.ID)
	if err != nil || delivered.Status != order.StatusDeliveredPendingConfirmation || delivered.Proof == nil || delivered.Proof.PhotoAssetID != photo {
		t.Fatalf("customer delivery: %+v %v", delivered, err)
	}
	revision, timeline := delivered.Revision, len(delivered.Timeline)
	// Simulate a crash after applying source changes but before acknowledging events.
	if _, err = pool.Exec(ctx, `UPDATE fulfillment.delivery_sync_outbox SET completed_at=NULL WHERE task_id=$1`, task.ID); err != nil {
		t.Fatal(err)
	}
	if count, err := restarted.ProcessDeliveryEvents(ctx, bridge, 100); err != nil || count != 3 {
		t.Fatalf("crash replay count=%d err=%v", count, err)
	}
	replayed, err := products.Get(scope, source.ID)
	if err != nil || replayed.Revision != revision || len(replayed.Timeline) != timeline {
		t.Fatalf("duplicate source changes: %+v %v", replayed, err)
	}
	ledger, err := tasks.Ledger(riderActor, rider)
	if err != nil || len(ledger) != 1 {
		t.Fatalf("duplicate settlement: %+v %v", ledger, err)
	}
}
