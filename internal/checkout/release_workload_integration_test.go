//go:build integration

package checkout

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/deliverysync"
	"github.com/yazhsab/planext4u-backend/internal/food"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/qcommercedispatch"
	"github.com/yazhsab/planext4u-backend/internal/releaseworkload"
)

func TestPostgresReleaseQCommerceDispatchWorkload(t *testing.T) {
	profile, sustained := releaseworkload.Sustained(t)
	orders := 8
	if sustained {
		orders, _ = profile.Plan()
		if profile.Workers != 1 || orders > 40 {
			t.Fatal("sustained dispatch requires one worker and at most 40 unique orders")
		}
	}
	ctx, root := releaseworkload.Database(t)
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	runtime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_runtime")
	orderPool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_ordering_runtime")
	policyService, err := qcommercedispatch.NewService(admin, time.Now, qcommercedispatch.Options{})
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := fulfillment.NewPostgresService(runtime, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	restrictedOrders, err := order.NewPostgresService(orderPool, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	keys := sha256.Sum256([]byte("synthetic-release-dispatch-key"))
	sink := &qCustomerNoticeSink{accepted: map[string]bool{}, ready: true}
	worker, err := qcommercedispatch.NewService(runtime, time.Now, qcommercedispatch.Options{
		Keys: map[string][]byte{"release-load-v1": keys[:]}, CurrentKeyID: "release-load-v1", CustomerSink: sink,
	})
	if err != nil {
		t.Fatal(err)
	}

	// The existing source fixture creates physical stock, a private checkout
	// and a dedicated rider. Each order owns its own geography and inventory.
	type expectedOffer struct {
		scope           releaseworkload.Scope
		order, facility string
		orderScope      order.Scope
		orderRevision   int64
		rider           fulfillment.Actor
	}
	expected := make([]expectedOffer, 0, orders)
	var bridge *deliverysync.Service
	startRider := func(actor fulfillment.Actor) error {
		if _, _, err := tasks.StartDuty(actor, "release-rider-duty", "600001"); err != nil {
			return err
		}
		_, _, err := tasks.UpdateLocation(actor, "release-rider-location", fulfillment.LocationUpdate{
			Sequence: 1, Point: fulfillment.Point{Latitude: 0, Longitude: 0.001}, AccuracyM: 8, CapturedAt: time.Now().UTC(),
		})
		return err
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	for i := range orders {
		f := newPGPlaceFixture(t, root)
		qops, facility, location := installQcommerceFixture(t, ctx, f)
		tenant, rider := f.scope.TenantID, location.RiderIDs[0]
		if i == 0 {
			// These adapters read by the source command's tenant and country.
			// One worker handles all fixtures under the restricted runtime role.
			meals, err := food.NewPostgresService(root, f.payments, f.points, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			bridge, err = deliverysync.New(restrictedOrders, meals, func(context.Context, string, string, string) (string, error) {
				return "", food.ErrNotFound
			})
			if err != nil {
				t.Fatal(err)
			}
			if err = bridge.SetQCommerceAuthority(qops); err != nil {
				t.Fatal(err)
			}
			if err = bridge.SetQCommerceSourceReader(runtime); err != nil {
				t.Fatal(err)
			}
			bridge.SetCODAuthority(f.payments)
			tasks.SetDispatchAuthority(bridge)
			if err = worker.SetRuntime(tasks, bridge); err != nil {
				t.Fatal(err)
			}
			if err = worker.Ready(ctx); err != nil {
				t.Fatal(err)
			}
		}
		exec(`INSERT INTO fulfillment.policies(tenant_id,country,version,offer_ttl_seconds,location_ttl_seconds,chat_after_delivery_seconds,settlement_cooling_seconds,commission_basis_points,tax_basis_points,updated_at)
		VALUES($1,'IN','synthetic-load',300,120,7200,0,500,500,clock_timestamp())`, tenant)
		exec(`INSERT INTO fulfillment.territories(id,tenant_id,country,region_id,franchise_identity_id,name,center_latitude,center_longitude,radius_km,postal_codes)
		VALUES($1,$2,'IN','CITY_OPERATIONS',$3,'Synthetic load territory',0,0,5,ARRAY['600001'])`, uuid.NewString(), tenant, uuid.NewString())
		auth := qcommercedispatch.Authorization{ChangeID: uuid.NewString(), TenantID: tenant, Country: "IN", RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Independent synthetic load fixture earning rule"}
		input, _ := json.Marshal(qcommercedispatch.PolicyInput{Currency: "INR", Enabled: true, BaseEarningMinor: 1000, PerKMMinor: 1000, MaximumEarningMinor: 10000, OTPTTLSeconds: 300})
		if err = policyService.Apply(ctx, auth, qcommercedispatch.SetPolicy, uuid.NewString(), input); err != nil {
			t.Fatal(err)
		}
		f.service.deps.QCommerceAvailability = worker
		quote, _, err := f.service.Quote(ctx, f.scope, "release-dispatch-quote", QuoteRequest{CartRevision: 1, AddressID: f.quote.Address.ID, DeliverySlot: f.quote.Delivery.ID, WalletPoints: 400, FulfillmentMode: FulfillmentQCommerce})
		if err != nil {
			t.Fatal(err)
		}
		placed, _, err := f.service.Place(ctx, f.scope, f.key, quote.ID, payment.MethodCOD)
		if err != nil {
			t.Fatal(err)
		}
		current := placed.Order
		statuses := []order.Status{order.StatusAccepted, order.StatusPacking}
		if !sustained {
			statuses = append(statuses, order.StatusReadyForHandover)
		}
		for _, status := range statuses {
			current, _, err = restrictedOrders.Transition(orderScope(f.scope), "release-dispatch-"+string(status), current.ID, current.Revision, status, "VENDOR", "Synthetic physical hub packing")
			if err != nil {
				t.Fatal(err)
			}
		}
		actor := fulfillment.Actor{TenantID: tenant, Country: "IN", Subject: rider, Roles: []string{"RIDER"}}
		if !sustained {
			if err = startRider(actor); err != nil {
				t.Fatal(err)
			}
		}
		expected = append(expected, expectedOffer{
			scope: releaseworkload.Scope{Tenant: tenant, Country: "IN", Subject: rider, Roles: "RIDER"}, order: current.ID, facility: facility,
			orderScope: orderScope(f.scope), orderRevision: current.Revision, rider: actor,
		})
	}
	handler, err := fulfillment.NewHandler(tasks)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	readOffer := func(ctx context.Context, want expectedOffer) (fulfillment.DeliveryTask, error) {
		var page struct {
			Items []fulfillment.DeliveryTask `json:"items"`
		}
		status, err := releaseworkload.Request(ctx, server, http.MethodGet, "/v1/rider/offers", want.scope, nil, &page)
		if err != nil || status != http.StatusOK || len(page.Items) != 1 {
			return fulfillment.DeliveryTask{}, fmt.Errorf("rider offer HTTP %d, count=%d, %v", status, len(page.Items), err)
		}
		got := page.Items[0]
		if got.OrderID != want.order || got.FacilityID != want.facility {
			return fulfillment.DeliveryTask{}, fmt.Errorf("rider offer crossed original order or facility boundary")
		}
		return got, nil
	}
	seed := func(ctx context.Context) error {
		n, err := worker.ProcessReady(ctx, 1)
		if err != nil || n != 1 {
			return fmt.Errorf("ready worker created %d tasks, expected one: %v", n, err)
		}
		return nil
	}
	if sustained {
		// Schedule one new READY order at a time, then exercise the same owner
		// workers and durable assignment used in normal operation.
		releaseworkload.RunSustained(t, t.Context(), "qcommerce_assignment", profile, 0, func(ctx context.Context, i int) error {
			want := expected[i]
			if err := startRider(want.rider); err != nil {
				return err
			}
			if _, _, err := restrictedOrders.Transition(want.orderScope, "release-dispatch-ready", want.order, want.orderRevision,
				order.StatusReadyForHandover, "VENDOR", "Synthetic physical hub packing"); err != nil {
				return err
			}
			if err := seed(ctx); err != nil {
				return err
			}
			if n, err := worker.ProcessOffers(ctx, 1); err != nil || n != 1 {
				return fmt.Errorf("offer worker created %d offers, expected one: %v", n, err)
			}
			offer, err := readOffer(ctx, want)
			if err != nil {
				return err
			}
			const key = "release-dispatch-accept"
			assigned, replay, err := tasks.AcceptOffer(want.rider, key, offer.ID, offer.Revision)
			if err != nil || replay || assigned.Status != "ASSIGNED" || assigned.AssignedRiderID != want.rider.Subject {
				return fmt.Errorf("dedicated rider assignment failed: status=%s replay=%t %v", assigned.Status, replay, err)
			}
			again, replay, err := tasks.AcceptOffer(want.rider, key, offer.ID, offer.Revision)
			if err != nil || !replay || again.ID != assigned.ID || again.Revision != assigned.Revision {
				return fmt.Errorf("assignment replay changed the receipt: %t %v", replay, err)
			}
			if n, err := tasks.ProcessDeliveryEvents(ctx, bridge, 1); err != nil || n != 1 {
				return fmt.Errorf("assignment did not synchronize to ordering: %d %v", n, err)
			}
			got, err := restrictedOrders.Get(want.orderScope, want.order)
			if err != nil || got.Status != order.StatusAssigned {
				return fmt.Errorf("ordering did not observe assignment: %s %v", got.Status, err)
			}
			return nil
		})
	} else {
		var seeds atomic.Int64
		releaseworkload.Run(t, ctx, "qcommerce_ready_worker", orders, 4, 0, func(ctx context.Context, _ int) error {
			if err := seed(ctx); err != nil {
				return err
			}
			seeds.Add(1)
			return nil
		})
		if seeds.Load() != int64(orders) {
			t.Fatal("dispatch workload did not create every governed task", seeds.Load())
		}
		// The production offer loop is single-worker and drains a bounded page.
		releaseworkload.Run(t, ctx, "qcommerce_offer_batch", 1, 1, 0, func(ctx context.Context, _ int) error {
			n, err := worker.ProcessOffers(ctx, orders)
			if err != nil || n != orders {
				return fmt.Errorf("offered %d of %d eligible tasks: %v", n, orders, err)
			}
			return nil
		})
		releaseworkload.Run(t, ctx, "qcommerce_rider_offers_http", 48, 8, 250*time.Millisecond, func(ctx context.Context, i int) error {
			_, err := readOffer(ctx, expected[i%len(expected)])
			return err
		})
	}
	if n, err := worker.ProcessReady(ctx, orders); err != nil || n != 0 {
		t.Fatalf("ready replay created more tasks: %d %v", n, err)
	}
	var jobs, authorizations, deliveries int
	if err = root.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM ordering.qcommerce_ready_dispatches WHERE state='CREATED'),
		(SELECT count(*) FROM fulfillment.qcommerce_seed_authorizations WHERE task_created_at IS NOT NULL),
		(SELECT count(*) FROM fulfillment.delivery_tasks)`).Scan(&jobs, &authorizations, &deliveries); err != nil {
		t.Fatal(err)
	}
	if jobs != orders || authorizations != orders || deliveries != orders {
		t.Fatalf("dispatch accounting mismatch: jobs=%d authorizations=%d tasks=%d", jobs, authorizations, deliveries)
	}
	if sustained {
		var assignedOrders, assignedTasks, synced, pending int
		if err = root.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM ordering.orders WHERE status='ASSIGNED'),
			(SELECT count(*) FROM fulfillment.delivery_tasks WHERE status='ASSIGNED'),
			(SELECT count(*) FROM fulfillment.delivery_sync_outbox WHERE completed_at IS NOT NULL),
			(SELECT count(*) FROM fulfillment.delivery_sync_outbox WHERE completed_at IS NULL)`).Scan(&assignedOrders, &assignedTasks, &synced, &pending); err != nil {
			t.Fatal(err)
		}
		if assignedOrders != orders || assignedTasks != orders || synced != orders || pending != 0 {
			t.Fatalf("assignment accounting mismatch: orders=%d tasks=%d synced=%d pending=%d", assignedOrders, assignedTasks, synced, pending)
		}
	}
}
