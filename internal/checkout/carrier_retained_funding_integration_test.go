//go:build integration

package checkout

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/carrier"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/vendorqueue"
)

type carrierCheckoutTestOptions struct {
	rollbackRace   bool
	quoteTTL       time.Duration
	adminClock     func() time.Time
	configureCart  func(*pgPlaceFixture)
	afterDelivery  func(*testing.T, carrierCheckoutTestContext)
	beforeApproval func(*testing.T, context.Context, *pgxpool.Pool, *pgPlaceFixture, order.Order) order.Order
}
type carrierCheckoutTestContext struct {
	ctx                      context.Context
	root, transaction, owner *pgxpool.Pool
	f                        *pgPlaceFixture
	delivered                order.Order
	payment                  payment.Payment
	originalProof            string
	generation               carrier.ProviderGeneration
	binder                   *carrier.Binder
	bindings                 *vendorqueue.CarrierBindingService
	operations               *adminops.PostgresService
	maker, reviewer          adminops.Principal
	listener                 *carrier.DeliveryAttester
	callbackKey              []byte
	nanosecondClock          bool
	handoff                  func(order.Shipment, string) carrier.Status
}

var carrierRetainedMigrations = []struct{ owner, name string }{
	{"commerce", "000028_carrier_retained_funding"},
	{"payment", "000023_carrier_retained_funding"},
	{"ordering", "000030_carrier_retained_funding"},
	{"fulfillment", "000041_carrier_retained_funding"},
	{"wallet", "000017_carrier_retained_funding"},
}

func TestPostgresCarrierRetainedFundingPreservesUnaffectedMerchantAfterActualRefunds(t *testing.T) {
	for _, mode := range []struct {
		name         string
		points, cash int64
	}{
		{"hosted", 0, 0}, {"points-hosted", 400, 0}, {"cash-hosted", 0, 8000},
		{"points-cash-hosted", 400, 8000}, {"points", 30000, 0}, {"cash", 0, 30000}, {"points-cash", 400, 29600},
	} {
		for _, boundBefore := range []bool{false, true} {
			when := "refund-before-binding"
			if boundBefore {
				when = "refund-after-binding"
			}
			t.Run(mode.name+"/"+when, func(t *testing.T) {
				testGovernedCarrierCheckout(t, "CARRIER_RETAINED_FUNDING_DATABASE_TEST_URL", mode.points, mode.cash, true,
					carrierCheckoutTestOptions{afterDelivery: func(t *testing.T, c carrierCheckoutTestContext) {
						testCarrierRefundedSibling(t, c, boundBefore)
					}})
			})
		}
	}
	for _, bindBefore := range []bool{false, true} {
		t.Run(fmt.Sprintf("full-provider-refund-with-unaffected-cash-funded-merchant/%t", bindBefore), func(t *testing.T) {
			testGovernedCarrierCheckout(t, "CARRIER_RETAINED_FUNDING_DATABASE_TEST_URL", 0, 29999, true,
				carrierCheckoutTestOptions{configureCart: func(f *pgPlaceFixture) {
					if f.cart.value.Items[0].VariantID < f.cart.value.Items[1].VariantID {
						f.cart.value.Items[0].VariantID, f.cart.value.Items[1].VariantID = f.cart.value.Items[1].VariantID, f.cart.value.Items[0].VariantID
					}
				}, afterDelivery: func(t *testing.T, c carrierCheckoutTestContext) { testCarrierRefundedSibling(t, c, bindBefore) }})
		})
	}
	for _, cash := range []int64{0, 8000} {
		t.Run(fmt.Sprintf("nanosecond-original-return-history/%d", cash), func(t *testing.T) {
			testGovernedCarrierCheckout(t, "CARRIER_RETAINED_FUNDING_DATABASE_TEST_URL", 0, cash, true,
				carrierCheckoutTestOptions{afterDelivery: func(t *testing.T, c carrierCheckoutTestContext) {
					c.nanosecondClock = true
					testCarrierRefundedSibling(t, c, false)
				}})
		})
	}
	t.Run("cumulative-odd-minor-and-point-rounding", func(t *testing.T) {
		testGovernedCarrierCheckout(t, "CARRIER_RETAINED_FUNDING_DATABASE_TEST_URL", 401, 8001, true,
			carrierCheckoutTestOptions{configureCart: func(f *pgPlaceFixture) {
				var total int64
				for i := range f.cart.value.Items {
					f.cart.value.Items[i].UnitPrice.AmountMinor = 10001
					f.cart.value.Items[i].LineTotal.AmountMinor = 10001 * int64(f.cart.value.Items[i].Quantity)
					total += f.cart.value.Items[i].LineTotal.AmountMinor
				}
				f.cart.value.Subtotal.AmountMinor = total
				f.cart.value.Total = f.cart.value.Subtotal
			}, afterDelivery: func(t *testing.T, c carrierCheckoutTestContext) { testCarrierRefundedSibling(t, c, false) }})
	})
}

