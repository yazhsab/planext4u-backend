//go:build integration

package checkout

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/deliverysync"
	"github.com/yazhsab/planext4u-backend/internal/food"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

type qcommercePODSource struct {
	tenant, owner, asset, task string
	ready                      bool
}
type qcommerceOfferSink struct {
	ids      []string
	accepted map[string]bool
	loseACK  bool
}

func (s *qcommerceOfferSink) SendQCommerceOffer(_ context.Context, n fulfillment.QCommerceOfferNotification) error {
	s.ids = append(s.ids, n.ID)
	s.accepted[n.ID] = true
	if s.loseACK {
		s.loseACK = false
		return errors.New("synthetic lost downstream ACK")
	}
	return nil
}

func (s *qcommercePODSource) Validate(_ context.Context, tenant, country, owner, asset string, purpose media.Purpose, resource ...string) error {
	if !s.ready || tenant != s.tenant || country != "IN" || owner != s.owner || asset != s.asset || purpose != media.PurposeDeliveryPhoto || len(resource) != 1 || resource[0] != s.task {
		return media.ErrConflict
	}
	return nil
}

func TestPostgresQcommerceOrderDispatchUsesDedicatedAvailableRidersAndActualCOD(t *testing.T) {
	raw := os.Getenv("QCOMMERCE_DELIVERY_DATABASE_TEST_URL")
	if raw == "" {
		t.Skip("QCOMMERCE_DELIVERY_DATABASE_TEST_URL is not set")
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
	qops, facility, _ := installQcommerceFixture(t, ctx, f)
	quote, _, e := f.service.Quote(ctx, f.scope, "qcommerce-delivery-quote", QuoteRequest{CartRevision: 1, AddressID: f.quote.Address.ID, DeliverySlot: f.quote.Delivery.ID, WalletPoints: 400, FulfillmentMode: FulfillmentQCommerce})
	if e != nil {
		t.Fatal(e)
	}
	placed, _, e := f.service.Place(ctx, f.scope, f.key, quote.ID, payment.MethodCOD)
	if e != nil {
		t.Fatal(e)
	}
	current := placed.Order
	for _, status := range []order.Status{order.StatusAccepted, order.StatusPacking, order.StatusReadyForHandover} {
		current, _, e = f.orders.Transition(orderScope(f.scope), "qcommerce-vendor-"+string(status), current.ID, current.Revision, status, "VENDOR", "Actual facility packing stage confirmed")
		if e != nil {
			t.Fatal(e)
		}
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := pool.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	exec(`INSERT INTO fulfillment.policies(tenant_id,country,version,offer_ttl_seconds,location_ttl_seconds,chat_after_delivery_seconds,settlement_cooling_seconds,commission_basis_points,tax_basis_points,updated_at) VALUES($1,'IN','explicit-delivery-fixture-v1',300,120,7200,0,500,500,$2)`, f.scope.TenantID, f.clock())
	// Dispatch regions/territories are real operational authority. A facility
	// UUID is never substituted for a missing territorial assignment.
	territory := uuid.NewString()
	exec(`INSERT INTO fulfillment.territories(id,tenant_id,country,region_id,franchise_identity_id,name,center_latitude,center_longitude,radius_km,postal_codes) VALUES($1,$2,'IN','CITY_OPERATIONS',$3,'Approved operational territory',0,0,5,ARRAY['600001'])`, territory, f.scope.TenantID, uuid.NewString())
	meals, _ := food.NewPostgresService(pool, f.payments, f.points, f.clock)
	bridge, _ := deliverysync.New(f.orders, meals, func(context.Context, string, string, string) (string, error) { return "", food.ErrNotFound })
	bridge.SetCODAuthority(f.payments)
	bridge.SetQCommerceAuthority(qops)
	dispatch := fulfillment.Actor{TenantID: f.scope.TenantID, Country: "IN", Subject: uuid.NewString(), Roles: []string{"DISPATCH"}, MFAVerified: true}
	if _, e = bridge.BuildQCommerceSeed(ctx, dispatch, f.scope.CustomerID, current.ID, "", fulfillment.Money{AmountMinor: 5000, Currency: "INR"}, "123456"); !errors.Is(e, fulfillment.ErrSourceUnavailable) {
		t.Fatalf("missing source setup invented territory: %v", e)
	}
	bridge.SetQCommerceSourceReader(pool)
	seed, e := bridge.BuildQCommerceSeed(ctx, dispatch, f.scope.CustomerID, current.ID, "", fulfillment.Money{AmountMinor: 5000, Currency: "INR"}, "123456")
	if e != nil {
		t.Fatal(e)
	}
	if seed.FacilityID != facility || seed.TerritoryID != territory || seed.RegionID != "CITY_OPERATIONS" || seed.Pickup.Point.Longitude != 0.001 || seed.Dropoff.Point.Longitude != 0.003 {
		t.Fatalf("invented dispatch geometry %#v", seed)
	}
	cfg, e := pgxpool.ParseConfig(raw)
	if e != nil {
		t.Fatal(e)
	}
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, e := c.Exec(ctx, "SET ROLE planext4u_fulfillment_runtime")
		return e
	}
	restricted, e := pgxpool.NewWithConfig(ctx, cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer restricted.Close()
	tasks, _ := fulfillment.NewPostgresService(restricted, f.clock)
	tasks.SetDispatchAuthority(bridge)
	wrong := seed
	wrong.ID = uuid.NewString()
	wrong.Pickup.Point.Longitude += 0.01
	if _, e = tasks.SeedTask(dispatch, wrong); e == nil {
		t.Fatal("client-substituted pickup accepted")
	}
	wrong = seed
	wrong.ID = uuid.NewString()
	wrong.FacilityID = ""
	if _, e = tasks.SeedTask(dispatch, wrong); e == nil {
		t.Fatal("missing facility bypassed source authorization")
	}
	task, e := tasks.SeedTask(dispatch, seed)
	if e != nil {
		t.Fatal(e)
	}
	if task.FacilityID != facility {
		t.Fatal("facility binding missing")
	}
	if replay, e := tasks.SeedTask(dispatch, seed); e != nil || replay.ID != task.ID {
		t.Fatalf("dispatch seed replay: %v", e)
	}
	if _, _, e = tasks.OfferTask(dispatch, "qcommerce-no-active-rider-offer", task.ID, task.Revision); !errors.Is(e, fulfillment.ErrSourceUnavailable) {
		t.Fatalf("off-duty audience published: %v", e)
	}
	riderID := quote.QCommerceRoute.Facility.RiderIDs[0]
	rider := fulfillment.Actor{TenantID: f.scope.TenantID, Country: "IN", Subject: riderID, Roles: []string{"RIDER"}}
	firstDuty, _, e := tasks.StartDuty(rider, "qcommerce-rider-duty", "600001")
	if e != nil {
		t.Fatal(e)
	}
	if _, _, e = tasks.OfferTask(dispatch, "qcommerce-stale-location-offer", task.ID, task.Revision); !errors.Is(e, fulfillment.ErrSourceUnavailable) {
		t.Fatalf("unlocated rider audience published: %v", e)
	}
	point := fulfillment.LocationUpdate{Sequence: 1, Point: seed.Pickup.Point, AccuracyM: 8, CapturedAt: f.clock()}
	if _, _, e = tasks.UpdateLocationForDuty(rider, "qcommerce-rider-location", firstDuty.ID, point); e != nil {
		t.Fatal(e)
	}
	if _, _, e = tasks.EndDuty(rider, "qcommerce-rider-old-duty-end", firstDuty.Revision); e != nil {
		t.Fatal(e)
	}
	currentDuty, _, e := tasks.StartDuty(rider, "qcommerce-rider-replacement-duty", "600001")
	if e != nil || currentDuty.ID == firstDuty.ID {
		t.Fatalf("replacement rider duty: %+v %v", currentDuty, e)
	}
	if _, _, e = tasks.OfferTask(dispatch, "qcommerce-old-duty-location-offer", task.ID, task.Revision); !errors.Is(e, fulfillment.ErrSourceUnavailable) {
		t.Fatalf("a retained point from the prior duty entered the dedicated audience: %v", e)
	}
	point.Sequence = 2
	if _, _, e = tasks.UpdateLocationForDuty(rider, "qcommerce-rider-current-location", currentDuty.ID, point); e != nil {
		t.Fatal(e)
	}
	outsiderID := uuid.NewString()
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,$3)`, outsiderID, f.scope.TenantID, f.clock())
	exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at) VALUES($1,'RIDER',$2)`, outsiderID, f.clock())
	exec(`INSERT INTO fulfillment.rider_profiles(id,tenant_id,country,rider_identity_id,revision,status,full_name,phone_masked,vehicle_type,vehicle_number,bank_reference,bank_status,zones,max_concurrent,documents,created_at,updated_at) VALUES($1,$2,'IN',$3,1,'APPROVED','Other rider','***5678','BIKE','SYNTHETIC','other-synthetic-bank','VERIFIED',ARRAY['600001'],2,'[]',$4,$4)`, uuid.NewString(), f.scope.TenantID, outsiderID, f.clock())
	outsider := rider
	outsider.Subject = outsiderID
	if _, _, e = tasks.StartDuty(outsider, "qcommerce-other-rider-duty", "600001"); e != nil {
		t.Fatal(e)
	}
	if _, _, e = tasks.UpdateLocation(outsider, "qcommerce-other-rider-location", fulfillment.LocationUpdate{Sequence: 1, Point: seed.Pickup.Point, AccuracyM: 8, CapturedAt: f.clock()}); e != nil {
		t.Fatal(e)
	}
	task, _, e = tasks.OfferTask(dispatch, "qcommerce-publish-real-audience", task.ID, task.Revision)
	if e != nil {
		t.Fatal(e)
	}
	offers, e := tasks.Offers(outsider)
	if e != nil || len(offers) != 0 {
		t.Fatalf("non-dedicated rider saw offer: %d %v", len(offers), e)
	}
	if _, _, e = tasks.AcceptOffer(outsider, "qcommerce-reject-other-rider", task.ID, task.Revision); e == nil {
		t.Fatal("non-dedicated rider accepted")
	}
	offers, e = tasks.Offers(rider)
	if e != nil || len(offers) != 1 || offers[0].FacilityID != facility {
		t.Fatalf("dedicated offers %d %v", len(offers), e)
	}
	var notifications int
	if e = pool.QueryRow(ctx, `SELECT count(*) FROM fulfillment.qcommerce_offer_notifications WHERE task_id=$1 AND rider_id=$2`, task.ID, riderID).Scan(&notifications); e != nil || notifications != 1 {
		t.Fatalf("durable dedicated audience %d %v", notifications, e)
	}
	if _, e = tasks.ProcessQCommerceOfferNotifications(ctx, nil, 10); !errors.Is(e, fulfillment.ErrSourceUnavailable) {
		t.Fatalf("missing channel falsely acknowledged notification: %v", e)
	}
	sink := &qcommerceOfferSink{accepted: map[string]bool{}, loseACK: true}
	if n, e := tasks.ProcessQCommerceOfferNotifications(ctx, sink, 10); e == nil || n != 0 {
		t.Fatalf("lost ACK not retained: %d %v", n, e)
	}
	f.advance(3 * time.Second)
	notificationRestart, _ := fulfillment.NewPostgresService(restricted, f.clock)
	notificationRestart.SetDispatchAuthority(bridge)
	if n, e := notificationRestart.ProcessQCommerceOfferNotifications(ctx, sink, 10); e != nil || n != 1 || len(sink.ids) != 2 || sink.ids[0] != sink.ids[1] || len(sink.accepted) != 1 {
		t.Fatalf("notification restart duplicated audience: %d %v %+v", n, e, sink.ids)
	}
	task, _, e = tasks.AcceptOffer(rider, "qcommerce-accept-dedicated-rider", task.ID, task.Revision)
	if e != nil {
		t.Fatal(e)
	}
	observed, e := f.orders.Get(orderScope(f.scope), current.ID)
	if e != nil || observed.Status != order.StatusReadyForHandover {
		t.Fatalf("source already synchronized, race not exercised: %s %v", observed.Status, e)
	}
	if _, _, e = f.orders.Transition(orderScope(f.scope), "qcommerce-cancel-after-actual-assignment", current.ID, observed.Revision, order.StatusCancelRequested, "CUSTOMER", "Customer cancellation race"); !errors.Is(e, order.ErrInvalidTransition) {
		t.Fatalf("cancelled actual assignment before source event synchronization: %v", e)
	}
	var heldStock int
	if e = pool.QueryRow(ctx, `SELECT available_quantity FROM inventory.facility_stock WHERE facility_id=$1`, facility).Scan(&heldStock); e != nil || heldStock != 8 {
		t.Fatalf("assignment cancellation restored physical stock: %d %v", heldStock, e)
	}
	if _, e = tasks.ProcessDeliveryEvents(ctx, bridge, 100); e != nil {
		t.Fatal(e)
	}
	task, _, e = tasks.MarkPickedUp(rider, "qcommerce-real-pickup", task.ID, task.Revision)
	if e != nil {
		t.Fatal(e)
	}
	proof := &qcommercePODSource{tenant: f.scope.TenantID, owner: riderID, asset: uuid.NewString(), task: task.ID}
	tasks.SetMediaValidator(proof)
	if _, _, e = tasks.CompleteDelivery(rider, "qcommerce-unready-private-pod", task.ID, task.Revision, fulfillment.CompletionRequest{OTP: "123456", BlurredPhotoAssetID: proof.asset, CashCollected: true}); !errors.Is(e, media.ErrConflict) {
		t.Fatalf("unready POD accepted: %v", e)
	}
	proof.ready = true
	integrationfixture.ReadyDeliveryPhoto(t, ctx, pool, rider.TenantID, rider.Country, rider.Subject, task.ID, proof.asset, f.clock())
	task, _, e = tasks.CompleteDelivery(rider, "qcommerce-real-completion", task.ID, task.Revision, fulfillment.CompletionRequest{OTP: "123456", BlurredPhotoAssetID: proof.asset, CashCollected: true})
	if e != nil {
		t.Fatal(e)
	}
	restarted, _ := fulfillment.NewPostgresService(restricted, f.clock)
	restarted.SetDispatchAuthority(bridge)
	if n, e := restarted.ProcessDeliveryEvents(ctx, bridge, 100); e != nil || n != 2 {
		t.Fatalf("delivery replay n=%d %v", n, e)
	}
	current, e = f.orders.Get(orderScope(f.scope), current.ID)
	if e != nil || current.Status != order.StatusDeliveredPendingConfirmation || current.Proof == nil || current.Proof.PhotoAssetID != proof.asset {
		t.Fatalf("source delivery %#v %v", current, e)
	}
	current, _, e = f.orders.Transition(orderScope(f.scope), "qcommerce-customer-confirmed", current.ID, current.Revision, order.StatusCompleted, "CUSTOMER", "")
	if e != nil {
		t.Fatal(e)
	}
	paid, e := f.payments.Get(paymentScope(f.scope), current.Snapshot.PaymentID)
	if e != nil || paid.Status != payment.StatusCaptured {
		t.Fatalf("actual scoped COD receipt %#v %v", paid, e)
	}
	if n, e := restarted.ProcessDeliveryEvents(ctx, bridge, 100); e != nil || n != 0 {
		t.Fatalf("delivery effects repeated n=%d %v", n, e)
	}
}
