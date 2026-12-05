//go:build integration

package deliverysync

import (
	"context"
	"errors"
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
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

type mixedShipmentMedia struct {
	ready map[string]string
	owner map[string]string
}

func (authority mixedShipmentMedia) Validate(_ context.Context, _, _, owner, id string, purpose media.Purpose, resource ...string) error {
	if purpose != media.PurposeDeliveryPhoto || len(resource) != 1 || authority.ready[id] != resource[0] || authority.owner[id] != owner {
		return media.ErrConflict
	}
	return nil
}

// This suite uses actual order, payment, fulfillment and outbox authorities. Only
// the private scanner is synthetic, and it still checks exact task/rider binding.
func TestPostgresMixedShipmentsDeliverCashAndRecoverExactlyOnce(t *testing.T) {
	databaseURL := os.Getenv("SHIPMENT_DELIVERY_DATABASE_TEST_URL")
	if databaseURL == "" {
		t.Skip("SHIPMENT_DELIVERY_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	catalogue, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrations.NewRunner(conn.Conn())
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Up(ctx, catalogue, "all"); err != nil {
		t.Fatal(err)
	}
	conn.Release()
	now := time.Now().UTC().Truncate(time.Microsecond)
	clock := func() time.Time { return now }
	tenant, customer, operator := uuid.NewString(), uuid.NewString(), uuid.NewString()
	vendors := []string{uuid.NewString(), uuid.NewString()}
	riders := []string{uuid.NewString(), uuid.NewString()}
	customerScope := order.Scope{TenantID: tenant, Country: "IN", CustomerID: customer}
	payScope := payment.Scope{TenantID: tenant, Country: "IN", CustomerID: customer}
	payments, _ := payment.NewPostgresService(pool, clock, nil, nil)
	pay, _, err := payments.Create(payScope, "mixed-cod-payment-"+uuid.NewString(), "mixedfixture-"+uuid.NewString(), payment.MethodCOD, payment.Money{AmountMinor: 3000, Currency: "INR"})
	if err != nil {
		t.Fatal(err)
	}
	money := func(amount int64) order.Money { return order.Money{AmountMinor: amount, Currency: "INR"} }
	lines := []order.LineSnapshot{}
	for index, vendor := range vendors {
		amount := money(int64(index+1) * 1000)
		lines = append(lines, order.LineSnapshot{VariantID: uuid.NewString(), ItemID: uuid.NewString(), ItemName: "Owned merchant item", VariantName: "Standard", Quantity: 1, UnitPrice: amount, LineTotal: amount, VendorID: vendor, VendorTier: "STANDARD", CommercialRuleSource: "PLAN_DEFAULT"})
	}
	snapshot := order.CheckoutSnapshot{CheckoutReference: pay.OrderReference, CartRevision: 1, Lines: lines, Address: order.AddressSnapshot{AddressID: uuid.NewString(), Label: "Home", PostalCode: "600001", Locality: "Chennai"}, Delivery: order.DeliverySnapshot{SlotID: uuid.NewString(), WindowStart: now, WindowEnd: now.Add(time.Hour), Fee: money(0)}, Subtotal: money(3000), Discount: money(0), Tax: money(0), Fees: money(0), ProductTax: money(0), ProductTaxTreatment: "INCLUSIVE", PlatformFee: money(0), PlatformFeeTax: money(0), DeliveryFee: money(0), MarketplaceCommission: money(0), WalletRedemptionLimit: money(0), WalletApplied: money(0), Total: money(3000), PricingPolicyVersion: "mixed-pricing-v1", CommercialPolicyVersion: "mixed-commercial-v1", ReservationID: uuid.NewString(), PaymentID: pay.ID, PaymentMethod: "COD"}
	products, _ := order.NewPostgresService(pool, clock)
	source, _, err := products.Create(customerScope, "mixed-order-create-"+uuid.NewString(), snapshot, true)
	if err != nil || len(source.Shipments) != 2 {
		t.Fatalf("mixed order creation: %+v %v", source, err)
	}
	for _, initial := range source.Shipments {
		shipment := initial
		for _, status := range []order.Status{order.StatusAccepted, order.StatusPacking, order.StatusReadyForHandover} {
			source, _, err = products.TransitionShipment(customerScope, "mixed-merchant-step-"+uuid.NewString(), source.ID, shipment.ID, shipment.Revision, status, "VENDOR", "Merchant prepared this shipment")
			if err != nil {
				t.Fatal(err)
			}
			shipment, err = products.GetShipment(customerScope, source.ID, shipment.ID)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	bridge, _ := New(products, &foodStub{}, func(context.Context, string, string, string) (string, error) { return "", nil })
	bridge.SetCODAuthority(payments)
	tasks, _ := fulfillment.NewPostgresService(pool, clock)
	tasks.SetDispatchAuthority(bridge)
	mediaAuthority := mixedShipmentMedia{ready: map[string]string{}, owner: map[string]string{}}
	tasks.SetMediaValidator(mediaAuthority)
	if _, err := pool.Exec(ctx, `INSERT INTO fulfillment.policies(tenant_id,country,version,offer_ttl_seconds,location_ttl_seconds,chat_after_delivery_seconds,settlement_cooling_seconds,commission_basis_points,tax_basis_points,updated_at) VALUES($1,'IN','mixed-delivery-v1',300,120,3600,0,500,500,$2)`, tenant, now); err != nil {
		t.Fatal(err)
	}
	riderActors := []fulfillment.Actor{}
	for _, rider := range riders {
		if _, err := pool.Exec(ctx, `INSERT INTO fulfillment.rider_profiles(id,tenant_id,country,rider_identity_id,revision,status,full_name,phone_masked,vehicle_type,vehicle_number,bank_reference,bank_status,zones,max_concurrent,documents,created_at,updated_at) VALUES($1,$2,'IN',$3,1,'APPROVED','Mixed Fixture Rider','****1234','BIKE','TN01AB1234','bankref_mixed_fixture','VERIFIED',ARRAY['600001'],2,'[]',$4,$4)`, uuid.NewString(), tenant, rider, now); err != nil {
			t.Fatal(err)
		}
		actor := fulfillment.Actor{TenantID: tenant, Country: "IN", Subject: rider, Roles: []string{"RIDER"}}
		riderActors = append(riderActors, actor)
		if _, _, err := tasks.StartDuty(actor, "mixed-rider-duty-"+uuid.NewString(), "600001"); err != nil {
			t.Fatal(err)
		}
	}
	dispatch := fulfillment.Actor{TenantID: tenant, Country: "IN", Subject: operator, Roles: []string{"DISPATCH"}, MFAVerified: true}
	buyer := fulfillment.Actor{TenantID: tenant, Country: "IN", Subject: customer, Roles: []string{"CUSTOMER"}}
	deliveredTasks := []fulfillment.DeliveryTask{}
	photos := []string{}
	var firstCollected int64
	for index, shipment := range source.Shipments {
		cash := fulfillment.Money{AmountMinor: shipment.AmountDue.AmountMinor, Currency: shipment.AmountDue.Currency}
		seed := fulfillment.TaskSeed{ID: uuid.NewString(), OrderID: source.ID, ShipmentID: shipment.ID, CODAmount: &cash, OrderType: "PRODUCT", RegionID: "CHENNAI", TerritoryID: uuid.NewString(), ZoneID: "600001", Pickup: fulfillment.Stop{Label: "This merchant", AddressToken: "opaque-pickup-" + uuid.NewString(), Point: fulfillment.Point{Latitude: 13.08, Longitude: 80.27}}, Dropoff: fulfillment.Stop{Label: "Protected customer", AddressToken: "opaque-dropoff-" + uuid.NewString(), Point: fulfillment.Point{Latitude: 13.09, Longitude: 80.28}}, DistanceMeters: 1200, Earning: fulfillment.Money{AmountMinor: 500, Currency: "INR"}, DeliveryOTP: "123456", CustomerID: customer, CounterpartyID: shipment.VendorID}
		wrong := seed
		wrong.ID = uuid.NewString()
		wrong.CODAmount = &fulfillment.Money{AmountMinor: cash.AmountMinor + 1, Currency: cash.Currency}
		if _, err := tasks.SeedTask(dispatch, wrong); err == nil {
			t.Fatal("dispatch accepted substituted cash amount")
		}
		task, err := tasks.SeedTask(dispatch, seed)
		if err != nil {
			t.Fatal(err)
		}
		vendor := fulfillment.Actor{TenantID: tenant, Country: "IN", Subject: shipment.VendorID, Roles: []string{"VENDOR"}}
		otherVendor := vendor
		for _, id := range vendors {
			if id != vendor.Subject {
				otherVendor.Subject = id
			}
		}
		conversation, err := tasks.ShipmentConversation(vendor, source.ID, shipment.ID)
		if err != nil || conversation.ShipmentID != shipment.ID {
			t.Fatalf("own shipment conversation: %+v %v", conversation, err)
		}
		if _, err := tasks.ShipmentConversation(otherVendor, source.ID, shipment.ID); err == nil {
			t.Fatal("other merchant read shipment conversation")
		}
		if _, err := tasks.TrackShipment(otherVendor, source.ID, shipment.ID); err == nil {
			t.Fatal("other merchant tracked shipment")
		}
		if _, err := tasks.Conversation(buyer, source.ID); err == nil {
			t.Fatal("mixed order exposed aggregate conversation")
		}
		if _, _, err := tasks.SendMessage(vendor, "mixed-chat-message-"+uuid.NewString(), conversation.ID, "Only this shipment's preparation update"); err != nil {
			t.Fatal(err)
		}
		task, _, err = tasks.OfferTask(dispatch, "mixed-offer-"+uuid.NewString(), task.ID, task.Revision)
		if err != nil {
			t.Fatal(err)
		}
		rider := riderActors[index]
		task, _, err = tasks.AcceptOffer(rider, "mixed-accept-"+uuid.NewString(), task.ID, task.Revision)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := tasks.UpdateLocation(rider, "mixed-location-"+uuid.NewString(), fulfillment.LocationUpdate{Sequence: 1, Point: fulfillment.Point{Latitude: 13.0827, Longitude: 80.2707}, AccuracyM: 8, CapturedAt: now}); err != nil {
			t.Fatal(err)
		}
		tracking, err := tasks.TrackShipment(buyer, source.ID, shipment.ID)
		if err != nil || tracking.Location == nil || tracking.ShipmentID != shipment.ID || tracking.RiderID != rider.Subject {
			t.Fatalf("active shipment location: %+v %v", tracking, err)
		}
		task, _, err = tasks.MarkPickedUp(rider, "mixed-pickup-"+uuid.NewString(), task.ID, task.Revision)
		if err != nil {
			t.Fatal(err)
		}
		photo := uuid.NewString()
		photos = append(photos, photo)
		if _, _, err := tasks.CompleteDelivery(rider, "mixed-unpaid-pod-"+uuid.NewString(), task.ID, task.Revision, fulfillment.CompletionRequest{OTP: "123456", BlurredPhotoAssetID: photo}); err == nil {
			t.Fatal("COD delivery completed without cash attestation")
		}
		if _, _, err := tasks.CompleteDelivery(rider, "mixed-unready-pod-"+uuid.NewString(), task.ID, task.Revision, fulfillment.CompletionRequest{OTP: "123456", BlurredPhotoAssetID: photo, CashCollected: true}); !errors.Is(err, media.ErrConflict) {
			t.Fatalf("unready private evidence accepted: %v", err)
		}
		mediaAuthority.ready[photo], mediaAuthority.owner[photo] = task.ID, rider.Subject
		integrationfixture.ReadyDeliveryPhoto(t, ctx, pool, rider.TenantID, rider.Country, rider.Subject, task.ID, photo, now)
		task, _, err = tasks.CompleteDelivery(rider, "mixed-complete-"+uuid.NewString(), task.ID, task.Revision, fulfillment.CompletionRequest{OTP: "123456", BlurredPhotoAssetID: photo, CashCollected: true})
		if err != nil {
			t.Fatal(err)
		}
		deliveredTasks = append(deliveredTasks, task)
		if !task.CashCollected {
			t.Fatal("rider cash receipt not persisted")
		}
		tracking, err = tasks.TrackShipment(buyer, source.ID, shipment.ID)
		if err != nil || tracking.Location != nil {
			t.Fatalf("delivered shipment retained rider location: %+v %v", tracking, err)
		}
		restarted, _ := fulfillment.NewPostgresService(pool, clock)
		if count, err := restarted.ProcessDeliveryEvents(ctx, bridge, 100); err != nil || count != 3 {
			t.Fatalf("mixed source synchronization count=%d err=%v", count, err)
		}
		current, err := products.Get(customerScope, source.ID)
		if err != nil {
			t.Fatal(err)
		}
		part, err := products.GetShipment(customerScope, source.ID, shipment.ID)
		if err != nil || part.Status != order.StatusDeliveredPendingConfirmation || part.Proof == nil || part.Proof.PhotoAssetID != photo {
			t.Fatalf("per-shipment customer proof: %+v %v", part, err)
		}
		paymentValue, err := payments.Get(payScope, pay.ID)
		if err != nil {
			t.Fatal(err)
		}
		firstCollected += cash.AmountMinor
		if paymentValue.CODCollectedAmount == nil || paymentValue.CODCollectedAmount.AmountMinor != firstCollected {
			t.Fatalf("cash collection amount: %+v", paymentValue)
		}
		if index == 0 {
			if current.Status == order.StatusDeliveredPendingConfirmation || current.Status == order.StatusCompleted {
				t.Fatal("one merchant POD delivered complete order")
			}
			sibling, err := products.GetShipment(customerScope, source.ID, source.Shipments[1].ID)
			if err != nil || sibling.Status != order.StatusReadyForHandover || sibling.Proof != nil {
				t.Fatalf("sibling changed with first shipment: %+v %v", sibling, err)
			}
			if paymentValue.Status != payment.StatusAuthorisationPending {
				t.Fatalf("one cash receipt captured full payment: %+v", paymentValue)
			}
		} else if current.Status != order.StatusDeliveredPendingConfirmation || paymentValue.Status != payment.StatusCaptured {
			t.Fatalf("all shipments not reflected: order=%s payment=%s", current.Status, paymentValue.Status)
		}
	}
	final, err := products.Get(customerScope, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	revision, timeline := final.Revision, len(final.Timeline)
	shipmentRevisions := map[string]int64{}
	for _, shipment := range final.Shipments {
		shipmentRevisions[shipment.ID] = shipment.Revision
	}
	ids := []string{deliveredTasks[0].ID, deliveredTasks[1].ID}
	if _, err := pool.Exec(ctx, `UPDATE fulfillment.delivery_sync_outbox SET completed_at=NULL WHERE task_id=ANY($1::uuid[])`, ids); err != nil {
		t.Fatal(err)
	}
	replayWorker, _ := fulfillment.NewPostgresService(pool, clock)
	if count, err := replayWorker.ProcessDeliveryEvents(ctx, bridge, 100); err != nil || count != 6 {
		t.Fatalf("crash replay count=%d err=%v", count, err)
	}
	replayed, err := products.Get(customerScope, source.ID)
	if err != nil || replayed.Revision != revision || len(replayed.Timeline) != timeline {
		t.Fatalf("duplicate aggregate changes after replay: %+v %v", replayed, err)
	}
	for index, shipment := range replayed.Shipments {
		if shipment.Revision != shipmentRevisions[shipment.ID] || shipment.Proof == nil || shipment.Proof.PhotoAssetID != photos[index] {
			t.Fatalf("duplicate or cross-shipment proof after replay: %+v", shipment)
		}
	}
	for _, rider := range riderActors {
		ledger, err := tasks.Ledger(rider, rider.Subject)
		if err != nil || len(ledger) != 1 {
			t.Fatalf("duplicate rider earnings after replay: %+v %v", ledger, err)
		}
	}
	paymentValue, err := payments.Get(payScope, pay.ID)
	if err != nil || paymentValue.CODCollectedAmount == nil || paymentValue.CODCollectedAmount.AmountMinor != 3000 || paymentValue.Amount.AmountMinor != 3000 {
		t.Fatalf("duplicate cash after replay: %+v %v", paymentValue, err)
	}
	var collectedAllocations int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM payment.cod_allocations WHERE payment_id=$1 AND status='COLLECTED'`, pay.ID).Scan(&collectedAllocations); err != nil || collectedAllocations != 2 {
		t.Fatalf("cash allocations=%d err=%v", collectedAllocations, err)
	}
}