func testCarrierRefundedSibling(t *testing.T, c carrierCheckoutTestContext, bindBefore bool, ackRace ...bool) {
	t.Helper()
	ctx, f := c.ctx, c.f
	key := func() string { return "retained-carrier-" + uuid.NewString() }
	tick := func() {
		// Use the database clock for this fixture's server audit times. A
		// separately tested Mac/VM clock difference must not make otherwise
		// settled source rows appear to come from the future.
		var stamp time.Time
		if err := c.root.QueryRow(c.ctx, `SELECT clock_timestamp()`).Scan(&stamp); err != nil {
			t.Fatal(err)
		}
		stamp = stamp.UTC().Truncate(time.Microsecond)
		if c.nanosecondClock {
			stamp = stamp.Add(999 * time.Nanosecond)
		}
		f.now.Store(stamp.UnixNano())
	}
	current := c.delivered
	var target, returned order.Shipment
	for _, part := range current.Shipments {
		if part.Status == order.StatusPlaced {
			target = part
		} else {
			returned = part
		}
	}
	if target.ID == "" || returned.ID == "" {
		t.Fatal("two independent carrier merchants are required")
	}
	for _, stage := range []order.Status{order.StatusAccepted, order.StatusPacking, order.StatusReadyForHandover} {
		tick()
		updated, _, err := f.orders.TransitionShipment(orderScope(f.scope), key(), current.ID, target.ID, target.Revision, stage, "VENDOR", "Unaffected merchant packed original purchase")
		if err != nil {
			t.Fatal(err)
		}
		current = updated
		target, _ = order.FindVendorShipment(current, target.VendorID)
	}
	const proofSQL = `SELECT capture_sha256,funding_version FROM ordering.verify_carrier_shipment_funding($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`
	args := []any{f.scope.TenantID, f.scope.Country, f.scope.CustomerID, current.ID, target.ID, c.payment.ID, c.payment.OrderReference, string(c.payment.Method), c.payment.Amount.AmountMinor, c.payment.Amount.Currency}
	proof := func(want bool) {
		t.Helper()
		var hash, version string
		err := c.owner.QueryRow(ctx, proofSQL, args...).Scan(&hash, &version)
		if !want {
			if err == nil {
				t.Fatal("unrecognized or pending refund permitted custody")
			}
			return
		}
		if err != nil || hash != c.originalProof {
			t.Fatalf("retained proof changed original funding: version=%s error=%v", version, err)
		}
	}
	proof(true)
	var bound carrier.Status
	if bindBefore {
		bound = testBindRetainedCarrier(t, c, current.ID, target)
	}
	for unit := 0; unit < returned.Lines[0].Quantity; unit++ {
		tick()
		requested, _, err := f.orders.RequestReturn(orderScope(f.scope), key(), current.ID, current.Revision,
			[]order.ReturnLine{{VariantID: returned.Lines[0].VariantID, Quantity: 1}}, "Verified original purchased unit returned")
		if err != nil {
			t.Fatal(err)
		}
		tick()
		result, _, err := f.service.ApproveReturn(ctx, f.scope, key(), requested.ID, requested.Revision, "Independent returned goods inspection")
		if err != nil {
			t.Fatal(err)
		}
		proof(false)
		if result.Pending {
			allocation, err := f.payments.GetRefundAllocation(ctx, paymentScope(f.scope), c.payment.ID, "return-"+result.Order.Return.ID)
			if err != nil {
				t.Fatal(err)
			}
			tick()
			captured, err := f.payments.Get(paymentScope(f.scope), c.payment.ID)
			if err != nil {
				t.Fatalf("reload native captured payment before refund: %v", err)
			}
			applyCashRefundEvent(t, f, captured, allocation.ProviderRefundReference, allocation.Amount.AmountMinor)
			tick()
			if _, err := f.payments.ProcessOutcomes(ctx, 10, f.service.ApplyProviderOutcome); err != nil {
				t.Fatal(err)
			}
		}
		tick()
		if count, err := f.service.RecoverReturns(ctx, 10); err != nil || count != 1 {
			t.Fatalf("actual completed return recovery: %d %v", count, err)
		}
		current, err = f.orders.Get(orderScope(f.scope), current.ID)
		if err != nil || current.Return.Status != order.StatusRefunded {
			t.Fatalf("actual return is incomplete: %v", err)
		}
		proof(true)
		testRetainedTermsOracle(t, c, current, target.ID)
	}
	if c.payment.Amount.AmountMinor == 1 && current.Snapshot.CashTender != nil && current.Snapshot.CashTender.Amount.AmountMinor == 29999 {
		paid, err := f.payments.Get(paymentScope(f.scope), c.payment.ID)
		if err != nil || paid.Status != payment.StatusRefunded || target.AmountDue.AmountMinor != 0 {
			t.Fatalf("full provider refund fixture did not exercise a cash-funded unaffected merchant: %v", err)
		}
	}
	testRetainedFundingFaults(t, c, current, args)
	if !bindBefore {
		bound = testBindRetainedCarrier(t, c, current.ID, target)
	}
	var savedHash, savedVersion string
	if err := c.root.QueryRow(ctx, `SELECT capture_sha256,funding_version FROM fulfillment.carrier_product_binding_authorizations WHERE binding_id=$1`, bound.BindingID).Scan(&savedHash, &savedVersion); err != nil || savedHash != c.originalProof || (!bindBefore && savedVersion != "retained-funding-v1") {
		t.Fatalf("binding lost immutable purchase funding: %s %v", savedVersion, err)
	}
	const consignmentPrefix = "retained-independent-"
	for i, stage := range []string{carrier.StageCustodyAccepted, carrier.StageInTransit, carrier.StageDelivered} {
		var observed time.Time
		if err := c.root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&observed); err != nil {
			t.Fatal(err)
		}
		stamp := observed.UTC().Format(time.RFC3339Nano)
		event := carrier.Event{BindingID: bound.BindingID, ConsignmentReference: consignmentPrefix + target.ID, EventID: "retained-" + uuid.NewString(), Sequence: int64(i + 1), Stage: stage, OccurredAt: stamp}
		if stage == carrier.StageDelivered {
			event.ProofReference = "verified-retained-delivery"
			event.ProofSHA256 = strings.Repeat("c", 64)
		}
		raw, _ := json.Marshal(event)
		signed := carrier.SignedCallback{AuthorityID: c.generation.AuthorityID, GenerationID: c.generation.GenerationID, IssuedAt: stamp,
			Signature: carrier.SignCallback(c.callbackKey, c.generation.AuthorityID, c.generation.GenerationID, stamp, raw), Body: raw}
		if _, err := c.listener.RecordCallback(ctx, signed); err != nil {
			t.Fatalf("second merchant callback %s for %s: %v", stage, bound.BindingID, err)
		}
	}
	fresh, err := order.NewPostgresService(c.transaction, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	ack, err := order.NewPostgresCarrierDeliveryAcknowledger(fresh, c.binder)
	if err != nil {
		t.Fatal(err)
	}
	recoverDelivery := func() (order.CarrierRecoveryPage, error) {
		return ack.RecoverPage(ctx, order.CarrierRecoveryScope{TenantID: f.scope.TenantID, Country: f.scope.Country, AuthorityID: c.generation.AuthorityID, GenerationID: c.generation.GenerationID}, "", 10)
	}
	var page order.CarrierRecoveryPage
	if len(ackRace) == 1 && ackRace[0] {
		page, err = testRetainedAckDownRace(t, c, recoverDelivery)
	} else {
		page, err = recoverDelivery()
	}
	if err != nil || page.Acknowledged != 1 {
		t.Fatalf("fresh worker failed refund-aware delivery recovery: %+v %v", page, err)
	}
	delivered, err := fresh.Get(orderScope(f.scope), current.ID)
	if err != nil {
		t.Fatal(err)
	}
	actual, _ := order.FindVendorShipment(delivered, target.VendorID)
	if actual.Status != order.StatusDeliveredPendingConfirmation || delivered.Return.Status != order.StatusRefunded || len(delivered.Returns) != len(current.Returns) {
		t.Fatal("unaffected delivery changed completed sibling returns")
	}
	var notifications, riderTasks int
	if err := c.root.QueryRow(ctx, `SELECT (SELECT count(*) FROM ordering.notification_intents WHERE order_id=$1 AND order_revision=$2),
        (SELECT count(*) FROM fulfillment.delivery_tasks WHERE order_id=$1)`, current.ID, delivered.Revision).Scan(&notifications, &riderTasks); err != nil || notifications != 1 || riderTasks != 0 {
		t.Fatalf("retained carrier side effects: notifications=%d riderTasks=%d error=%v", notifications, riderTasks, err)
	}
	var version string
	if err := c.root.QueryRow(ctx, `SELECT funding_version FROM ordering.carrier_delivery_acknowledgments WHERE binding_id=$1`, bound.BindingID).Scan(&version); err != nil || version != "retained-funding-v1" {
		t.Fatalf("ACK omitted retained eligibility history: %s %v", version, err)
	}
	for _, m := range carrierRetainedMigrations {
		raw, err := os.ReadFile(filepath.Join("../../migrations", m.owner, m.name+".down.sql"))
		if err != nil {
			t.Fatal(err)
		}
		tx, err := c.root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, failure := tx.Exec(ctx, string(raw))
		tx.Rollback(ctx)
		if failure == nil || !strings.Contains(failure.Error(), "roll-forward repair") {
			t.Fatalf("%s discarded retained funding history: %v", m.owner, failure)
		}
	}
	again, err := ack.RecoverPage(ctx, order.CarrierRecoveryScope{TenantID: f.scope.TenantID, Country: f.scope.Country, AuthorityID: c.generation.AuthorityID, GenerationID: c.generation.GenerationID}, "", 10)
	if err != nil || again.Acknowledged != 0 {
		t.Fatal("delivery replay duplicated an acknowledgment", again, err)
	}
	t.Log("actual sequential sibling refunds preserved original funding, signed merchant handoff and fresh-worker carrier delivery")
}

