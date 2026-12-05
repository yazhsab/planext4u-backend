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
	"github.com/yazhsab/planext4u-backend/internal/carrier"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/vendorqueue"
)

func TestPostgresVendorCarrierBindingConsumesOnlyExactOwnerApproval(t *testing.T) {
	const env = "VENDOR_CARRIER_BINDING_DATABASE_TEST_URL"
	if dsn := os.Getenv(env); dsn != "" {
		target, err := url.Parse(dsn)
		if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") ||
			!strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("vendor carrier fixture requires disposable local PostgreSQL")
		}
	}
	ctx, root := integrationfixture.DatabaseBeforeVersion(t, env, "ordering", 26)
	transaction := integrationfixture.RuntimePool(t, ctx, root, "planext4u_transaction_runtime")
	orderingOwner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_ordering_owner")
	fulfillmentOwner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_owner")
	f := newPGPlaceFixture(t, transaction)
	key := func() string { return "vendor-carrier-" + uuid.NewString() }
	prepareCheckout := func() (order.Order, string) {
		t.Helper()
		quote, _, err := f.service.Quote(ctx, f.scope, key(), QuoteRequest{CartRevision: 1, AddressID: f.quote.Address.ID, DeliverySlot: f.quote.Delivery.ID})
		if err != nil {
			t.Fatal(err)
		}
		placed, _, err := f.service.Place(ctx, f.scope, key(), quote.ID, payment.MethodRazorpay)
		if err != nil || len(placed.Order.Shipments) != 0 || placed.Order.Status != order.StatusPendingPayment {
			t.Fatalf("real singleton prepaid carrier fixture: %v", err)
		}
		f.capture(t, placed.Payment)
		if count, err := f.payments.ProcessOutcomes(ctx, 1, f.service.ApplyProviderOutcome); err != nil || count != 1 {
			t.Fatalf("payment callback was not acknowledged: count=%d err=%v", count, err)
		}
		if count, err := f.service.RecoverPayments(ctx, 1); err != nil || count != 1 {
			t.Fatalf("checkout owner recovery: count=%d err=%v", count, err)
		}
		orderScope := orderScope(f.scope)
		value, err := f.orders.Get(orderScope, placed.Order.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, next := range []order.Status{order.StatusAccepted, order.StatusPacking, order.StatusReadyForHandover} {
			value, _, err = f.orders.Transition(orderScope, key(), placed.Order.ID, value.Revision, next, "VENDOR", "Synthetic prepared shipment")
			if err != nil {
				t.Fatal(err)
			}
		}
		return value, quote.Items[0].VendorID
	}
	value, vendorID := prepareCheckout()
	scope := vendorqueue.Scope{TenantID: f.scope.TenantID, Country: "IN", VendorID: vendorID}
	generation := carrier.ProviderGeneration{AuthorityID: "vendor-carrier-approval-fixture", GenerationID: uuid.NewString(), TenantID: scope.TenantID, Country: "IN"}
	binder, err := carrier.NewBinder(carrier.BinderConfig{Enabled: true, Generations: []carrier.ProviderGeneration{generation}}, transaction)
	if err != nil || binder.Ready(ctx) != nil {
		t.Fatalf("exact secretless Transaction role not ready: %v", err)
	}
	service, err := vendorqueue.NewCarrierBindingService(transaction, binder)
	if err != nil || service.Ready(ctx) != nil {
		t.Fatalf("vendor approval consumer not ready: %v", err)
	}
	input := vendorqueue.CarrierBindingRequest{OrderID: value.ID, ApprovalID: uuid.NewString(), ExpectedRevision: value.Revision}
	if _, err := service.BindApprovedCarrier(ctx, scope, input); !errors.Is(err, vendorqueue.ErrForbidden) {
		t.Fatalf("missing Identity/Supply authority did not deny: %v", err)
	}
	register := func(vendor string) {
		t.Helper()
		if _, err := root.Exec(ctx, `INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)
			VALUES($1,$2,'fixture',$1,clock_timestamp())`, vendor, scope.TenantID); err != nil {
			t.Fatal(err)
		}
		if _, err := root.Exec(ctx, `INSERT INTO supply.vendor_applications(id,tenant_id,country,vendor_identity_id,revision,status,
			business_name,business_type,contact_name,verified,created_at,updated_at)
			VALUES(gen_random_uuid(),$1,'IN',$2,1,'APPROVED','Synthetic vendor','PRODUCT','Synthetic contact',true,clock_timestamp(),clock_timestamp())`,
			scope.TenantID, vendor); err != nil {
			t.Fatal(err)
		}
	}
	register(scope.VendorID)
	other := scope
	other.VendorID = uuid.NewString()
	register(other.VendorID)
	if _, err := fulfillmentOwner.Exec(ctx, `INSERT INTO fulfillment.carrier_product_authority_generations
		(tenant_id,country,authority_id,generation_id,activated_at,expires_at)
		VALUES($1,'IN',$2,$3,clock_timestamp()-interval '1 second',clock_timestamp()+interval '1 hour')`,
		scope.TenantID, generation.AuthorityID, generation.GenerationID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.BindApprovedCarrier(ctx, scope, input); !errors.Is(err, vendorqueue.ErrNotFound) {
		t.Fatalf("vendor enrollment and ready purchase fabricated consignment approval: %v", err)
	}
	const approve = `INSERT INTO ordering.carrier_product_custody_authorizations
		(id,tenant_id,country,customer_identity_id,vendor_identity_id,order_id,ordering_revision,authority_id,
		 generation_id,consignment_reference,approved_by,attestation_sha256,approved_at,expires_at)
		VALUES($1,$2,'IN',$3,$4,$5,$6,$7,$8,$9,gen_random_uuid(),$10,
			clock_timestamp()-interval '1 second',clock_timestamp()+interval '1 hour')`
	const firstConsignment = "synthetic-governed-consignment"
	args := []any{input.ApprovalID, scope.TenantID, f.scope.CustomerID, scope.VendorID, input.OrderID, input.ExpectedRevision,
		generation.AuthorityID, generation.GenerationID, firstConsignment, strings.Repeat("a", 64)}
	if _, err := transaction.Exec(ctx, approve, args...); err == nil {
		t.Fatal("Transaction could author consignment approval")
	}
	if _, err := orderingOwner.Exec(ctx, approve, args...); err != nil {
		t.Fatal(err)
	}
	if _, err := service.BindApprovedCarrier(ctx, other, input); !errors.Is(err, vendorqueue.ErrNotFound) {
		t.Fatalf("another enrolled merchant could consume the approval: %v", err)
	}
	changed := input
	changed.ExpectedRevision++
	if _, err := service.BindApprovedCarrier(ctx, scope, changed); !errors.Is(err, vendorqueue.ErrNotFound) {
		t.Fatalf("changed Order revision consumed owner approval: %v", err)
	}
	locked, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer locked.Rollback(ctx)
	if _, err := locked.Exec(ctx, `SELECT 1 FROM supply.vendor_applications WHERE tenant_id=$1 AND vendor_identity_id=$2 FOR UPDATE`,
		scope.TenantID, scope.VendorID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.BindApprovedCarrier(ctx, scope, input); !errors.Is(err, vendorqueue.ErrUnavailable) {
		t.Fatalf("binding raced vendor approval withdrawal: %v", err)
	}
	if err := locked.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	result, err := service.BindApprovedCarrier(ctx, scope, input)
	if err != nil || result.State != carrier.StateBound || result.Replayed || result.BindingID == "" {
		t.Fatalf("exact approved carrier binding did not commit: %v", err)
	}
	if replay, err := service.BindApprovedCarrier(ctx, scope, input); err != nil || !replay.Replayed || replay.BindingID != result.BindingID {
		t.Fatalf("exact approved binding replay changed original authority: %v", err)
	}
	secondOrder, secondVendor := prepareCheckout()
	if secondVendor != scope.VendorID || secondOrder.ID == input.OrderID {
		t.Fatal("second order did not exercise an independent binding in the same authority scope")
	}
	second := vendorqueue.CarrierBindingRequest{OrderID: secondOrder.ID, ApprovalID: uuid.NewString(), ExpectedRevision: secondOrder.Revision}
	const secondConsignment = "synthetic-governed-second-consignment"
	if _, err := orderingOwner.Exec(ctx, approve, second.ApprovalID, scope.TenantID, f.scope.CustomerID, scope.VendorID,
		second.OrderID, second.ExpectedRevision, generation.AuthorityID, generation.GenerationID, secondConsignment, strings.Repeat("b", 64)); err != nil {
		t.Fatal(err)
	}
	secondBinding, err := service.BindApprovedCarrier(ctx, scope, second)
	if err != nil || secondBinding.State != carrier.StateBound || secondBinding.BindingID == result.BindingID {
		t.Fatalf("second authoritative carrier binding: %v", err)
	}
	callbackRuntime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_carrier_callback_runtime")
	signingKey := []byte("separate-synthetic-carrier-callback-authority-key")
	attester, err := carrier.NewDeliveryAttester(carrier.Config{Enabled: true, Authorities: []carrier.Authority{{
		ID: generation.AuthorityID, GenerationID: generation.GenerationID, TenantID: scope.TenantID, Country: scope.Country,
		SigningKey: signingKey,
	}}}, callbackRuntime, time.Now)
	if err != nil || attester.IngressReady(ctx) != nil {
		t.Fatalf("isolated production callback not ready: %v", err)
	}
	observe := func(bindingID, consignment string, sequence int64, stage string, want carrier.State) {
		t.Helper()
		var stamp time.Time
		if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&stamp); err != nil {
			t.Fatal(err)
		}
		timestamp := stamp.UTC().Format(time.RFC3339Nano)
		event := carrier.Event{BindingID: bindingID, ConsignmentReference: consignment, EventID: "event-" + uuid.NewString(),
			Sequence: sequence, Stage: stage, OccurredAt: timestamp}
		if stage == carrier.StageDelivered {
			event.ProofReference = "proof-" + uuid.NewString()
			event.ProofSHA256 = strings.Repeat("c", 64)
		}
		body, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		reply, err := attester.RecordCallback(ctx, carrier.SignedCallback{AuthorityID: generation.AuthorityID, GenerationID: generation.GenerationID,
			IssuedAt: timestamp, Body: body, Signature: carrier.SignCallback(signingKey, generation.AuthorityID, generation.GenerationID, timestamp, body)})
		if err != nil || reply.State != want {
			t.Fatalf("isolated signed event %s did not commit: %v", stage, err)
		}
	}
	for _, entry := range []struct{ binding, consignment string }{{result.BindingID, firstConsignment}, {secondBinding.BindingID, secondConsignment}} {
		observe(entry.binding, entry.consignment, 1, carrier.StageCustodyAccepted, carrier.StateInCustody)
		observe(entry.binding, entry.consignment, 2, carrier.StageDelivered, carrier.StateAwaitingOrderingAck)
	}
	workerOrders, err := order.NewPostgresService(integrationfixture.RuntimePool(t, ctx, root, "planext4u_transaction_runtime"), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := order.NewPostgresCarrierDeliveryAcknowledger(workerOrders, binder)
	if err != nil || worker.Ready(ctx) != nil {
		t.Fatalf("carrier worker not ready: %v", err)
	}
	work := order.CarrierRecoveryScope{TenantID: scope.TenantID, Country: scope.Country, AuthorityID: generation.AuthorityID, GenerationID: generation.GenerationID}
	page1, err := worker.RecoverPage(ctx, work, "", 1)
	if err != nil || page1.NextCursor == "" || page1.Acknowledged != 1 || page1.Deferred != 0 {
		t.Fatalf("first legitimate carrier binding did not advance the one-row page: %+v err=%v", page1, err)
	}
	page2, err := worker.RecoverPage(ctx, work, page1.NextCursor, 1)
	if err != nil || page2.NextCursor != "" || page2.Acknowledged != 1 || page2.Deferred != 0 {
		t.Fatalf("second legitimate carrier binding did not acknowledge from the next page: %+v err=%v", page2, err)
	}
	orderScope := orderScope(f.scope)
	for _, original := range []order.Order{value, secondOrder} {
		fresh, err := workerOrders.Get(orderScope, original.ID)
		if err != nil || fresh.Status != order.StatusDeliveredPendingConfirmation || fresh.Revision != original.Revision+1 || fresh.Proof != nil {
			t.Fatalf("singleton carrier recovery did not advance the real Order: %v", err)
		}
		if last := fresh.Timeline[len(fresh.Timeline)-1]; last.Actor != "CARRIER" {
			t.Fatal("carrier recovery fabricated a Rider event")
		}
		var acknowledgments, notices, tasks int
		if err := root.QueryRow(ctx, `SELECT (SELECT count(*) FROM ordering.carrier_delivery_acknowledgments WHERE order_id=$1),
			(SELECT count(*) FROM ordering.notification_intents WHERE order_id=$1 AND order_revision=$2),
			(SELECT count(*) FROM fulfillment.delivery_tasks WHERE order_id=$1)`, fresh.ID, fresh.Revision).Scan(&acknowledgments, &notices, &tasks); err != nil || acknowledgments != 1 || notices != 1 || tasks != 0 {
			t.Fatalf("unexpected singleton effects: acknowledgment=%d notice=%d Rider task=%d err=%v", acknowledgments, notices, tasks, err)
		}
	}
	if _, err := root.Exec(ctx, `UPDATE identity.identities SET disabled_at=clock_timestamp() WHERE id=$1`, scope.VendorID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.BindApprovedCarrier(ctx, scope, input); !errors.Is(err, vendorqueue.ErrForbidden) {
		t.Fatalf("disabled vendor received historical command response: %v", err)
	}
	var count int
	if err := fulfillmentOwner.QueryRow(ctx, `SELECT count(*) FROM fulfillment.carrier_product_binding_authorizations WHERE binding_id=$1`, result.BindingID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("owner binding receipt count=%d err=%v", count, err)
	}
}
