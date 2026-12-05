//go:build integration

package checkout

import (
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/carrier"
	"github.com/yazhsab/planext4u-backend/internal/commerce"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

func TestPostgresCarrierCustodyUsesRestrictedOrderingAndPaymentAuthorities(t *testing.T) {
	const env = "CARRIER_PREPAID_PRODUCT_DATABASE_TEST_URL"
	if dsn := os.Getenv(env); dsn != "" {
		target, err := url.Parse(dsn)
		if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") ||
			!strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("carrier source adapter requires disposable local PostgreSQL")
		}
	}
	ctx, root := integrationfixture.DatabaseBeforeVersion(t, env, "fulfillment", 37)
	transaction := integrationfixture.RuntimePool(t, ctx, root, "planext4u_transaction_runtime")
	fulfillmentRuntime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_runtime")
	orderingOwner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_ordering_owner")
	f := newPGPlaceFixtureAt(t, root, transaction, time.Now().UTC().Truncate(time.Microsecond), 0, 10*time.Minute)
	key := func() string { return "carrier-owner-" + uuid.NewString() }
	tenant, shopper := f.scope.TenantID, f.scope.CustomerID
	first := f.quote.Items[0]
	second := commerce.VariantSnapshot{VariantID: uuid.NewString(), ItemID: uuid.NewString(), VendorID: uuid.NewString(),
		ItemName: "Synthetic second merchant", VariantName: "Standard", UnitPrice: commerce.Money{AmountMinor: 8000, Currency: "INR"},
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
	q, _, err := f.service.Quote(ctx, f.scope, key(), QuoteRequest{CartRevision: basket.Revision, AddressID: f.quote.Address.ID, DeliverySlot: f.quote.Delivery.ID})
	if err != nil {
		t.Fatal(err)
	}
	placed, _, err := f.service.Place(ctx, f.scope, key(), q.ID, payment.MethodRazorpay)
	if err != nil || len(placed.Order.Shipments) != 2 || placed.Order.Status != order.StatusPendingPayment {
		t.Fatalf("exact prepaid Product fixture placement failed: %v", err)
	}
	const captureProof = `SELECT count(*) FROM payment.verify_carrier_prepaid_product_capture($1,'IN',$2,$3,$4,'RAZORPAY',$5,'INR')`
	checkCapture := func(subject, reference string, amount int64, want int) {
		t.Helper()
		var count int
		if err := fulfillmentRuntime.QueryRow(ctx, captureProof, tenant, subject, placed.Payment.ID, reference, amount).Scan(&count); err != nil || count != want {
			t.Fatalf("capture proof count=%d want=%d err=%v", count, want, err)
		}
	}
	checkCapture(shopper, placed.Payment.OrderReference, q.Total.AmountMinor, 0)
	f.capture(t, placed.Payment)
	checkCapture(shopper, placed.Payment.OrderReference, q.Total.AmountMinor, 0)
	if count, err := f.payments.ProcessOutcomes(ctx, 1, f.service.ApplyProviderOutcome); err != nil || count != 1 {
		t.Fatalf("actual signed Payment outcome was not acknowledged: count=%d err=%v", count, err)
	}
	if count, err := f.service.RecoverPayments(ctx, 1); err != nil || count != 1 {
		t.Fatalf("checkout owner did not settle payment recovery: count=%d err=%v", count, err)
	}
	checkCapture(shopper, placed.Payment.OrderReference, q.Total.AmountMinor, 1)
	checkCapture(uuid.NewString(), placed.Payment.OrderReference, q.Total.AmountMinor, 0)
	checkCapture(shopper, "checkout-"+strings.Repeat("f", 16), q.Total.AmountMinor, 0)
	checkCapture(shopper, placed.Payment.OrderReference, q.Total.AmountMinor+1, 0)

	orderScope := orderScope(f.scope)
	var shipment order.Shipment
	for _, part := range placed.Order.Shipments {
		if part.VendorID == first.VendorID {
			shipment = part
		}
	}
	if shipment.ID == "" {
		t.Fatal("missing exact prepared merchant partition")
	}
	for _, target := range []order.Status{order.StatusAccepted, order.StatusPacking, order.StatusReadyForHandover} {
		shipment, err = f.orders.GetShipment(orderScope, placed.Order.ID, shipment.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = f.orders.TransitionShipment(orderScope, key(), placed.Order.ID, shipment.ID, shipment.Revision, target, "VENDOR", "Synthetic preparation"); err != nil {
			t.Fatal(err)
		}
	}
	shipment, err = f.orders.GetShipment(orderScope, placed.Order.ID, shipment.ID)
	if err != nil || shipment.Status != order.StatusReadyForHandover {
		t.Fatalf("exact Ordering source is not ready: %v", err)
	}
	account := carrier.Authority{ID: "synthetic-owner-carrier", GenerationID: uuid.NewString(), TenantID: tenant, Country: "IN",
		SigningKey: []byte("isolated-independent-carrier-account-key")}
	service, err := carrier.New(carrier.Config{Enabled: true, Authorities: []carrier.Authority{account}}, fulfillmentRuntime, carrier.PostgresCustodyVerifier{}, time.Now)
	if err != nil || service.Ready(ctx) != nil {
		t.Fatalf("carrier custody registry unavailable: %v", err)
	}
	request := carrier.CustodyRequest{Scope: carrier.ShipmentScope{TenantID: tenant, Country: "IN", CustomerID: shopper,
		VendorID: shipment.VendorID, OrderID: placed.Order.ID, ShipmentID: shipment.ID}, ExpectedRevision: shipment.Revision,
		AuthorityID: account.ID, GenerationID: account.GenerationID, ConsignmentReference: "approved-owner-consignment"}
	if _, err := service.Bind(ctx, request); !errors.Is(err, carrier.ErrNotFound) {
		t.Fatalf("paid and prepared Product did not require independent consignment approval: %v", err)
	}
	const approve = `INSERT INTO ordering.carrier_product_custody_authorizations(id,tenant_id,country,customer_identity_id,
		vendor_identity_id,order_id,shipment_id,ordering_revision,authority_id,generation_id,consignment_reference,approved_by,
		attestation_sha256,approved_at,expires_at) VALUES(gen_random_uuid(),$1,'IN',$2,$3,$4,$5,$6,$7,$8,$9,$10,
		$11,clock_timestamp()-interval '1 second',clock_timestamp()+interval '1 hour')`
	arguments := []any{tenant, shopper, shipment.VendorID, placed.Order.ID, shipment.ID, shipment.Revision,
		account.ID, account.GenerationID, request.ConsignmentReference, uuid.NewString(), strings.Repeat("a", 64)}
	if _, err := transaction.Exec(ctx, approve, arguments...); err == nil {
		t.Fatal("ordinary runtime authored a consignment approval")
	}
	if _, err := orderingOwner.Exec(ctx, approve, arguments...); err != nil {
		t.Fatalf("separately authorized source fixture: %v", err)
	}
	for _, table := range []string{"ordering.orders", "ordering.carrier_product_custody_authorizations", "payment.payments", "payment.hosted_capture_evidence"} {
		if _, err := fulfillmentRuntime.Exec(ctx, "SELECT 1 FROM "+table+" LIMIT 1"); err == nil {
			t.Fatalf("carrier runtime can inspect raw owner table %s", table)
		}
	}
	changed := request
	changed.Scope.VendorID = second.VendorID
	if _, err := service.Bind(ctx, changed); !errors.Is(err, carrier.ErrNotFound) {
		t.Fatalf("shipment owner substitution supplied proof: %v", err)
	}
	changed = request
	changed.ConsignmentReference += "-changed"
	if _, err := service.Bind(ctx, changed); !errors.Is(err, carrier.ErrNotFound) {
		t.Fatalf("unapproved consignment supplied proof: %v", err)
	}
	lock, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback(ctx)
	if _, err := lock.Exec(ctx, `SELECT 1 FROM ordering.orders WHERE id=$1 FOR UPDATE`, placed.Order.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Bind(ctx, request); !errors.Is(err, carrier.ErrNotFound) {
		t.Fatalf("locked Ordering source allowed carrier binding: %v", err)
	}
	if err := lock.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	// Keep the real captured payment but make the latest acknowledgement absent
	// inside this isolated owner transaction. The same scoped adapter must deny it.
	pending, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pending.Rollback(ctx)
	if _, err := pending.Exec(ctx, `UPDATE payment.outcome_deliveries SET acknowledged_generation=generation-1,
		next_attempt_at=clock_timestamp() WHERE payment_id=$1`, placed.Payment.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pending.Exec(ctx, `SET LOCAL ROLE planext4u_fulfillment_runtime`); err != nil {
		t.Fatal(err)
	}
	if _, err := (carrier.PostgresCustodyVerifier{}).VerifyPrepaidStandard(ctx, pending, request); !errors.Is(err, carrier.ErrNotFound) {
		t.Fatalf("unacknowledged restored Payment provided custody: %v", err)
	}
	if err := pending.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	bound, err := service.Bind(ctx, request)
	if err != nil || bound.State != carrier.StateBound || bound.BindingID == "" {
		t.Fatalf("real restricted owner binding: %v", err)
	}
	if replay, err := service.Bind(ctx, request); err != nil || !replay.Replayed || replay.BindingID != bound.BindingID {
		t.Fatalf("stable original owner facts did not replay the same binding: %v", err)
	}

	t.Run("singleton purchase uses exact order without synthetic shipment", func(t *testing.T) {
		single := newPGPlaceFixtureAt(t, root, transaction, time.Now().UTC().Truncate(time.Microsecond), 0, 10*time.Minute)
		purchase, _, err := single.service.Place(ctx, single.scope, key(), single.quote.ID, payment.MethodRazorpay)
		if err != nil || len(purchase.Order.Shipments) != 0 || purchase.Order.Status != order.StatusPendingPayment {
			t.Fatalf("singleton Product placement failed: %v", err)
		}
		single.capture(t, purchase.Payment)
		if count, err := single.payments.ProcessOutcomes(ctx, 1, single.service.ApplyProviderOutcome); err != nil || count != 1 {
			t.Fatalf("singleton signed Payment outcome was not acknowledged: count=%d err=%v", count, err)
		}
		if count, err := single.service.RecoverPayments(ctx, 1); err != nil || count != 1 {
			t.Fatalf("singleton checkout owner did not settle payment recovery: count=%d err=%v", count, err)
		}
		scope := order.Scope{TenantID: single.scope.TenantID, Country: "IN", CustomerID: single.scope.CustomerID}
		prepared, err := single.orders.Get(scope, purchase.Order.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, target := range []order.Status{order.StatusAccepted, order.StatusPacking, order.StatusReadyForHandover} {
			prepared, _, err = single.orders.Transition(scope, key(), prepared.ID, prepared.Revision, target, "VENDOR", "Synthetic preparation")
			if err != nil {
				t.Fatal(err)
			}
		}
		account := account
		account.TenantID = scope.TenantID
		account.GenerationID = uuid.NewString()
		singleCarrier, err := carrier.New(carrier.Config{Enabled: true, Authorities: []carrier.Authority{account}}, fulfillmentRuntime, carrier.PostgresCustodyVerifier{}, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		request := carrier.CustodyRequest{Scope: carrier.ShipmentScope{TenantID: scope.TenantID, Country: "IN", CustomerID: scope.CustomerID,
			VendorID: single.quote.Items[0].VendorID, OrderID: prepared.ID}, ExpectedRevision: prepared.Revision,
			AuthorityID: account.ID, GenerationID: account.GenerationID, ConsignmentReference: "approved-singleton-consignment"}
		if _, err := orderingOwner.Exec(ctx, approve, scope.TenantID, scope.CustomerID, request.Scope.VendorID, prepared.ID, nil, prepared.Revision,
			account.ID, account.GenerationID, request.ConsignmentReference, uuid.NewString(), strings.Repeat("b", 64)); err != nil {
			t.Fatal(err)
		}
		if result, err := singleCarrier.Bind(ctx, request); err != nil || result.State != carrier.StateBound || result.BindingID == "" {
			t.Fatalf("singleton owner binding: %v", err)
		}
	})
}