func testBindRetainedCarrier(t *testing.T, c carrierCheckoutTestContext, orderID string, part order.Shipment) carrier.Status {
	t.Helper()
	ctx, f := c.ctx, c.f
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := c.root.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,clock_timestamp()) ON CONFLICT DO NOTHING`, part.VendorID, f.scope.TenantID)
	exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at) VALUES($1,'VENDOR',clock_timestamp()) ON CONFLICT DO NOTHING`, part.VendorID)
	exec(`INSERT INTO supply.vendor_applications(id,tenant_id,country,vendor_identity_id,revision,status,business_name,business_type,contact_name,verified,created_at,updated_at)
        VALUES(gen_random_uuid(),$1,'IN',$2,1,'APPROVED','Synthetic independent merchant','PRODUCT','Synthetic contact',true,clock_timestamp(),clock_timestamp()) ON CONFLICT DO NOTHING`, f.scope.TenantID, part.VendorID)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(pub)
	record := strings.Repeat("d", 64)
	consignment := "retained-independent-" + part.ID
	request := carrier.CustodyRequest{Scope: carrier.ShipmentScope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID, VendorID: part.VendorID, OrderID: orderID, ShipmentID: part.ID},
		ExpectedRevision: part.Revision, AuthorityID: c.generation.AuthorityID, GenerationID: c.generation.GenerationID, ConsignmentReference: consignment}
	now := time.Now().UTC().Truncate(time.Microsecond)
	raw, _ := json.Marshal(carrier.ConsignmentEvidencePayload{Kind: carrier.VerifiedProductConsignment, TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID,
		VendorID: part.VendorID, OrderID: orderID, ShipmentID: part.ID, OrderingRevision: part.Revision, AuthorityID: c.generation.AuthorityID, GenerationID: c.generation.GenerationID,
		ConsignmentReference: consignment, EvidenceReference: "verified-sibling-consignment", ProviderRecordSHA256: record, IssuedAt: now.Add(-time.Second).Format(time.RFC3339Nano), ExpiresAt: now.Add(2 * time.Minute).Format(time.RFC3339Nano)})
	pool := integrationfixture.RuntimePool(t, ctx, c.root, carrier.ConsignmentVerifierRole)
	verifier, err := carrier.NewConsignmentObservationService(carrier.ConsignmentEvidenceConfig{Enabled: true, Authorities: []carrier.ConsignmentEvidenceAuthority{{ID: c.generation.AuthorityID, GenerationID: c.generation.GenerationID, TenantID: f.scope.TenantID, Country: "IN", VendorID: part.VendorID, VerificationKey: pub}}}, pool, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifier.Record(ctx, request, carrier.SignedConsignmentEvidence{AuthorityID: c.generation.AuthorityID, GenerationID: c.generation.GenerationID, Body: raw, Signature: hex.EncodeToString(ed25519.Sign(priv, carrier.ConsignmentEvidenceSigningBytes(c.generation.AuthorityID, c.generation.GenerationID, raw)))}); err != nil {
		t.Fatalf("second merchant consignment observation: %v", err)
	}
	change, err := c.operations.Submit(c.maker, adminops.Command{Domain: adminops.DomainOrder, Action: adminops.ActionApproveCarrierConsignment, TargetID: orderID, Reason: "Independently verify unaffected merchant carrier consignment", CorrelationID: uuid.NewString(),
		Payload: map[string]any{"customer_id": f.scope.CustomerID, "vendor_id": part.VendorID, "shipment_id": part.ID, "ordering_revision": part.Revision, "authority_id": c.generation.AuthorityID, "generation_id": c.generation.GenerationID, "consignment_reference": consignment, "provider_record_sha256": record, "verification_key_sha256": hex.EncodeToString(hash[:])}})
	if err != nil {
		t.Fatal(err)
	}
	if result, err := c.operations.Approve(c.reviewer, change.ID, change.Revision); err != nil || result.Status != adminops.StatusExecuted {
		t.Fatalf("independent retained consignment approval: %v", err)
	}
	var approval string
	if err := c.root.QueryRow(ctx, `SELECT approval_id::text FROM ordering.carrier_consignment_governance_receipts WHERE change_id=$1`, change.ID).Scan(&approval); err != nil {
		t.Fatal(err)
	}
	return c.handoff(part, approval)
}

