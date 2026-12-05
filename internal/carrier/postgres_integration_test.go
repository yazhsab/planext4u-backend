//go:build integration

package carrier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

type fixtureCustodyVerifier struct{}

func (fixtureCustodyVerifier) VerifyPrepaidStandard(ctx context.Context, tx pgx.Tx, request CustodyRequest) (VerifiedCustody, error) {
	proof := VerifiedCustody{Request: request}
	scope := request.Scope
	err := tx.QueryRow(ctx, `SELECT * FROM carrier_test_authority.verify($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		scope.TenantID, scope.Country, scope.CustomerID, scope.VendorID, scope.OrderID, shipmentArg(scope.ShipmentID),
		request.ExpectedRevision, request.AuthorityID, request.GenerationID, request.ConsignmentReference).
		Scan(&proof.FulfillmentMode, &proof.OrderingState, &proof.PaymentID, &proof.PaymentMethod, &proof.PaymentState,
			&proof.Currency, &proof.OrderTotalMinor, &proof.CapturedMinor, &proof.WalletPoints, &proof.CashWalletMinor, &proof.AuthorizationHash)
	return proof, err
}

type fixtureCarrierPayment struct{}

func (fixtureCarrierPayment) Initialize(_ context.Context, input payment.ProviderInitialization) (payment.ProviderSession, error) {
	ref := "order_test_" + input.PaymentID
	return payment.ProviderSession{ProviderReference: ref, ClientHandoff: payment.ClientHandoff{
		Type: "RAZORPAY_CHECKOUT", PublicKey: "rzp_test_carrier_fixture", ProviderOrderID: ref}}, nil
}

type fixtureCarrierDispatch struct{}

func (fixtureCarrierDispatch) ValidateDispatch(context.Context, fulfillment.Actor, fulfillment.TaskSeed) error {
	return nil
}

func TestPostgresCarrierProductCustodyRequiresVerifiedSourceAndSignedLifecycle(t *testing.T) {
	const env = "CARRIER_PRODUCT_CUSTODY_DATABASE_TEST_URL"
	if dsn := os.Getenv(env); dsn != "" {
		target, err := url.Parse(dsn)
		if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") ||
			!strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("carrier custody fixture requires disposable local PostgreSQL")
		}
	}
	ctx, root := integrationfixture.DatabaseBeforeVersion(t, env, "fulfillment", 37)
	fulfillmentRuntime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_runtime")
	orderingRuntime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_ordering_runtime")
	paymentRuntime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_payment_runtime")
	var nanos atomic.Int64
	nanos.Store(time.Now().UTC().Truncate(time.Microsecond).UnixNano())
	clock := func() time.Time { return time.Unix(0, nanos.Load()).UTC() }
	advance := func(delta time.Duration) { nanos.Add(int64(delta)) }
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	// This disposable source bridge is deliberately separate from the custody
	// service. It joins actual Order and Payment sources and locks those rows
	// through commit. It stands in for the production cross-owner adapter.
	exec(`CREATE SCHEMA carrier_test_authority;
		CREATE TABLE carrier_test_authority.approved (
			tenant uuid NOT NULL,country text NOT NULL,shopper uuid NOT NULL,merchant uuid NOT NULL,order_id uuid NOT NULL,
			shipment uuid,revision bigint NOT NULL,authority text NOT NULL,generation uuid NOT NULL,consignment text NOT NULL,
			UNIQUE NULLS NOT DISTINCT (tenant,country,order_id,shipment,consignment));
		CREATE FUNCTION carrier_test_authority.verify(tenant uuid,country text,shopper uuid,merchant uuid,order_id uuid,
			shipment uuid,revision bigint,authority text,generation uuid,consignment text)
		RETURNS TABLE(mode text,ordering_state text,payment_id text,payment_method text,payment_state text,currency text,
			total bigint,captured bigint,wallet_points bigint,cash bigint,authorization_hash text)
		LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
		SELECT o.checkout_snapshot->>'fulfillment_mode',COALESCE(s.status,o.status),p.id::text,p.method,p.status,p.currency::text,
			(o.checkout_snapshot #>> '{total,amount_minor}')::bigint,p.amount_minor,
			(o.checkout_snapshot #>> '{wallet_applied,amount_minor}')::bigint,
			COALESCE((o.checkout_snapshot #>> '{cash_tender,amount,amount_minor}')::bigint,0),
			encode(sha256(convert_to(jsonb_build_array(to_jsonb(a),o.checkout_snapshot,p.id,p.provider_transaction_reference)::text,'UTF8')),'hex')
		FROM carrier_test_authority.approved a
		JOIN ordering.orders o ON (o.id,o.tenant_id,o.country,o.customer_identity_id)=(a.order_id,a.tenant,a.country,a.shopper)
		LEFT JOIN ordering.shipments s ON s.id=a.shipment AND (s.order_id,s.tenant_id,s.country,s.customer_identity_id,s.vendor_identity_id)
			=(o.id,a.tenant,a.country,a.shopper,a.merchant)
		JOIN payment.payments p ON p.id::text=o.checkout_snapshot->>'payment_id'
			AND (p.tenant_id,p.country,p.customer_identity_id)=(a.tenant,a.country,a.shopper)
		JOIN payment.hosted_capture_evidence c ON c.payment_id=p.id
		WHERE (a.tenant,a.country,a.shopper,a.merchant,a.order_id,a.revision,a.authority,a.generation,a.consignment)
			=($1,$2,$3,$4,$5,$7,$8,$9,$10) AND a.shipment IS NOT DISTINCT FROM $6
			AND COALESCE(s.revision,o.revision)=a.revision
			AND (s.id IS NOT NULL OR (a.shipment IS NULL AND NOT o.state_snapshot?'shipments'
				AND o.checkout_snapshot #>> '{lines,0,vendor_id}'=a.merchant::text))
		FOR SHARE OF a,o,p $$;
		REVOKE ALL ON FUNCTION carrier_test_authority.verify(uuid,text,uuid,uuid,uuid,uuid,bigint,text,uuid,text) FROM PUBLIC;
		GRANT USAGE ON SCHEMA carrier_test_authority TO planext4u_fulfillment_runtime;
		GRANT EXECUTE ON FUNCTION carrier_test_authority.verify(uuid,text,uuid,uuid,uuid,uuid,bigint,text,uuid,text) TO planext4u_fulfillment_runtime;`)
	carrierKey := []byte("disposable-carrier-key-never-used-externally")
	paymentKey := []byte("separate-disposable-hosted-payment-provider-key")
	tenant, shopper, vendorOne, vendorTwo := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	account := Authority{ID: "synthetic-carrier", GenerationID: uuid.NewString(), TenantID: tenant, Country: "IN", SigningKey: carrierKey}
	other := Authority{ID: account.ID, GenerationID: uuid.NewString(), TenantID: tenant, Country: "IN", SigningKey: []byte("different-carrier-generation-signing-key")}
	config := Config{Enabled: true, Authorities: []Authority{account, other}}
	service, err := New(config, fulfillmentRuntime, fixtureCustodyVerifier{}, clock)
	if err != nil {
		t.Fatal(err)
	}
	if err = service.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = New(config, fulfillmentRuntime, nil, clock); !errors.Is(err, ErrUnavailable) {
		t.Fatal("enabled runtime must have an independent custody verifier")
	}
	money := func(amount int64) order.Money { return order.Money{Currency: "INR", AmountMinor: amount} }
	key := func() string { return "carrier-fixture-" + uuid.NewString() }
	products, err := order.NewPostgresService(orderingRuntime, clock)
	if err != nil {
		t.Fatal(err)
	}
	payments, err := payment.NewPostgresService(paymentRuntime, clock,
		map[payment.Method][]byte{payment.MethodRazorpay: paymentKey},
		map[payment.Method]payment.ProviderInitializer{payment.MethodRazorpay: fixtureCarrierPayment{}})
	if err != nil {
		t.Fatal(err)
	}
	orderScope := order.Scope{TenantID: tenant, Country: "IN", CustomerID: shopper}
	paymentScope := payment.Scope{TenantID: tenant, Country: "IN", CustomerID: shopper}
	create := func(vendors ...string) (order.Order, payment.Payment) {
		t.Helper()
		var lines []order.LineSnapshot
		for _, vendor := range vendors {
			lines = append(lines, order.LineSnapshot{VariantID: uuid.NewString(), ItemID: uuid.NewString(), VendorID: vendor,
				ItemName: "Synthetic Product", VariantName: "Standard", Quantity: 1, UnitPrice: money(1200), LineTotal: money(1200),
				VendorTier: "STANDARD", CommercialRuleSource: "PLAN_DEFAULT"})
		}
		total := int64(1200 * len(vendors))
		paymentRef := "checkout-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
		pay, _, err := payments.CreateWithPayerBefore(ctx, paymentScope, key(), paymentRef, payment.MethodRazorpay,
			payment.Money{Currency: "INR", AmountMinor: total}, payment.Payer{Name: "Synthetic customer", Email: "carrier-customer@example.test"}, clock().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		value, _, err := products.Create(orderScope, key(), order.CheckoutSnapshot{FulfillmentMode: "STANDARD", CheckoutReference: paymentRef,
			CartRevision: 1, Lines: lines, Address: order.AddressSnapshot{AddressID: uuid.NewString(), Label: "Home", PostalCode: "600001", Locality: "Chennai"},
			Delivery: order.DeliverySnapshot{SlotID: uuid.NewString(), WindowStart: clock(), WindowEnd: clock().Add(time.Hour), Fee: money(0)},
			Subtotal: money(total), Total: money(total), Discount: money(0), Tax: money(0), Fees: money(0), ProductTax: money(0),
			ProductTaxTreatment: "INCLUSIVE", PlatformFee: money(0), PlatformFeeTax: money(0), DeliveryFee: money(0), MarketplaceCommission: money(0),
			WalletRedemptionLimit: money(0), WalletApplied: money(0), PricingPolicyVersion: "synthetic-v1", CommercialPolicyVersion: "synthetic-v1",
			ReservationID: uuid.NewString(), PaymentID: pay.ID, PaymentMethod: string(payment.MethodRazorpay)}, false)
		if err != nil || value.Status != order.StatusPendingPayment {
			t.Fatalf("create actual pending Product: %v", err)
		}
		return value, pay
	}
	makeReady := func(value order.Order, pay payment.Payment) order.Order {
		t.Helper()
		body := []byte(`{"event":"payment.captured","payload":{"payment":{"entity":{"id":"pay_` + pay.ID + `","order_id":"` + pay.ProviderReference +
			`","amount":` + strconv.FormatInt(pay.Amount.AmountMinor, 10) + `,"currency":"INR","status":"captured","notes":{"planext4u_payment_id":"` + pay.ID + `"}}}}}`)
		if _, _, err := payments.HandleProviderWebhook(payment.MethodRazorpay, payment.Sign(paymentKey, body), key(), body); err != nil {
			t.Fatal(err)
		}
		if count, err := payments.ProcessOutcomes(ctx, 1, func(_ context.Context, _ string, captured payment.Payment) error {
			if captured.ID != pay.ID || captured.Status != payment.StatusCaptured {
				return errors.New("unexpected signed payment outcome")
			}
			var updateErr error
			value, _, updateErr = products.Transition(orderScope, key(), value.ID, value.Revision, order.StatusPlaced, "PLATFORM", "Synthetic payment confirmed")
			return updateErr
		}); err != nil || count != 1 {
			t.Fatalf("actual payment outcome not acknowledged: count=%d err=%v", count, err)
		}
		if len(value.Shipments) == 0 {
			for _, target := range []order.Status{order.StatusAccepted, order.StatusPacking, order.StatusReadyForHandover} {
				var err error
				value, _, err = products.Transition(orderScope, key(), value.ID, value.Revision, target, "VENDOR", "Synthetic preparation")
				if err != nil {
					t.Fatal(err)
				}
			}
			return value
		}
		for _, shipment := range value.Shipments {
			for _, target := range []order.Status{order.StatusAccepted, order.StatusPacking, order.StatusReadyForHandover} {
				current, err := products.GetShipment(orderScope, value.ID, shipment.ID)
				if err != nil {
					t.Fatal(err)
				}
				value, _, err = products.TransitionShipment(orderScope, key(), value.ID, shipment.ID, current.Revision, target, "VENDOR", "Synthetic preparation")
				if err != nil {
					t.Fatal(err)
				}
			}
		}
		return value
	}
	approve := func(value order.Order, vendor, consignment string) CustodyRequest {
		t.Helper()
		revision, shipmentID := value.Revision, ""
		for _, s := range value.Shipments {
			if s.VendorID == vendor {
				revision, shipmentID = s.Revision, s.ID
			}
		}
		request := CustodyRequest{Scope: ShipmentScope{TenantID: tenant, Country: "IN", CustomerID: shopper, VendorID: vendor,
			OrderID: value.ID, ShipmentID: shipmentID}, ExpectedRevision: revision, AuthorityID: account.ID,
			GenerationID: account.GenerationID, ConsignmentReference: consignment}
		exec(`INSERT INTO carrier_test_authority.approved VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, tenant, "IN", shopper,
			vendor, value.ID, shipmentArg(shipmentID), revision, account.ID, account.GenerationID, consignment)
		return request
	}
	value, pay := create(vendorOne, vendorTwo)
	premature := approve(value, vendorOne, "unpaid-consignment")
	if _, err := service.Bind(ctx, premature); err == nil {
		t.Fatal("unpaid Product supplied carrier authority")
	}
	value = makeReady(value, pay)
	request := approve(value, vendorOne, "approved-consignment-one")
	bad := request
	bad.ConsignmentReference = "arbitrary-consignment"
	if _, err := service.Bind(ctx, bad); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unapproved consignment accepted: %v", err)
	}
	bad = request
	bad.ExpectedRevision--
	if _, err := service.Bind(ctx, bad); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale ordering revision accepted: %v", err)
	}
	bad = request
	bad.Scope.TenantID = uuid.NewString()
	if _, err := service.Bind(ctx, bad); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("foreign tenant accepted: %v", err)
	}

	platform, err := fulfillment.NewPostgresService(fulfillmentRuntime, clock)
	if err != nil {
		t.Fatal(err)
	}
	platform.SetDispatchAuthority(fixtureCarrierDispatch{})
	dispatch := fulfillment.Actor{TenantID: tenant, Country: "IN", Subject: uuid.NewString(), Roles: []string{"DISPATCH"}, MFAVerified: true}
	seed := func(request CustodyRequest) fulfillment.TaskSeed {
		return fulfillment.TaskSeed{ID: uuid.NewString(), OrderID: request.Scope.OrderID, ShipmentID: request.Scope.ShipmentID,
			OrderType: "PRODUCT", RegionID: "CHENNAI", TerritoryID: uuid.NewString(), ZoneID: "600001", DistanceMeters: 500,
			Pickup:  fulfillment.Stop{Label: "Synthetic pickup", AddressToken: "pickup_token", Point: fulfillment.Point{Latitude: 13.0827, Longitude: 80.2707}},
			Dropoff: fulfillment.Stop{Label: "Synthetic dropoff", AddressToken: "dropoff_token", Point: fulfillment.Point{Latitude: 13.083, Longitude: 80.271}},
			Earning: fulfillment.Money{AmountMinor: 3000, Currency: "INR"}, DeliveryOTP: "123456", CustomerID: shopper, CounterpartyID: request.Scope.VendorID}
	}
	// Force a SERIALIZABLE snapshot before the carrier claim commits. The
	// unique family claim must still deny a stale platform insert afterward.
	stale, err := root.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		t.Fatal(err)
	}
	defer stale.Rollback(ctx)
	var count int
	if err = stale.QueryRow(ctx, `SELECT count(*) FROM fulfillment.product_delivery_custody`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	bound, err := service.Bind(ctx, request)
	if err != nil || bound.State != StateBound || bound.BindingID == "" {
		t.Fatalf("valid exact source binding: %v", err)
	}
	if _, err := stale.Exec(ctx, `INSERT INTO fulfillment.delivery_tasks(id,tenant_id,country,order_id,order_type,region_id,
		territory_id,zone_id,revision,status,pickup,dropoff,distance_meters,earning_minor,currency,delivery_otp_digest,updated_at,shipment_id)
		VALUES($1,$2,'IN',$3,'PRODUCT','fixture','fixture','600001',1,'READY_FOR_DISPATCH','{}','{}',100,100,'INR',decode('01','hex'),$4,$5)`,
		uuid.NewString(), tenant, request.Scope.OrderID, clock(), request.Scope.ShipmentID); err == nil {
		t.Fatal("stale platform transaction escaped carrier custody")
	}
	if err = stale.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if again, err := service.Bind(ctx, request); err != nil || !again.Replayed || again.BindingID != bound.BindingID {
		t.Fatalf("binding replay did not return the same authority: %v", err)
	}
	sibling := approve(value, vendorTwo, "approved-consignment-two")
	if _, err := platform.SeedTask(dispatch, seed(sibling)); err == nil {
		t.Fatal("platform sibling can coexist with a carrier binding")
	}
	wrongReuse := approve(value, vendorTwo, request.ConsignmentReference)
	if _, err := service.Bind(ctx, wrongReuse); !errors.Is(err, ErrConflict) {
		t.Fatalf("same carrier consignment reused for sibling: %v", err)
	}
	otherBound, err := service.Bind(ctx, sibling)
	if err != nil || otherBound.BindingID == bound.BindingID {
		t.Fatalf("independent scoped consignment not bound: %v", err)
	}
	standard, standardPay := create(vendorOne)
	standard = makeReady(standard, standardPay)
	platformFirst := approve(standard, vendorOne, "platform-before-carrier")
	if _, err = platform.SeedTask(dispatch, seed(platformFirst)); err != nil {
		t.Fatalf("existing STANDARD serializable platform seed regressed: %v", err)
	}
	if _, err = service.Bind(ctx, platformFirst); !errors.Is(err, ErrConflict) {
		t.Fatalf("carrier binding ignored existing platform task: %v", err)
	}

	requestHTTP := func(authority Authority, issued time.Time, body []byte, signature string, want int) Status {
		t.Helper()
		issue := issued.Format(time.RFC3339Nano)
		if signature == "" {
			signature = SignCallback(authority.SigningKey, authority.ID, authority.GenerationID, issue, body)
		}
		req := httptest.NewRequest(http.MethodPost, "/internal/carrier/callbacks/"+authority.ID+"/"+authority.GenerationID, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-P4U-Carrier-Issued-At", issue)
		req.Header.Set("X-P4U-Carrier-Signature", signature)
		response := httptest.NewRecorder()
		service.CallbackHandler().ServeHTTP(response, req)
		if response.Code != want || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("carrier callback HTTP status=%d want %d", response.Code, want)
		}
		var result Status
		if want == http.StatusOK {
			if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || bytes.Contains(response.Body.Bytes(), []byte("consignment")) ||
				bytes.Contains(response.Body.Bytes(), []byte("proof")) {
				t.Fatalf("callback exposed unneeded provider data: %v", err)
			}
		}
		return result
	}
	encode := func(e Event) []byte {
		t.Helper()
		body, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	advance(time.Second)
	accepted := Event{BindingID: bound.BindingID, ConsignmentReference: request.ConsignmentReference,
		EventID: "custody-received-1", Sequence: 1, Stage: StageCustodyAccepted, OccurredAt: clock().Format(time.RFC3339Nano)}
	body := encode(accepted)
	requestHTTP(account, clock().Add(-6*time.Minute), body, "", http.StatusUnauthorized)
	requestHTTP(account, clock().Add(time.Minute), body, "", http.StatusUnauthorized)
	requestHTTP(account, clock(), body, strings.Repeat("0", 64), http.StatusUnauthorized)
	requestHTTP(other, clock(), body, "", http.StatusNotFound)
	requestHTTP(account, clock(), bytes.Repeat([]byte("x"), maxCallbackBytes+1), "", http.StatusRequestEntityTooLarge)
	changed := accepted
	changed.ConsignmentReference = sibling.ConsignmentReference
	requestHTTP(account, clock(), encode(changed), "", http.StatusNotFound)
	changed = accepted
	changed.Sequence = 2
	requestHTTP(account, clock(), encode(changed), "", http.StatusConflict)
	if got := requestHTTP(account, clock(), body, "", http.StatusOK); got.State != StateInCustody || got.Replayed {
		t.Fatal("first signed custody event did not create its observation")
	}
	advance(6 * time.Minute)
	service, err = New(config, fulfillmentRuntime, fixtureCustodyVerifier{}, clock)
	if err != nil {
		t.Fatal(err)
	}
	if got := requestHTTP(account, clock(), body, "", http.StatusOK); got.State != StateInCustody || !got.Replayed {
		t.Fatal("freshly signed identical historical callback did not recover after restart")
	}
	changed = accepted
	changed.BindingID, changed.ConsignmentReference = otherBound.BindingID, sibling.ConsignmentReference
	changed.OccurredAt = clock().Format(time.RFC3339Nano)
	requestHTTP(account, clock(), encode(changed), "", http.StatusConflict)
	advance(time.Second)
	delivered := Event{BindingID: bound.BindingID, ConsignmentReference: request.ConsignmentReference,
		EventID: "delivery-verified-2", Sequence: 2, Stage: StageDelivered, OccurredAt: clock().Format(time.RFC3339Nano),
		ProofReference: "exact-carrier-pod", ProofSHA256: strings.Repeat("a", 64)}
	if got := requestHTTP(account, clock(), encode(delivered), "", http.StatusOK); got.State != StateAwaitingOrderingAck {
		t.Fatal("provider delivery was not held for an independent Ordering acknowledgement")
	}
	if got, err := service.ReadStatus(ctx, request.Scope); err != nil || got.State != StateAwaitingOrderingAck {
		t.Fatalf("read status must remain pending Ordering acknowledgement: %v", err)
	}
	if orderValue, err := products.Get(orderScope, value.ID); err != nil || orderValue.Status != order.StatusReadyForHandover {
		t.Fatal("an unacknowledged provider observation advanced Ordering")
	}
	changed = delivered
	changed.ProofSHA256 = strings.Repeat("b", 64)
	requestHTTP(account, clock(), encode(changed), "", http.StatusConflict)
	advance(time.Second)
	changed = delivered
	changed.EventID, changed.Sequence, changed.Stage = "carrier-exception-3", 3, StageException
	changed.ProofReference, changed.ProofSHA256 = "", ""
	changed.OccurredAt = clock().Format(time.RFC3339Nano)
	if got := requestHTTP(account, clock(), encode(changed), "", http.StatusOK); got.State != StateException {
		t.Fatal("exact carrier exception did not block pending delivery")
	}
	delivered.EventID, delivered.Sequence, delivered.OccurredAt = "delivery-after-terminal", 4, clock().Format(time.RFC3339Nano)
	requestHTTP(account, clock(), encode(delivered), "", http.StatusConflict)
	if err = root.QueryRow(ctx, `SELECT count(*) FROM fulfillment.carrier_product_events WHERE binding_id=$1`, bound.BindingID).Scan(&count); err != nil || count != 3 {
		t.Fatalf("retries or denials changed the append-only event count: %d %v", count, err)
	}
	foreignScope := request.Scope
	foreignScope.CustomerID = uuid.NewString()
	if _, err := service.ReadStatus(ctx, foreignScope); !errors.Is(err, ErrNotFound) {
		t.Fatalf("scoped reader returned a foreign order: %v", err)
	}
	if _, err := fulfillmentRuntime.Exec(ctx, `DELETE FROM fulfillment.carrier_product_events WHERE binding_id=$1`, bound.BindingID); err == nil {
		t.Fatal("runtime can delete custody evidence")
	}
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	down, err := os.ReadFile(filepath.Join(migrationRoot, "fulfillment", "000032_carrier_product_custody.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	reverse, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer reverse.Rollback(ctx)
	if _, err = reverse.Exec(ctx, string(down)); err == nil || !strings.Contains(err.Error(), "cannot discard carrier Product custody evidence") {
		t.Fatalf("downgrade could destroy durable carrier custody: %v", err)
	}
}
