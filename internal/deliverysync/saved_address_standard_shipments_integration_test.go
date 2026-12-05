//go:build integration

package deliverysync

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/order"
)

type retainedShipment struct {
	ID      string `json:"shipment_id"`
	Vendor  string `json:"vendor_id"`
	Photo   string `json:"photo_id"`
	EventID string `json:"delivery_event_id"`
}

type retainedProduct struct {
	ID        string             `json:"order_id"`
	Vendor    string             `json:"vendor_id"`
	Photo     string             `json:"photo_id"`
	EventID   string             `json:"delivery_event_id"`
	Points    int64              `json:"wallet_points"`
	Shipments []retainedShipment `json:"shipments"`
}

func TestPostgresSavedAddressStandardProductShipmentsRequireExactOwnerHistory(t *testing.T) {
	const env = "SAVED_ADDRESS_STANDARD_PRODUCT_SHIPMENTS_DATABASE_TEST_URL"
	if dsn := os.Getenv(env); dsn != "" {
		target, err := url.Parse(dsn)
		if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") ||
			!strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("shipment proof requires a disposable local authority database")
		}
	}
	ctx, root := integrationfixture.Database(t, env)
	// The exact 284 predecessor does not include sibling release Ordering18.
	// Exercise both unmodified additive owner files independently of that release.
	for _, owner := range []struct{ signature, up string }{
		{"ordering.saved_address_shipped_product_history(uuid,text,uuid,timestamptz)", "ordering/000019_saved_address_shipped_product_history.up.sql"},
		{"fulfillment.saved_address_delivered_product_shipments_fingerprint(uuid,text,uuid,uuid,jsonb,timestamptz)", "fulfillment/000031_saved_address_delivered_product_shipments.up.sql"},
	} {
		var installed bool
		if err := root.QueryRow(ctx, `SELECT to_regprocedure($1) IS NOT NULL`, owner.signature).Scan(&installed); err != nil {
			t.Fatal(err)
		}
		if installed {
			continue
		}
		statement, err := os.ReadFile("../../migrations/" + owner.up)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := root.Exec(ctx, string(statement)); err != nil {
			t.Fatalf("install %s: %v", owner.up, err)
		}
	}
	orders := integrationfixture.RuntimePool(t, ctx, root, "planext4u_ordering_runtime")
	riders := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_runtime")
	commerce := integrationfixture.RuntimePool(t, ctx, root, "planext4u_commerce_owner")
	now := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond).Add(789 * time.Nanosecond)
	clock := func() time.Time { return now }
	advance := func() { now = now.Add(time.Second) }
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	tenant, buyer, rider, zone := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	scope := order.Scope{TenantID: tenant, Country: "IN", CustomerID: buyer}
	exec(`INSERT INTO fulfillment.policies(tenant_id,country,version,offer_ttl_seconds,location_ttl_seconds,
		chat_after_delivery_seconds,settlement_cooling_seconds,commission_basis_points,tax_basis_points,updated_at)
		VALUES($1,'IN','synthetic-standard-product',60,60,60,0,0,0,$2)`, tenant, now)
	exec(`INSERT INTO fulfillment.rider_profiles(id,tenant_id,country,rider_identity_id,revision,status,full_name,phone_masked,
		vehicle_type,vehicle_number,bank_reference,bank_status,zones,max_concurrent,documents,created_at,updated_at)
		VALUES(gen_random_uuid(),$1,'IN',$2,1,'APPROVED','Synthetic rider','****0001','BIKE','SYNTHETIC',
		'synthetic-bank','VERIFIED',ARRAY['600001'],2,'[]',$3,$3)`, tenant, rider, now)
	product, err := order.NewPostgresService(orders, clock)
	if err != nil {
		t.Fatal(err)
	}
	bridge, err := New(product, &foodStub{}, func(context.Context, string, string, string) (string, error) { return "", nil })
	if err != nil {
		t.Fatal(err)
	}
	delivery, err := fulfillment.NewPostgresService(riders, clock)
	if err != nil {
		t.Fatal(err)
	}
	delivery.SetDispatchAuthority(bridge)
	photos := mixedShipmentMedia{ready: map[string]string{}, owner: map[string]string{}}
	delivery.SetMediaValidator(photos)
	riderActor := fulfillment.Actor{TenantID: tenant, Country: "IN", Subject: rider, Roles: []string{"RIDER"}}
	dispatch := fulfillment.Actor{TenantID: tenant, Country: "IN", Subject: uuid.NewString(), Roles: []string{"DISPATCH"}, MFAVerified: true}
	if _, _, err = delivery.StartDuty(riderActor, "synthetic-standard-duty", "600001"); err != nil {
		t.Fatal(err)
	}
	key := func() string { return "proof-" + uuid.NewString() }
	money := func(amount int64) order.Money { return order.Money{AmountMinor: amount, Currency: "INR"} }
	create := func(merchants int, points int64) order.Order {
		t.Helper()
		advance()
		var lines []order.LineSnapshot
		for i := 0; i < merchants; i++ {
			lines = append(lines, order.LineSnapshot{VariantID: uuid.NewString(), ItemID: uuid.NewString(), VendorID: uuid.NewString(),
				ItemName: "Synthetic item", VariantName: "Standard", Quantity: 1, UnitPrice: money(1000), LineTotal: money(1000),
				VendorTier: "STANDARD", CommercialRuleSource: "PLAN_DEFAULT", WalletRedemptionBasisPoints: 5000})
		}
		gross := int64(1000 * merchants)
		lines, err = order.AllocateWalletPoints(lines, points, 1, "INCLUSIVE")
		if err != nil {
			t.Fatal(err)
		}
		value, _, err := product.Create(scope, key(), order.CheckoutSnapshot{
			CheckoutReference: "checkout-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16],
			CartRevision:      1, Lines: lines, Address: order.AddressSnapshot{AddressID: uuid.NewString(), Label: "Home", PostalCode: "600001", Locality: "Chennai"},
			Delivery: order.DeliverySnapshot{SlotID: uuid.NewString(), WindowStart: now, WindowEnd: now.Add(time.Hour), Fee: money(0)},
			Subtotal: money(gross), Discount: money(0), Tax: money(0), Fees: money(0), ProductTax: money(0), ProductTaxTreatment: "INCLUSIVE",
			PlatformFee: money(0), PlatformFeeTax: money(0), DeliveryFee: money(0), MarketplaceCommission: money(0), WalletRedemptionLimit: money(gross / 2),
			WalletApplied: money(points), WalletPointValueMinor: 1, WalletAllocationVersion: order.WalletAllocationPerUnit,
			Total: money(gross - points), PricingPolicyVersion: "synthetic-price-v1", CommercialPolicyVersion: "synthetic-commerce-v1",
			ReservationID: uuid.NewString(), PaymentID: uuid.NewString(), PaymentMethod: "RAZORPAY"}, true)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	complete := func(value order.Order, shipmentID, vendor string) string {
		t.Helper()
		for _, status := range []order.Status{order.StatusAccepted, order.StatusPacking, order.StatusReadyForHandover} {
			advance()
			if shipmentID == "" {
				current, err := product.Get(scope, value.ID)
				if err != nil {
					t.Fatal(err)
				}
				_, _, err = product.Transition(scope, key(), value.ID, current.Revision, status, "VENDOR", "Synthetic fulfilment")
				if err != nil {
					t.Fatal(err)
				}
				continue
			}
			current, err := product.GetShipment(scope, value.ID, shipmentID)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err = product.TransitionShipment(scope, key(), value.ID, shipmentID, current.Revision, status, "VENDOR", "Synthetic fulfilment"); err != nil {
				t.Fatal(err)
			}
		}
		id, photo := uuid.NewString(), uuid.NewString()
		advance()
		task, err := delivery.SeedTask(dispatch, fulfillment.TaskSeed{ID: id, OrderID: value.ID, ShipmentID: shipmentID,
			OrderType: "PRODUCT", RegionID: "CHENNAI", TerritoryID: zone, ZoneID: "600001", DistanceMeters: 500,
			Pickup:  fulfillment.Stop{Label: "Synthetic pickup", AddressToken: "pickup_token", Point: fulfillment.Point{Latitude: 13.0827, Longitude: 80.2707}},
			Dropoff: fulfillment.Stop{Label: "Synthetic dropoff", AddressToken: "dropoff_token", Point: fulfillment.Point{Latitude: 13.083, Longitude: 80.271}},
			Earning: fulfillment.Money{AmountMinor: 500, Currency: "INR"}, DeliveryOTP: "123456", CustomerID: buyer, CounterpartyID: vendor})
		if err != nil {
			t.Fatal(err)
		}
		task, _, err = delivery.OfferTask(dispatch, key(), id, task.Revision)
		if err != nil {
			t.Fatal(err)
		}
		advance()
		task, _, err = delivery.AcceptOffer(riderActor, key(), id, task.Revision)
		if err != nil {
			t.Fatal(err)
		}
		advance()
		task, _, err = delivery.MarkPickedUp(riderActor, key(), id, task.Revision)
		if err != nil {
			t.Fatal(err)
		}
		advance()
		photos.ready[photo], photos.owner[photo] = id, rider
		integrationfixture.ReadyDeliveryPhoto(t, ctx, root, tenant, "IN", rider, id, photo, now)
		if _, _, err = delivery.CompleteDelivery(riderActor, key(), id, task.Revision,
			fulfillment.CompletionRequest{OTP: "123456", BlurredPhotoAssetID: photo}); err != nil {
			t.Fatal(err)
		}
		if count, err := delivery.ProcessDeliveryEvents(ctx, bridge, 10); err != nil || count != 3 {
			t.Fatalf("process actual owner outbox: count=%d err=%v", count, err)
		}
		return id
	}
	confirm := func(value order.Order) {
		t.Helper()
		advance()
		current, err := product.Get(scope, value.ID)
		if err != nil || current.Status != order.StatusDeliveredPendingConfirmation {
			t.Fatalf("read delivered order: %s %v", current.Status, err)
		}
		if _, _, err := product.Transition(scope, key(), value.ID, current.Revision, order.StatusCompleted, "CUSTOMER", "Synthetic receipt confirmation"); err != nil {
			t.Fatal(err)
		}
	}
	const readOrdering = `SELECT ordering.saved_address_shipped_product_history($1,$2,$3,$4)`
	const readFulfillment = `SELECT fulfillment.saved_address_delivered_product_shipments_fingerprint($1,$2,$3,$4,$5,$6)`
	cutoff := time.Now().UTC()
	read := func() []byte {
		t.Helper()
		var raw []byte
		if err := commerce.QueryRow(ctx, readOrdering, tenant, "IN", buyer, cutoff).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	singleton := create(1, 0)
	complete(singleton, "", singleton.Snapshot.Lines[0].VendorID)
	confirm(singleton)
	multi := create(2, 400)
	if len(multi.Shipments) != 2 {
		t.Fatal("checkout fixture must create two merchant shipments")
	}
	firstTask := complete(multi, multi.Shipments[0].ID, multi.Shipments[0].VendorID)
	if got := read(); got != nil {
		t.Fatal("an undelivered sibling was treated as complete")
	}
	complete(multi, multi.Shipments[1].ID, multi.Shipments[1].VendorID)
	confirm(multi)
	var cohort []retainedProduct
	if err := json.Unmarshal(read(), &cohort); err != nil || len(cohort) != 2 {
		t.Fatalf("mixed merchant history proof: orders=%d err=%v", len(cohort), err)
	}
	var specs []retainedShipment
	for _, source := range cohort {
		switch source.ID {
		case multi.ID:
			if source.Points != 400 || len(source.Shipments) != 2 {
				t.Fatal("shipped proof omitted a merchant or reviewed points")
			}
			specs = source.Shipments
		case singleton.ID:
			if source.Shipments == nil || len(source.Shipments) != 0 || source.Vendor == "" || source.Photo == "" || source.EventID == "" {
				t.Fatal("singleton proof lost its original authority")
			}
		default:
			t.Fatal("unknown order projected")
		}
	}
	if len(specs) != 2 || specs[0].EventID == specs[1].EventID {
		t.Fatal("each merchant needs its own delivery acknowledgement")
	}
	proof := func(reader interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	}, expected []retainedShipment) string {
		t.Helper()
		payload, err := json.Marshal(expected)
		if err != nil {
			t.Fatal(err)
		}
		var digest *string
		if err := reader.QueryRow(ctx, readFulfillment, tenant, "IN", buyer, multi.ID, payload, cutoff).Scan(&digest); err != nil {
			t.Fatal(err)
		}
		if digest == nil {
			return ""
		}
		return *digest
	}
	fingerprint := proof(commerce, specs)
	if len(fingerprint) != 64 || proof(commerce, []retainedShipment{specs[1], specs[0]}) != fingerprint {
		t.Fatal("exact delivery digest is missing or depends on caller shipment order")
	}
	wrong := append([]retainedShipment(nil), specs...)
	wrong[0].EventID, wrong[1].EventID = wrong[1].EventID, wrong[0].EventID
	if proof(commerce, wrong) != "" || proof(commerce, specs[:1]) != "" {
		t.Fatal("cross-merchant or missing delivery proof was accepted")
	}
	tx, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT 1 FROM fulfillment.delivery_tasks WHERE id=$1 FOR UPDATE`, firstTask); err != nil {
		t.Fatal(err)
	}
	if proof(commerce, specs) != "" {
		t.Fatal("a held delivery task must fail closed")
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if proof(commerce, specs) != fingerprint {
		t.Fatal("retry after releasing the task fence changed the proof")
	}
	t.Run("a repaired replay cannot stand in for a different shipment", func(t *testing.T) {
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		result, err := tx.Exec(ctx, `UPDATE ordering.idempotency_records SET request_fingerprint=repeat('0',64)
			WHERE tenant_id=$1 AND country='IN' AND customer_identity_id=$2 AND idempotency_key=$3`,
			tenant, buyer, "delivery-sync-"+specs[0].EventID+"-OUT_FOR_DELIVERY")
		if err != nil || result.RowsAffected() != 1 {
			t.Fatalf("alter only the synthetic replay: %v", err)
		}
		if _, err = tx.Exec(ctx, `SET LOCAL ROLE planext4u_commerce_owner`); err != nil {
			t.Fatal(err)
		}
		var projection []byte
		if err = tx.QueryRow(ctx, readOrdering, tenant, "IN", buyer, cutoff).Scan(&projection); err != nil || projection != nil {
			t.Fatalf("mismatched shipment replay was accepted: %v", err)
		}
	})
	t.Run("a delivery worker must have acknowledged both shipments", func(t *testing.T) {
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err = tx.Exec(ctx, `UPDATE fulfillment.delivery_sync_outbox SET completed_at=NULL WHERE id=$1`, specs[1].EventID); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `SET LOCAL ROLE planext4u_commerce_owner`); err != nil {
			t.Fatal(err)
		}
		if proof(tx, specs) != "" {
			t.Fatal("an unacknowledged sibling delivery was accepted")
		}
	})
	var unauthorized bool
	if err := root.QueryRow(ctx, `SELECT has_function_privilege('planext4u_admin_runtime',
		'ordering.saved_address_shipped_product_history(uuid,text,uuid,timestamptz)','EXECUTE') OR
		has_function_privilege('planext4u_fulfillment_runtime',
		'fulfillment.saved_address_delivered_product_shipments_fingerprint(uuid,text,uuid,uuid,jsonb,timestamptz)','EXECUTE')`).Scan(&unauthorized); err != nil || unauthorized {
		t.Fatalf("owner read proof should remain inaccessible to runtime roles: %v", err)
	}
}