func testRetainedFundingFaults(t *testing.T, c carrierCheckoutTestContext, current order.Order, args []any) {
	t.Helper()
	faults := []struct {
		name, sql string
		args      []any
	}{
		{"missing compensation", `UPDATE ordering.return_compensations SET completed_at=NULL WHERE order_id=$1`, []any{current.ID}},
		{"changed public history", `UPDATE ordering.orders SET state_snapshot=state_snapshot-'returns' WHERE id=$1`, []any{current.ID}},
	}
	var target order.Shipment
	for _, part := range current.Shipments {
		if part.Status == order.StatusReadyForHandover {
			target = part
		}
	}
	faults = append(faults, struct {
		name, sql string
		args      []any
	}{"return belongs to target merchant", `WITH changed AS (
        UPDATE ordering.return_cases SET lines=jsonb_build_array(jsonb_build_object('variant_id',$2::text,'quantity',1)) WHERE id=$3 RETURNING id,lines)
        UPDATE ordering.orders o SET state_snapshot=jsonb_set(jsonb_set(o.state_snapshot,'{return,lines}',c.lines),'{returns}',
            (SELECT jsonb_agg(CASE WHEN x->>'id'=c.id::text THEN jsonb_set(x,'{lines}',c.lines) ELSE x END ORDER BY n)
             FROM jsonb_array_elements(o.state_snapshot->'returns') WITH ORDINALITY AS a(x,n))) FROM changed c WHERE o.id=$1`,
		[]any{current.ID, target.Lines[0].VariantID, current.Return.ID}})
	if current.Snapshot.Total.AmountMinor > 0 {
		faults = append(faults,
			struct {
				name, sql string
				args      []any
			}{"changed provider amount", `UPDATE payment.refund_allocations SET amount_minor=amount_minor+1 WHERE payment_id=$1`, []any{c.payment.ID}},
			struct {
				name, sql string
				args      []any
			}{"pending provider refund", `UPDATE payment.refund_allocations SET status='REFUND_SUBMITTED' WHERE payment_id=$1`, []any{c.payment.ID}},
			struct {
				name, sql string
				args      []any
			}{"changed provider request", `UPDATE payment.refund_allocations SET request_fingerprint=repeat('0',64) WHERE payment_id=$1`, []any{c.payment.ID}})
	}
	if current.Snapshot.WalletApplied.AmountMinor > 0 {
		faults = append(faults,
			struct {
				name, sql string
				args      []any
			}{"changed point source", `UPDATE wallet.ledger_entries SET source_reference='unknown-return' WHERE reverses_entry_id=(SELECT wallet_debit_id FROM commerce.checkout_processes WHERE order_id=$1)`, []any{current.ID}},
			struct {
				name, sql string
				args      []any
			}{"changed point allocation", `UPDATE wallet.debit_allocations SET refunded_points=refunded_points-1 WHERE debit_entry_id=(SELECT wallet_debit_id FROM commerce.checkout_processes WHERE order_id=$1) AND refunded_points>0`, []any{current.ID}})
	}
	if current.Snapshot.CashTender != nil {
		faults = append(faults,
			struct {
				name, sql string
				args      []any
			}{"changed cash request", `UPDATE wallet.cash_commands SET fingerprint=repeat('0',64) WHERE result->>'debit_entry_id'=$1`, []any{current.Snapshot.CashTender.DebitID}},
			struct {
				name, sql string
				args      []any
			}{"changed cash receipt", `UPDATE wallet.cash_ledger_entries SET source_reference='unknown-return' WHERE debit_entry_id=$1`, []any{current.Snapshot.CashTender.DebitID}})
	}
	for _, fault := range faults {
		t.Run(fault.name, func(t *testing.T) {
			tx, err := c.root.Begin(c.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(c.ctx)
			tag, err := tx.Exec(c.ctx, fault.sql, fault.args...)
			if err != nil || tag.RowsAffected() == 0 {
				t.Fatalf("fault did not affect an actual refund: %v", err)
			}
			if _, err := tx.Exec(c.ctx, `SET LOCAL ROLE planext4u_fulfillment_owner`); err != nil {
				t.Fatal(err)
			}
			var count int
			err = tx.QueryRow(c.ctx, `SELECT count(*) FROM ordering.verify_carrier_shipment_funding($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, args...).Scan(&count)
			if err != nil || count != 0 {
				t.Fatalf("%s was accepted: %d %v", fault.name, count, err)
			}
		})
	}
}

func TestPostgresCarrierRetainedFundingRequiresCompleteOwnerCohort(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "CARRIER_RETAINED_READINESS_DATABASE_TEST_URL")
	check := func(t *testing.T, q interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	}, want bool) {
		t.Helper()
		var binder, approvals, exists bool
		if err := q.QueryRow(ctx, `SELECT fulfillment.carrier_checkout_funding_ready(),to_regprocedure('ordering.carrier_retained_funding_ready()') IS NOT NULL`).Scan(&binder, &exists); err != nil {
			t.Fatal(err)
		}
		if exists {
			if err := q.QueryRow(ctx, `SELECT ordering.carrier_retained_funding_ready()`).Scan(&approvals); err != nil {
				t.Fatal(err)
			}
		}
		if binder != want || approvals != want {
			t.Fatalf("complete retained cohort readiness: binding=%t approval=%t expected=%t", binder, approvals, want)
		}
	}
	check(t, root, true)
	for _, schema := range []string{"ordering", "wallet"} {
		var valid bool
		err := root.QueryRow(ctx, "SELECT "+schema+".carrier_retained_receipt_time('2026-11-07T08:00:00.123456999Z')='2026-11-07T08:00:00.123456Z'::timestamptz AND "+schema+".carrier_retained_receipt_time('2026-11-07T13:30:00.123456999+05:30')='2026-11-07T08:00:00.123456Z'::timestamptz AND "+schema+".carrier_retained_receipt_time('invalid') IS NULL").Scan(&valid)
		if err != nil || !valid {
			t.Fatalf("%s does not match pgx timestamp precision: %v", schema, err)
		}
	}
	var excess int
	err := root.QueryRow(ctx, `SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace
        WHERE n.nspname IN ('ordering','wallet','payment','commerce','fulfillment')
        AND p.proname IN ('carrier_retained_receipt_time','carrier_retained_refund_terms','carrier_retained_integer','verify_carrier_shipment_funding',
            'verify_carrier_retained_points_debit','verify_carrier_retained_cash_debit','verify_carrier_retained_product_capture',
            'verify_carrier_retained_checkout_payment','verify_carrier_checkout_retained_funding','carrier_retained_funding_used','carrier_retained_ack_used')
        AND has_function_privilege('planext4u_transaction_runtime',p.oid,'EXECUTE')`).Scan(&excess)
	if err != nil || excess != 0 {
		t.Fatalf("ordinary Transaction acquired private retained funding authority: %d %v", excess, err)
	}
	for _, m := range carrierRetainedMigrations {
		t.Run("down-up-"+m.owner, func(t *testing.T) {
			tx, err := root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			for _, direction := range []string{"down", "up"} {
				raw, err := os.ReadFile(filepath.Join("../../migrations", m.owner, m.name+"."+direction+".sql"))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := tx.Exec(ctx, string(raw)); err != nil {
					t.Fatalf("%s %s: %v", m.owner, direction, err)
				}
				check(t, tx, direction == "up")
			}
		})
	}
	for _, grant := range []struct{ object, grantee string }{
		{"commerce.verify_carrier_checkout_retained_funding(uuid,text,uuid,uuid,jsonb,uuid)", "planext4u_ordering_owner"},
		{"commerce.carrier_retained_funding_ready()", "planext4u_ordering_owner"},
		{"ordering.carrier_retained_refund_terms(uuid,text,uuid,uuid,uuid,jsonb)", "planext4u_commerce_owner"},
		{"wallet.verify_carrier_retained_points_debit(uuid,text,uuid,uuid,text,uuid,bigint,timestamptz,timestamptz,jsonb)", "planext4u_commerce_owner"},
		{"wallet.verify_carrier_retained_cash_debit(uuid,text,uuid,uuid,text,uuid,uuid,bigint,text,timestamptz,timestamptz,jsonb)", "planext4u_commerce_owner"},
		{"payment.verify_carrier_retained_checkout_payment(uuid,text,uuid,uuid,text,uuid,text,bigint,text,timestamptz,jsonb)", "planext4u_commerce_owner"},
		{"fulfillment.carrier_retained_funding_installed()", "planext4u_ordering_owner"},
	} {
		t.Run("grant-"+strings.Split(grant.object, "(")[0], func(t *testing.T) {
			tx, err := root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if _, err := tx.Exec(ctx, "REVOKE EXECUTE ON FUNCTION "+grant.object+" FROM "+grant.grantee); err != nil {
				t.Fatal(err)
			}
			check(t, tx, false)
		})
	}
	for _, table := range []string{"shipments", "shipment_rejection_compensations"} {
		t.Run("scope-fence-"+table, func(t *testing.T) {
			tx, err := root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if _, err := tx.Exec(ctx, "ALTER TABLE ordering."+table+" DISABLE TRIGGER a_carrier_retained_source_scope"); err != nil {
				t.Fatal(err)
			}
			check(t, tx, false)
		})
	}
	tx, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	for i := len(carrierRetainedMigrations) - 1; i >= 0; i-- {
		m := carrierRetainedMigrations[i]
		raw, _ := os.ReadFile(filepath.Join("../../migrations", m.owner, m.name+".down.sql"))
		if _, err := tx.Exec(ctx, string(raw)); err != nil {
			t.Fatalf("paired downgrade %s: %v", m.owner, err)
		}
	}
	for _, m := range carrierRetainedMigrations {
		raw, _ := os.ReadFile(filepath.Join("../../migrations", m.owner, m.name+".up.sql"))
		if _, err := tx.Exec(ctx, string(raw)); err != nil {
			t.Fatalf("paired upgrade %s: %v", m.owner, err)
		}
	}
	check(t, tx, true)
}

// The Go order allocation algorithms are an independent oracle for the SQL
// verifier, including legacy purchases whose policy names predate PRD pricing.
func testRetainedTermsOracle(t *testing.T, c carrierCheckoutTestContext, current order.Order, shipment string) {
	t.Helper()
	expected := map[string][]map[string]any{"payment": {}, "points": {}, "cash": {}}
	for _, item := range current.Returns {
		if item.Status == order.StatusReturnRejected {
			continue
		}
		amounts, err := order.ReturnAmountsByShipment(current, item.ID)
		if err != nil {
			t.Fatal(err)
		}
		var gross int64
		for _, amount := range amounts {
			gross += amount.Current.AmountMinor
		}
		if gross != item.RefundAmount.AmountMinor {
			t.Fatal("Go returned-unit gross disagrees with its receipt")
		}
		points, err := order.ReturnWalletPoints(current, item.ID)
		if err != nil {
			t.Fatal(err)
		}
		cash, err := order.ReturnCashTender(current, item.ID)
		if err != nil {
			t.Fatal(err)
		}
		provider := gross - points*current.Snapshot.WalletPointValueMinor - cash.AmountMinor
		if points > 0 {
			expected["points"] = append(expected["points"], map[string]any{"key": "return-recovery-" + item.ID + "-wallet", "source_reference": item.ID, "points": points})
		}
		if cash.AmountMinor > 0 {
			expected["cash"] = append(expected["cash"], map[string]any{"key": "cash-return-" + item.ID, "minor": cash.AmountMinor})
		}
		if provider > 0 {
			expected["payment"] = append(expected["payment"], map[string]any{"key": "return-" + item.ID, "minor": provider, "reason": item.Reason})
		}
	}
	raw, err := json.Marshal(expected)
	if err != nil {
		t.Fatal(err)
	}
	var matches bool
	err = c.root.QueryRow(c.ctx, `SELECT ordering.carrier_retained_refund_terms($1,'IN',$2,$3,$4,
        (SELECT response_payload #> '{order,shipments}' FROM commerce.checkout_commands WHERE tenant_id=$1 AND command_type='PLACE' AND response_payload #>> '{order,id}'=$3::uuid::text))=$5::jsonb`,
		c.f.scope.TenantID, c.f.scope.CustomerID, current.ID, shipment, raw).Scan(&matches)
	if err != nil || !matches {
		t.Fatalf("SQL retained terms disagree with original per-unit Go allocations: %v", err)
	}
}

func TestPostgresCarrierRetainedFundingAfterCompletedMerchantRejection(t *testing.T) {
	for _, mode := range []struct {
		name         string
		points, cash int64
	}{
		{"hosted", 0, 0}, {"points-hosted", 400, 0}, {"cash-hosted", 0, 8000}, {"points-cash-hosted", 400, 8000},
		{"points", 30000, 0}, {"cash", 0, 30000}, {"points-cash", 400, 29600},
	} {
		t.Run(mode.name, func(t *testing.T) {
			testGovernedCarrierCheckout(t, "CARRIER_RETAINED_REJECTION_DATABASE_TEST_URL", mode.points, mode.cash, true,
				carrierCheckoutTestOptions{beforeApproval: testRejectCarrierSibling})
		})
	}
}

func testRejectCarrierSibling(t *testing.T, ctx context.Context, root *pgxpool.Pool, f *pgPlaceFixture, current order.Order) order.Order {
	t.Helper()
	key := func() string { return "retained-reject-" + uuid.NewString() }
	tick := func() {
		var stamp time.Time
		if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&stamp); err != nil {
			t.Fatal(err)
		}
		f.now.Store(stamp.UTC().Truncate(time.Microsecond).UnixNano())
	}
	var sibling, target order.Shipment
	for _, part := range current.Shipments {
		if part.Status == order.StatusPlaced {
			sibling = part
		} else {
			target = part
		}
	}
	if sibling.ID == "" || target.ID == "" {
		t.Fatal("rejection fixture has no independent merchants")
	}
	tick()
	rejected, _, err := f.orders.TransitionShipment(orderScope(f.scope), key(), current.ID, sibling.ID, sibling.Revision, order.StatusRejected, "VENDOR", "Independent merchant cannot fulfill original goods")
	if err != nil {
		t.Fatal(err)
	}
	intent, found, err := f.orders.ClaimShipmentRejection(ctx)
	if err != nil || !found || intent.ShipmentID != sibling.ID {
		t.Fatalf("durable merchant rejection admission: %v", err)
	}
	done, err := f.service.compensateShipmentRejection(ctx, intent)
	if err != nil {
		t.Fatal(err)
	}
	if !done {
		var count int
		err = root.QueryRow(ctx, `SELECT count(*) FROM ordering.verify_carrier_shipment_funding($1,'IN',$2,$3,$4,$5,$6,$7,$8,'INR')`, f.scope.TenantID, f.scope.CustomerID, current.ID, target.ID, current.Snapshot.PaymentID, current.Snapshot.CheckoutReference, current.Snapshot.PaymentMethod, current.Snapshot.Total.AmountMinor).Scan(&count)
		if err != nil || count != 0 {
			t.Fatalf("unconfirmed rejection refund permitted another shipment: %d %v", count, err)
		}
		allocation, err := f.payments.GetRefundAllocation(ctx, paymentScope(f.scope), current.Snapshot.PaymentID, sibling.ID)
		if err != nil || allocation.Amount.AmountMinor != sibling.AmountDue.AmountMinor {
			t.Fatalf("original rejected merchant provider allocation: %v", err)
		}
		captured, err := f.payments.Get(paymentScope(f.scope), current.Snapshot.PaymentID)
		if err != nil {
			t.Fatal(err)
		}
		tick()
		applyCashRefundEvent(t, f, captured, allocation.ProviderRefundReference, allocation.Amount.AmountMinor)
		tick()
		if _, err := f.payments.ProcessOutcomes(ctx, 10, f.service.ApplyProviderOutcome); err != nil {
			t.Fatal(err)
		}
		done, err = f.service.compensateShipmentRejection(ctx, intent)
		if err != nil || !done {
			t.Fatalf("verified rejection finance recovery: %v", err)
		}
	}
	tick()
	if err := f.orders.FinishShipmentRejection(ctx, intent, true); err != nil {
		t.Fatal(err)
	}
	result, err := f.orders.Get(orderScope(f.scope), rejected.ID)
	if err != nil {
		t.Fatal(err)
	}
	actual, _ := order.FindVendorShipment(result, sibling.VendorID)
	if actual.Status != order.StatusRejected || actual.RefundState == "PENDING" {
		t.Fatal("rejected merchant funding did not finish")
	}
	return result
}

func TestPostgresCarrierRetainedDowngradeWaitsForInFlightAcknowledgment(t *testing.T) {
	testGovernedCarrierCheckout(t, "CARRIER_RETAINED_ACK_RACE_DATABASE_TEST_URL", 400, 8000, true,
		carrierCheckoutTestOptions{afterDelivery: func(t *testing.T, c carrierCheckoutTestContext) { testCarrierRefundedSibling(t, c, true, true) }})
}

func TestPostgresCarrierFutureSourceClockFailsClosedAndRecoversUnchanged(t *testing.T) {
	testGovernedCarrierCheckout(t, "CARRIER_SOURCE_CLOCK_SKEW_DATABASE_TEST_URL", 0, 30000, true,
		carrierCheckoutTestOptions{adminClock: func() time.Time { return time.Now().Add(2 * time.Second) }, beforeApproval: func(t *testing.T, ctx context.Context, root *pgxpool.Pool, f *pgPlaceFixture, current order.Order) order.Order {
			current = testRejectCarrierSibling(t, ctx, root, f, current)
			var target order.Shipment
			for _, part := range current.Shipments {
				if part.Status == order.StatusReadyForHandover {
					target = part
				}
			}
			if target.ID == "" {
				t.Fatal("clock-skew fixture has no funded, ready merchant")
			}
			owner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_owner")
			const query = `SELECT capture_sha256 FROM ordering.verify_carrier_shipment_funding($1,'IN',$2,$3,$4,$5,$6,$7,$8,'INR')`
			args := []any{f.scope.TenantID, f.scope.CustomerID, current.ID, target.ID, current.Snapshot.PaymentID,
				current.Snapshot.CheckoutReference, current.Snapshot.PaymentMethod, current.Snapshot.Total.AmountMinor}
			var original string
			if err := owner.QueryRow(ctx, query, args...).Scan(&original); err != nil {
				t.Fatal("settled original funding is unavailable before clock-skew injection", err)
			}
			var future time.Time
			if err := root.QueryRow(ctx, `SELECT clock_timestamp()+interval '2 seconds'`).Scan(&future); err != nil {
				t.Fatal(err)
			}
			// Model a trusted application server whose audit clock is ahead of
			// PostgreSQL. Keep normalized and JSON source facts consistent; only
			// time is invalid. Financial originals and revisions are untouched.
			tx, err := root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if _, err := tx.Exec(ctx, `UPDATE ordering.shipments SET updated_at=$2,
 state_snapshot=jsonb_set(state_snapshot,'{updated_at}',to_jsonb($3::text)) WHERE id=$1`, target.ID, future, future.UTC().Format(time.RFC3339Nano)); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `UPDATE ordering.orders SET updated_at=$2,state_snapshot=jsonb_set(
 jsonb_set(state_snapshot,'{updated_at}',to_jsonb($3::text)),'{shipments}',
 (SELECT jsonb_agg(CASE WHEN part->>'id'=$4::text THEN (SELECT state_snapshot FROM ordering.shipments WHERE id=$4::uuid) ELSE part END ORDER BY ordinal)
 FROM jsonb_array_elements(state_snapshot->'shipments') WITH ORDINALITY AS p(part,ordinal))) WHERE id=$1`,
				current.ID, future, future.UTC().Format(time.RFC3339Nano), target.ID); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := owner.QueryRow(ctx, query, args...).Scan(new(string)); !errors.Is(err, pgx.ErrNoRows) {
				t.Fatal("future source audit time permitted custody", err)
			}
			var retained string
			if err := root.QueryRow(ctx, `SELECT state_snapshot::text FROM ordering.orders WHERE id=$1`, current.ID).Scan(&retained); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				var due bool
				if err := root.QueryRow(ctx, `SELECT clock_timestamp()>=$1`, future).Scan(&due); err != nil {
					t.Fatal(err)
				}
				if due {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("database clock did not reach the bounded source timestamp")
				}
				time.Sleep(20 * time.Millisecond)
			}
			var recovered, after string
			if err := owner.QueryRow(ctx, query, args...).Scan(&recovered); err != nil || recovered != original {
				t.Fatal("elapsed clock skew did not recover the same original funding", err)
			}
			if err := root.QueryRow(ctx, `SELECT state_snapshot::text FROM ordering.orders WHERE id=$1`, current.ID).Scan(&after); err != nil || after != retained {
				t.Fatal("clock recovery rewrote source history", err)
			}
			current, err = f.orders.Get(orderScope(f.scope), current.ID)
			if err != nil {
				t.Fatal(err)
			}
			return current
		}})
}

func testRetainedAckDownRace(t *testing.T, c carrierCheckoutTestContext, recoverDelivery func() (order.CarrierRecoveryPage, error)) (order.CarrierRecoveryPage, error) {
	t.Helper()
	ctx := c.ctx
	gate := time.Now().UnixNano() & 0x7fffffff
	fixture := fmt.Sprintf(`CREATE FUNCTION ordering.retained_ack_pause_fixture() RETURNS trigger LANGUAGE plpgsql AS $$
        BEGIN PERFORM pg_advisory_xact_lock_shared(%d::bigint);RETURN NEW;END $$;
        CREATE TRIGGER retained_ack_pause_fixture BEFORE INSERT ON ordering.carrier_delivery_acknowledgments
        FOR EACH ROW EXECUTE FUNCTION ordering.retained_ack_pause_fixture();`, gate)
	if _, err := c.root.Exec(ctx, fixture); err != nil {
		t.Fatal(err)
	}
	defer c.root.Exec(ctx, `DROP TRIGGER retained_ack_pause_fixture ON ordering.carrier_delivery_acknowledgments;DROP FUNCTION ordering.retained_ack_pause_fixture()`)
	barrier, err := c.root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer barrier.Rollback(ctx)
	if _, err := barrier.Exec(ctx, `SELECT pg_advisory_xact_lock($1::bigint)`, gate); err != nil {
		t.Fatal(err)
	}
	type result struct {
		page order.CarrierRecoveryPage
		err  error
	}
	acknowledged := make(chan result, 1)
	go func() { page, err := recoverDelivery(); acknowledged <- result{page, err} }()
	wait := func(query string, args ...any) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			var found bool
			if err := c.root.QueryRow(ctx, query, args...).Scan(&found); err != nil {
				t.Fatal(err)
			}
			if found {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("retained ACK fixture did not reach its actual database lock")
	}
	wait(`SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND classid=0 AND objid=$1 AND NOT granted)`, gate)
	raw, err := os.ReadFile("../../migrations/wallet/000017_carrier_retained_funding.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	down := make(chan error, 1)
	pid := make(chan uint32, 1)
	go func() {
		tx, err := c.root.Begin(ctx)
		if err != nil {
			down <- err
			return
		}
		defer tx.Rollback(ctx)
		pid <- tx.Conn().PgConn().PID()
		_, err = tx.Exec(ctx, string(raw))
		down <- err
	}()
	backend := <-pid
	wait(`SELECT EXISTS(SELECT 1 FROM pg_locks WHERE pid=$1 AND locktype='advisory' AND NOT granted)`, backend)
	select {
	case err := <-down:
		t.Fatalf("downgrade passed an in-flight retained ACK: %v", err)
	default:
	}
	if err := barrier.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	completed := <-acknowledged
	if completed.err != nil || completed.page.Acknowledged != 1 {
		t.Fatalf("in-flight retained ACK did not commit: %+v %v", completed.page, completed.err)
	}
	if err := <-down; err == nil || !strings.Contains(err.Error(), "roll-forward repair") {
		t.Fatalf("downgrade discarded newly committed retained ACK: %v", err)
	}
	t.Log("downgrade waited for the real in-flight ACK, then refused its committed retained funding history")
	return completed.page, completed.err
}
