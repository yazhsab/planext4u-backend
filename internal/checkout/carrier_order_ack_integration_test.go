//go:build integration

package checkout

import (
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/carrier"
	"github.com/yazhsab/planext4u-backend/internal/commerce"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

func TestPostgresCarrierDeliveryAcknowledgmentCommitsExactOrderAndWitness(t *testing.T) {
	const env = "CARRIER_ORDER_ACK_DATABASE_TEST_URL"
	if dsn := os.Getenv(env); dsn != "" {
		target, err := url.Parse(dsn)
		if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") ||
			!strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("carrier acknowledgment fixture requires disposable local PostgreSQL")
		}
	}
	ctx, root := integrationfixture.DatabaseBeforeVersion(t, env, "ordering", 26)
	transaction := integrationfixture.RuntimePool(t, ctx, root, "planext4u_transaction_runtime")
	fulfillmentRuntime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_runtime")
	orderingRuntime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_ordering_runtime")
	orderingOwner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_ordering_owner")
	callbackRuntime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_carrier_callback_runtime")
	fulfillmentOwner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_owner")
	f := newPGPlaceFixtureAt(t, root, transaction, time.Now().UTC().Truncate(time.Microsecond), 0, 10*time.Minute)
	key := func() string { return "carrier-ack-" + uuid.NewString() }
	tenant, shopper := f.scope.TenantID, f.scope.CustomerID
	first := f.quote.Items[0]
	second := commerce.VariantSnapshot{VariantID: uuid.NewString(), ItemID: uuid.NewString(), VendorID: uuid.NewString(),
		ItemName: "Synthetic carrier sibling", VariantName: "Standard", UnitPrice: commerce.Money{AmountMinor: 8000, Currency: "INR"},
		Available: true, Stock: 10, MaxPerOrder: 5}
	if _, err := root.Exec(ctx, `INSERT INTO inventory.stock(tenant_id,country,variant_id,available_quantity,revision,updated_at)
		VALUES($1,'IN',$2,10,1,$3)`, tenant, second.VariantID, f.clock()); err != nil {
		t.Fatal(err)
	}
	cart, err := commerce.NewPostgresService(transaction, multiProductCatalog{first.VariantID: {
		VariantID: first.VariantID, ItemID: first.ItemID, VendorID: first.VendorID, ItemName: first.ItemName, VariantName: first.VariantName,
		UnitPrice: first.UnitPrice, Available: true, Stock: 10, MaxPerOrder: 5,
	}, second.VariantID: second}, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	f.service.deps.Cart = cart
	cartScope := commerce.Scope{TenantID: tenant, Country: "IN", CustomerID: shopper}
	basket, _, err := cart.Change(ctx, cartScope, key(), 0, first.VariantID, 1)
	if err != nil {
		t.Fatal(err)
	}
	basket, _, err = cart.Change(ctx, cartScope, key(), basket.Revision, second.VariantID, 1)
	if err != nil {
		t.Fatal(err)
	}
	quote, _, err := f.service.Quote(ctx, f.scope, key(), QuoteRequest{CartRevision: basket.Revision,
		AddressID: f.quote.Address.ID, DeliverySlot: f.quote.Delivery.ID})
	if err != nil {
		t.Fatal(err)
	}
	placed, _, err := f.service.Place(ctx, f.scope, key(), quote.ID, payment.MethodRazorpay)
	if err != nil || len(placed.Order.Shipments) != 2 || placed.Order.Status != order.StatusPendingPayment {
		t.Fatalf("real carrier fixture purchase: %v", err)
	}
	f.capture(t, placed.Payment)
	if count, err := f.payments.ProcessOutcomes(ctx, 1, f.service.ApplyProviderOutcome); err != nil || count != 1 {
		t.Fatalf("real signed payment was not acknowledged: count=%d err=%v", count, err)
	}
	if count, err := f.service.RecoverPayments(ctx, 1); err != nil || count != 1 {
		t.Fatalf("checkout owner did not settle payment recovery: count=%d err=%v", count, err)
	}
	scope := orderScope(f.scope)
	prepared := make(map[string]order.Shipment)
	for _, original := range placed.Order.Shipments {
		for _, target := range []order.Status{order.StatusAccepted, order.StatusPacking, order.StatusReadyForHandover} {
			current, err := f.orders.GetShipment(scope, placed.Order.ID, original.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := f.orders.TransitionShipment(scope, key(), placed.Order.ID, original.ID, current.Revision, target,
				"VENDOR", "Synthetic carrier shipment preparation"); err != nil {
				t.Fatal(err)
			}
		}
		current, err := f.orders.GetShipment(scope, placed.Order.ID, original.ID)
		if err != nil {
			t.Fatal(err)
		}
		prepared[original.VendorID] = current
	}
	account := carrier.Authority{ID: "carrier-ack-fixture", GenerationID: uuid.NewString(), TenantID: tenant, Country: "IN",
		SigningKey: []byte("independent-synthetic-carrier-ack-signing-key")}
	config := carrier.Config{Enabled: true, Authorities: []carrier.Authority{account}}
	service, err := carrier.New(config, fulfillmentRuntime, carrier.PostgresCustodyVerifier{}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	attester, err := carrier.NewDeliveryAttester(config, callbackRuntime, time.Now)
	if err != nil || attester.IngressReady(ctx) != nil {
		t.Fatalf("signed carrier role is unavailable: %v", err)
	}
	binder, err := carrier.NewBinder(carrier.BinderConfig{Enabled: true, Generations: []carrier.ProviderGeneration{{
		AuthorityID: account.ID, GenerationID: account.GenerationID, TenantID: tenant, Country: "IN",
	}}}, fulfillmentRuntime)
	if err != nil || binder.Ready(ctx) != nil {
		t.Fatalf("secretless binder unavailable: %v", err)
	}
	orders, err := order.NewPostgresService(orderingRuntime, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	acker, err := order.NewPostgresCarrierDeliveryAcknowledger(orders, binder)
	if err != nil || acker.Ready(ctx) != nil {
		t.Fatalf("scoped acknowledgment recovery not ready: %v", err)
	}
	prepare := func(part order.Shipment, consignment string, validity time.Duration) (carrier.CustodyRequest, time.Time) {
		t.Helper()
		request := carrier.CustodyRequest{Scope: carrier.ShipmentScope{TenantID: tenant, Country: "IN", CustomerID: shopper,
			VendorID: part.VendorID, OrderID: placed.Order.ID, ShipmentID: part.ID}, ExpectedRevision: part.Revision,
			AuthorityID: account.ID, GenerationID: account.GenerationID, ConsignmentReference: consignment}
		var expires time.Time
		if err := orderingOwner.QueryRow(ctx, `INSERT INTO ordering.carrier_product_custody_authorizations
			(id,tenant_id,country,customer_identity_id,vendor_identity_id,order_id,shipment_id,ordering_revision,authority_id,
			 generation_id,consignment_reference,approved_by,attestation_sha256,approved_at,expires_at)
			VALUES(gen_random_uuid(),$1,'IN',$2,$3,$4,$5,$6,$7,$8,$9,gen_random_uuid(),$10,
				clock_timestamp()-interval '1 second',clock_timestamp()+($11::bigint*interval '1 millisecond')) RETURNING expires_at`,
			tenant, shopper, part.VendorID, placed.Order.ID, part.ID, part.Revision, account.ID, account.GenerationID,
			consignment, strings.Repeat("a", 64), validity.Milliseconds()).Scan(&expires); err != nil {
			t.Fatal(err)
		}
		return request, expires
	}
	request, approvalExpires := prepare(prepared[first.VendorID], "approved-carrier-ack-consignment", 4*time.Second)
	recoveryScope := order.CarrierRecoveryScope{TenantID: tenant, Country: "IN", AuthorityID: account.ID, GenerationID: account.GenerationID}
	if _, err := binder.BindForDelivery(ctx, request); !errors.Is(err, carrier.ErrNotFound) {
		t.Fatalf("application config without the owner active generation bound an order: %v", err)
	}
	if _, err := fulfillmentOwner.Exec(ctx, `INSERT INTO fulfillment.carrier_product_authority_generations
		(tenant_id,country,authority_id,generation_id,activated_at,expires_at)
		VALUES($1,'IN',$2,$3,clock_timestamp()-interval '1 second',clock_timestamp()+interval '1 hour')`,
		tenant, account.ID, account.GenerationID); err != nil {
		t.Fatal(err)
	}
	binding, err := binder.BindForDelivery(ctx, request)
	if err != nil || binding.State != carrier.StateBound || binding.Replayed {
		t.Fatalf("independently approved owner binding failed: %v", err)
	}
	if again, err := binder.BindForDelivery(ctx, request); err != nil || !again.Replayed || again.BindingID != binding.BindingID ||
		!again.UpdatedAt.Equal(binding.UpdatedAt) {
		t.Fatalf("binding replay did not retain database-issued time: %v", err)
	}
	// The Docker PostgreSQL clock can lead the host by a few milliseconds.
	// A synthetic physical custody event must actually follow the DB binding.
	if wait := time.Until(binding.UpdatedAt) + time.Millisecond; wait > 0 {
		if wait > 5*time.Second {
			t.Fatalf("isolated host and database clocks are more than five seconds apart: %s", wait)
		}
		time.Sleep(wait)
	}
	sign := func(event carrier.Event) carrier.SignedCallback {
		t.Helper()
		body, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		issued := time.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
		return carrier.SignedCallback{AuthorityID: account.ID, GenerationID: account.GenerationID, IssuedAt: issued,
			Signature: carrier.SignCallback(account.SigningKey, account.ID, account.GenerationID, issued, body), Body: body}
	}
	events := func(bindingID, consignment string, authoritative bool) carrier.Event {
		t.Helper()
		custody := carrier.Event{BindingID: bindingID, ConsignmentReference: consignment, EventID: "custody-" + uuid.NewString(), Sequence: 1,
			Stage: carrier.StageCustodyAccepted, OccurredAt: time.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)}
		record := service.ApplyCallback
		if authoritative {
			record = attester.RecordCallback
		}
		if value, err := record(ctx, sign(custody)); err != nil || value.State != carrier.StateInCustody {
			t.Fatalf("signed carrier custody event: %v", err)
		}
		return carrier.Event{BindingID: bindingID, ConsignmentReference: consignment, EventID: "delivered-" + uuid.NewString(),
			Sequence: 2, Stage: carrier.StageDelivered, OccurredAt: time.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano),
			ProofReference: "proof-" + uuid.NewString(), ProofSHA256: strings.Repeat("b", 64)}
	}
	delivery := events(binding.BindingID, request.ConsignmentReference, true)
	ack := order.CarrierDeliveryRequest{Scope: scope, VendorID: request.Scope.VendorID, OrderID: request.Scope.OrderID,
		ShipmentID: request.Scope.ShipmentID, BindingID: binding.BindingID, EventID: delivery.EventID, ExpectedRevision: request.ExpectedRevision}
	if _, err := service.ApplyCallback(ctx, sign(delivery)); err == nil {
		t.Fatal("ordinary runtime bypassed isolated ingress for an authoritative binding")
	}
	invalid := sign(delivery)
	invalid.Signature = strings.Repeat("0", 64)
	if _, err := attester.RecordCallback(ctx, invalid); !errors.Is(err, carrier.ErrUnauthorized) {
		t.Fatalf("forged signature supplied carrier authority: %v", err)
	}
	if _, err := acker.Acknowledge(ctx, ack); !errors.Is(err, order.ErrOrderNotFound) {
		t.Fatalf("normal observation supplied signature authority: %v", err)
	}
	if state, err := attester.RecordCallback(ctx, sign(delivery)); err != nil || state.State != carrier.StateAwaitingOrderingAck {
		t.Fatalf("isolated durable delivery observation: %v", err)
	}

	// A legacy runtime binding may be shaped perfectly, and its delivered
	// event genuinely signed, but it cannot manufacture the dated owner receipt.
	oldRequest, _ := prepare(prepared[second.VendorID], "unfenced-old-carrier-consignment", time.Hour)
	legacy, err := carrier.New(config, fulfillmentRuntime, carrier.PostgresCustodyVerifier{}, func() time.Time { return time.Now().Add(-time.Hour) })
	if err != nil {
		t.Fatal(err)
	}
	var legacyWriter bool
	if err := fulfillmentRuntime.QueryRow(ctx, `SELECT has_table_privilege('fulfillment.carrier_product_bindings','INSERT')`).Scan(&legacyWriter); err != nil {
		t.Fatal(err)
	}
	if !legacyWriter {
		if _, err := legacy.Bind(ctx, oldRequest); err == nil {
			t.Fatal("ordinary Fulfillment wrote legacy custody in the production cohort")
		}
		if err := attester.AttestDelivered(ctx, sign(delivery)); err == nil {
			t.Fatal("the dedicated runtime can still use the legacy attestation procedure")
		}
	} else {
		old, err := legacy.Bind(ctx, oldRequest)
		if err != nil {
			t.Fatal(err)
		}
		oldDelivery := events(old.BindingID, oldRequest.ConsignmentReference, false)
		// The legacy writer uses its process clock for the observation. Let the
		// isolated database clock reach the subsequent synthetic delivery time.
		if _, err := fulfillmentOwner.Exec(ctx, `SELECT pg_sleep(GREATEST(0,extract(epoch FROM ($1::timestamptz-clock_timestamp())))+0.01)`,
			oldDelivery.OccurredAt); err != nil {
			t.Fatal(err)
		}
		if err := attester.AttestDelivered(ctx, sign(oldDelivery)); err != nil {
			t.Fatal(err)
		}
		unsafeAck := order.CarrierDeliveryRequest{Scope: scope, VendorID: oldRequest.Scope.VendorID, OrderID: oldRequest.Scope.OrderID,
			ShipmentID: oldRequest.Scope.ShipmentID, BindingID: old.BindingID, EventID: oldDelivery.EventID, ExpectedRevision: oldRequest.ExpectedRevision}
		if _, err := acker.Acknowledge(ctx, unsafeAck); !errors.Is(err, order.ErrOrderNotFound) {
			t.Fatalf("legacy binding without dated authority reached Ordering: %v", err)
		}
	}
	changed := ack
	changed.VendorID = oldRequest.Scope.VendorID
	changed.ShipmentID = oldRequest.Scope.ShipmentID
	if _, err := acker.Acknowledge(ctx, changed); !errors.Is(err, order.ErrOrderNotFound) {
		t.Fatalf("authenticated event escaped its exact shipment: %v", err)
	}
	changed = ack
	changed.ExpectedRevision++
	if _, err := acker.Acknowledge(ctx, changed); !errors.Is(err, order.ErrOrderNotFound) {
		t.Fatalf("authenticated event escaped its exact revision: %v", err)
	}
	if !binding.UpdatedAt.Before(approvalExpires) {
		t.Fatal("binding did not occur within the independently approved interval")
	}
	// Carrier delivery can occur well after the independently approved binding.
	// Simulate that chronology without editing immutable owner evidence.
	if _, err := orderingOwner.Exec(ctx, `SELECT pg_sleep(GREATEST(0,extract(epoch FROM ($1::timestamptz-clock_timestamp())))+0.01)`, approvalExpires); err != nil {
		t.Fatal(err)
	}

	const prepareSQL = `SELECT order_revision FROM ordering.prepare_carrier_delivery_ack($1,'IN',$2,$3,$4,$5,$6,$7,$8)`
	prepareArgs := []any{tenant, shopper, ack.VendorID, ack.OrderID, ack.ShipmentID, ack.BindingID, ack.EventID, ack.ExpectedRevision}
	lost, err := orderingRuntime.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lost.Rollback(ctx)
	var reservedRevision int64
	if err := lost.QueryRow(ctx, prepareSQL, prepareArgs...).Scan(&reservedRevision); err != nil {
		t.Fatalf("narrow owner preflight did not reserve the exact acknowledgment: %v", err)
	}
	if err := lost.Commit(ctx); err == nil {
		t.Fatal("ordering acknowledgment could commit without actual transition and notification")
	}
	if _, err := orderingRuntime.Exec(ctx, `UPDATE ordering.carrier_delivery_acknowledgments SET event_id='forged'`); err == nil {
		t.Fatal("normal Ordering role can alter raw acknowledgments")
	}

	refunding, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer refunding.Rollback(ctx)
	if _, err := refunding.Exec(ctx, `UPDATE payment.payments SET refund_amount_minor=1 WHERE id=$1`, placed.Payment.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := refunding.Exec(ctx, `SET LOCAL ROLE planext4u_ordering_runtime`); err != nil {
		t.Fatal(err)
	}
	if err := refunding.QueryRow(ctx, prepareSQL, prepareArgs...).Scan(&reservedRevision); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a refunded or refunding capture could be acknowledged: %v", err)
	}
	blocked, err := acker.RecoverPage(ctx, recoveryScope, "", 50)
	if err != nil || blocked.Deferred != 1 || blocked.Acknowledged != 0 {
		t.Fatalf("held payment work did not remain pending for another scan: %+v, %v", blocked, err)
	}
	if err := refunding.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	appOff, err := carrier.NewBinder(carrier.BinderConfig{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	appOffAck, err := order.NewPostgresCarrierDeliveryAcknowledger(orders, appOff)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := appOffAck.Acknowledge(ctx, ack); !errors.Is(err, order.ErrOrderNotFound) {
		t.Fatalf("owner generation without active application authority advanced delivery: %v", err)
	}

	before, err := orders.Get(scope, ack.OrderID)
	if err != nil {
		t.Fatal(err)
	}
	freshOrders, err := order.NewPostgresService(integrationfixture.RuntimePool(t, ctx, root, "planext4u_ordering_runtime"), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := order.NewPostgresCarrierDeliveryAcknowledger(freshOrders, binder)
	if err != nil {
		t.Fatal(err)
	}
	foreign := recoveryScope
	foreign.TenantID = uuid.NewString()
	if _, err := restarted.RecoverPage(ctx, foreign, "", 1); !errors.Is(err, order.ErrOrderNotFound) {
		t.Fatalf("recovery scanned a foreign provider tenant: %v", err)
	}
	if _, err := restarted.RecoverPage(ctx, recoveryScope, uuid.NewString(), 1); !errors.Is(err, order.ErrInvalidRequest) {
		t.Fatalf("recovery accepted a cursor from outside the exact generation: %v", err)
	}
	if _, err := orderingRuntime.Exec(ctx, `SELECT * FROM fulfillment.carrier_delivery_recovery_candidates($1,'IN',$2,$3,NULL,1)`,
		tenant, account.ID, account.GenerationID); err == nil {
		t.Fatal("normal Ordering runtime can query the Fulfillment owner source directly")
	}
	// No provider resend, callback context or exact event identifier is supplied
	// to the restarted worker. A one-row scan advances even past legacy rows.
	firstPage, err := restarted.RecoverPage(ctx, recoveryScope, "", 1)
	if err != nil || (firstPage.NextCursor != "") != legacyWriter || firstPage.Deferred != 0 {
		t.Fatalf("bounded first recovery page did not advance: %+v, %v", firstPage, err)
	}
	acknowledged := firstPage.Acknowledged
	if firstPage.NextCursor != "" {
		secondPage, err := restarted.RecoverPage(ctx, recoveryScope, firstPage.NextCursor, 1)
		if err != nil || secondPage.NextCursor != "" || secondPage.Deferred != 0 {
			t.Fatalf("bounded second recovery page did not terminate: %+v, %v", secondPage, err)
		}
		acknowledged += secondPage.Acknowledged
	}
	if acknowledged != 1 {
		t.Fatalf("restart recovered %d deliveries, expected one", acknowledged)
	}
	closedPage, err := restarted.RecoverPage(ctx, recoveryScope, "", 50)
	if err != nil || closedPage != (order.CarrierRecoveryPage{}) {
		t.Fatalf("committed recovery appeared as new work: %+v, %v", closedPage, err)
	}
	receipt, err := restarted.Acknowledge(ctx, ack)
	if err != nil || !receipt.Replayed || receipt.SourceRevision != ack.ExpectedRevision+1 || receipt.OrderRevision != before.Revision+1 {
		t.Fatalf("real order acknowledgment did not commit: %v", err)
	}
	replay, err := restarted.Acknowledge(ctx, ack)
	if err != nil || !replay.Replayed || replay.BindingID != receipt.BindingID || replay.OrderRevision != receipt.OrderRevision ||
		!replay.AcknowledgedAt.Equal(receipt.AcknowledgedAt) {
		t.Fatalf("lost response after restart did not recover immutable acknowledgment: %v", err)
	}
	after, err := freshOrders.Get(scope, ack.OrderID)
	if err != nil || after.Revision != receipt.OrderRevision || after.Status != order.StatusReadyForHandover {
		t.Fatalf("carrier transition changed sibling aggregate: %v", err)
	}
	for _, part := range after.Shipments {
		if part.ID == ack.ShipmentID {
			last := part.Timeline[len(part.Timeline)-1]
			if part.Status != order.StatusDeliveredPendingConfirmation || part.Revision != receipt.SourceRevision ||
				last.Actor != "CARRIER" || part.Proof != nil {
				t.Fatal("exact shipment did not project a carrier-only delivered timeline")
			}
			for _, step := range part.Timeline {
				if step.Actor == "RIDER" || step.Status == order.StatusAssigned || step.Status == order.StatusPickedUp {
					t.Fatal("carrier acknowledgment fabricated platform Rider custody")
				}
			}
		} else {
			before, _ := json.Marshal(prepared[part.VendorID])
			after, _ := json.Marshal(part)
			if string(before) != string(after) {
				t.Fatal("another merchant shipment changed")
			}
		}
	}
	var acknowledgments, notices, tasks int
	if err := root.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM ordering.carrier_delivery_acknowledgments WHERE order_id=$1),
		(SELECT count(*) FROM ordering.notification_intents WHERE order_id=$1 AND order_revision=$2),
		(SELECT count(*) FROM fulfillment.delivery_tasks WHERE order_id=$1)`, ack.OrderID, receipt.OrderRevision).
		Scan(&acknowledgments, &notices, &tasks); err != nil || acknowledgments != 1 || notices != 1 || tasks != 0 {
		t.Fatalf("carrier delivery effects acknowledgments=%d notices=%d rider tasks=%d err=%v", acknowledgments, notices, tasks, err)
	}
	if _, err := fulfillmentOwner.Exec(ctx, `UPDATE fulfillment.carrier_product_authority_generations SET revoked_at=clock_timestamp()
		WHERE tenant_id=$1 AND country='IN' AND authority_id=$2 AND generation_id=$3`, tenant, account.ID, account.GenerationID); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.Acknowledge(ctx, ack); !errors.Is(err, order.ErrOrderNotFound) {
		t.Fatalf("revoked database provider generation still returned an acknowledgment: %v", err)
	}
	if _, err := restarted.RecoverPage(ctx, recoveryScope, "", 1); !errors.Is(err, order.ErrCarrierDeliveryUnavailable) {
		t.Fatalf("revoked database provider generation still recovered work: %v", err)
	}
	if err := orderingOwner.QueryRow(ctx, `SELECT count(*) FROM ordering.carrier_delivery_acknowledgments WHERE binding_id=$1`,
		ack.BindingID).Scan(&acknowledgments); err != nil || acknowledgments != 1 {
		t.Fatalf("revocation changed immutable acknowledgment history: count=%d err=%v", acknowledgments, err)
	}
	if !legacyWriter {
		migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
		if migrationRoot == "" {
			migrationRoot = "../../migrations"
		}
		all, err := migrations.Discover(migrationRoot)
		if err != nil {
			t.Fatal(err)
		}
		var boundary []migrations.Migration
		for _, migration := range all {
			if migration.Service == "fulfillment" && migration.Version == 37 {
				boundary = append(boundary, migration)
				break
			}
		}
		if len(boundary) != 1 {
			t.Fatal("writer boundary migration missing")
		}
		conn, err := root.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		runner, err := migrations.NewRunner(conn.Conn())
		if err != nil {
			t.Fatal(err)
		}
		var refusal *pgconn.PgError
		if err := runner.Down(ctx, boundary, "fulfillment", 1); !errors.As(err, &refusal) || refusal.Code != "P0001" ||
			refusal.Message != "cannot restore legacy carrier writers while carrier custody exists" {
			t.Fatalf("writer boundary could be downgraded over recorded custody: %v", err)
		}
		if attester.IngressReady(ctx) != nil {
			t.Fatal("failed downgrade changed ingress authority")
		}
	}

}
