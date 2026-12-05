//go:build integration

package checkout

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/carrier"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/order"
)

const savedCarrierDeliverySQL = `SELECT fulfillment.saved_address_carrier_delivery_fingerprint($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`

func TestPostgresSavedAddressCarrierDeliveryHistoryIsExactAndHistoricallyStable(t *testing.T) {
	for _, mode := range []struct {
		name         string
		points, cash int64
	}{
		{"hosted", 0, 0}, {"points-hosted", 400, 0}, {"cash-hosted", 0, 8000},
		{"points-cash-hosted", 400, 8000}, {"points", 20000, 0}, {"cash", 0, 20000}, {"points-cash", 400, 19600},
	} {
		for _, multi := range []bool{false, true} {
			name, points, cash := "singleton/"+mode.name, mode.points, mode.cash
			if multi {
				name = "merchant-shipment/" + mode.name
				if points+cash == 20000 {
					if cash > 0 {
						cash += 10000
					} else {
						points += 10000
					}
				}
			}
			t.Run(name, func(t *testing.T) {
				testGovernedCarrierCheckout(t, "SAVED_ADDRESS_CARRIER_DELIVERY_DATABASE_TEST_URL", points, cash, multi,
					carrierCheckoutTestOptions{afterDelivery: func(t *testing.T, c carrierCheckoutTestContext) {
						testSavedCarrierDeliveryHistory(t, c, name == "singleton/hosted")
					}})
			})
		}
	}
}

func testSavedCarrierDeliveryHistory(t *testing.T, c carrierCheckoutTestContext, exhaustive bool) {
	t.Helper()
	ctx, f := c.ctx, c.f
	reader := integrationfixture.RuntimePool(t, ctx, c.root, "planext4u_commerce_owner")
	var sources []byte
	// This fixture derives Ordering's original approval digest independently
	// from its retained READY replay. Fulfillment receives no Ordering table grant.
	err := c.root.QueryRow(ctx, `SELECT jsonb_agg(jsonb_build_object(
        'binding_id',b.id,'shipment_id',b.shipment_id,'vendor_id',b.vendor_identity_id,'event_id',ack.event_id,
        'approval_id',ack.approval_id,'original_revision',ack.original_revision,'authorization_sha256',ack.authorization_sha256,
        'body_sha256',ack.body_sha256,'proof_sha256',ack.proof_sha256,'occurred_at',ack.occurred_at,
        'funding_version',ba.funding_version,
        'approval_sha256',encode(sha256(convert_to(jsonb_build_array('carrier-product-ordering-authorization-v1',
            oa.id,oa.tenant_id,oa.country,oa.customer_identity_id,oa.vendor_identity_id,oa.order_id,oa.shipment_id,
            oa.ordering_revision,oa.authority_id,oa.generation_id,oa.consignment_reference,oa.approved_by,oa.attestation_sha256,
            extract(epoch FROM oa.approved_at),extract(epoch FROM oa.expires_at),o.checkout_snapshot,
            CASE WHEN oa.shipment_id IS NOT NULL THEN original.ready END)::text,'UTF8')),'hex')) ORDER BY b.id)
        FROM fulfillment.carrier_product_bindings b
        JOIN fulfillment.carrier_product_binding_authorizations ba ON ba.binding_id=b.id
        JOIN ordering.carrier_delivery_acknowledgments ack ON ack.binding_id=b.id
        JOIN ordering.carrier_product_custody_authorizations oa ON oa.id=ack.approval_id
        JOIN ordering.orders o ON o.id=b.order_id
        JOIN LATERAL (
            SELECT candidate.ready FROM ordering.idempotency_records r
            CROSS JOIN LATERAL (
                SELECT r.response_payload AS ready WHERE b.shipment_id IS NULL
                UNION ALL
                SELECT value AS ready FROM jsonb_array_elements(CASE WHEN jsonb_typeof(r.response_payload->'shipments')='array'
                    THEN r.response_payload->'shipments' ELSE '[]'::jsonb END) WHERE b.shipment_id IS NOT NULL
            ) candidate
            WHERE (r.tenant_id,r.country,r.customer_identity_id)=(b.tenant_id,b.country::char(2),b.customer_identity_id)
                AND r.response_payload->'snapshot'=o.checkout_snapshot
                AND candidate.ready->>'status'='READY_FOR_HANDOVER'
                AND candidate.ready->'revision'=to_jsonb(b.ordering_revision)
                AND (b.shipment_id IS NULL OR candidate.ready->>'id'=b.shipment_id::text)
                AND ordering.carrier_ready_state_sha256(o.checkout_snapshot,candidate.ready)=ba.ready_state_sha256
            LIMIT 1
        ) original ON true
        WHERE (b.tenant_id,b.country,b.customer_identity_id,b.order_id)=($1,'IN',$2,$3)`,
		f.scope.TenantID, f.scope.CustomerID, c.delivered.ID).Scan(&sources)
	if err != nil || len(sources) == 0 {
		t.Fatalf("derive exact carrier owner sources: %s %v", sources, err)
	}
	var cutoff time.Time
	if err := c.root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&cutoff); err != nil {
		t.Fatal(err)
	}
	args := []any{f.scope.TenantID, "IN", f.scope.CustomerID, c.delivered.ID, c.payment.ID, string(c.payment.Method),
		c.payment.Amount.AmountMinor, "INR", c.payment.OrderReference, sources, cutoff}
	var original *string
	if err := reader.QueryRow(ctx, savedCarrierDeliverySQL, args...).Scan(&original); err != nil || original == nil || len(*original) != 64 {
		t.Fatalf("actual signed governed delivery has no historical proof: %v", err)
	}
	check := func(tx pgx.Tx, values []any, wanted *string) {
		t.Helper()
		if _, err := tx.Exec(ctx, `SET LOCAL ROLE planext4u_commerce_owner`); err != nil {
			t.Fatal(err)
		}
		var actual *string
		if err := tx.QueryRow(ctx, savedCarrierDeliverySQL, values...).Scan(&actual); err != nil {
			t.Fatal(err)
		}
		if wanted == nil && actual != nil || wanted != nil && (actual == nil || *actual != *wanted) {
			t.Fatalf("historical proof mismatch: actual=%v wanted=%v", actual, wanted)
		}
	}
	transaction := func(action func(pgx.Tx)) {
		t.Helper()
		tx, err := c.root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		action(tx)
	}
	for _, role := range []string{"planext4u_transaction_runtime", "planext4u_fulfillment_runtime", "planext4u_carrier_callback_runtime"} {
		var allowed bool
		if err := c.root.QueryRow(ctx, `SELECT has_function_privilege($1,
            'fulfillment.saved_address_carrier_delivery_fingerprint(uuid,text,uuid,uuid,uuid,text,bigint,text,text,jsonb,timestamptz)','EXECUTE')`, role).Scan(&allowed); err != nil || allowed {
			t.Fatalf("historical owner proof leaked to %s: %v", role, err)
		}
	}
	for _, fault := range []struct {
		name  string
		index int
		value any
	}{
		{"other tenant", 0, uuid.NewString()}, {"other country", 1, "NG"}, {"other customer", 2, uuid.NewString()},
		{"other order", 3, uuid.NewString()}, {"other payment", 4, uuid.NewString()}, {"other method", 5, "COD"},
		{"changed payment amount", 6, c.payment.Amount.AmountMinor + 1}, {"other currency", 7, "NGN"},
		{"other reference", 8, "checkout-0000000000000000"}, {"unexpired retention", 10, cutoff.Add(-time.Hour)},
		{"future cutoff", 10, cutoff.Add(time.Hour)}, {"null inventory", 9, []byte("null")}, {"empty inventory", 9, []byte("[]")},
	} {
		t.Run(fault.name, func(t *testing.T) {
			values := append([]any(nil), args...)
			values[fault.index] = fault.value
			transaction(func(tx pgx.Tx) { check(tx, values, nil) })
		})
	}
	var decoded []map[string]any
	if err := json.Unmarshal(sources, &decoded); err != nil || len(decoded) != 1 {
		t.Fatalf("fixture must have one acknowledged carrier binding: %v", err)
	}
	for _, field := range []string{"binding_id", "vendor_id", "event_id", "approval_id", "approval_sha256", "authorization_sha256", "body_sha256", "proof_sha256", "original_revision", "occurred_at", "funding_version"} {
		t.Run("changed "+field, func(t *testing.T) {
			var changed []map[string]any
			json.Unmarshal(sources, &changed)
			changed[0][field] = "changed"
			raw, _ := json.Marshal(changed)
			values := append([]any(nil), args...)
			values[9] = raw
			transaction(func(tx pgx.Tx) { check(tx, values, nil) })
		})
	}
	for _, shape := range []string{"duplicate", "extra field", "missing shipment field"} {
		t.Run(shape, func(t *testing.T) {
			var changed []map[string]any
			json.Unmarshal(sources, &changed)
			switch shape {
			case "duplicate":
				changed = append(changed, changed[0])
			case "extra field":
				changed[0]["unverified"] = true
			case "missing shipment field":
				delete(changed[0], "shipment_id")
			}
			raw, _ := json.Marshal(changed)
			values := append([]any(nil), args...)
			values[9] = raw
			transaction(func(tx pgx.Tx) { check(tx, values, nil) })
		})
	}
	testSavedCarrierClosedOrderSources(t, c)
	if !exhaustive {
		return
	}
	for _, mutation := range []struct {
		name, sql string
	}{
		{"generation expires after delivery", `UPDATE fulfillment.carrier_product_authority_generations SET expires_at=clock_timestamp() WHERE tenant_id=$1`},
		{"generation revoked after delivery", `UPDATE fulfillment.carrier_product_authority_generations SET revoked_at=clock_timestamp() WHERE tenant_id=$1`},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			transaction(func(tx pgx.Tx) {
				if tag, err := tx.Exec(ctx, mutation.sql, f.scope.TenantID); err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("generation mutation did not run: %v", err)
				}
				check(tx, args, original)
			})
		})
	}
	for _, fault := range []struct {
		name, table, trigger, sql string
	}{
		{"missing signature", "carrier_signed_delivery_attestations", "carrier_signed_delivery_attestation_immutable", `DELETE FROM fulfillment.carrier_signed_delivery_attestations WHERE binding_id IN (SELECT id FROM fulfillment.carrier_product_bindings WHERE order_id=$1)`},
		{"missing authorization", "carrier_product_binding_authorizations", "carrier_product_binding_authorization_immutable", `DELETE FROM fulfillment.carrier_product_binding_authorizations WHERE binding_id IN (SELECT id FROM fulfillment.carrier_product_bindings WHERE order_id=$1)`},
		{"changed binding customer", "carrier_product_bindings", "carrier_product_bindings_immutable", `UPDATE fulfillment.carrier_product_bindings SET customer_identity_id=gen_random_uuid() WHERE order_id=$1`},
		{"changed funding receipt", "carrier_product_binding_authorizations", "carrier_product_binding_authorization_immutable", `UPDATE fulfillment.carrier_product_binding_authorizations SET capture_sha256=repeat('0',64) WHERE binding_id IN (SELECT id FROM fulfillment.carrier_product_bindings WHERE order_id=$1)`},
	} {
		t.Run(fault.name, func(t *testing.T) {
			transaction(func(tx pgx.Tx) {
				if _, err := tx.Exec(ctx, `ALTER TABLE fulfillment.`+fault.table+` DISABLE TRIGGER `+fault.trigger); err != nil {
					t.Fatal(err)
				}
				if tag, err := tx.Exec(ctx, fault.sql, c.delivered.ID); err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("fault did not affect its exact history: %v", err)
				}
				if _, err := tx.Exec(ctx, `ALTER TABLE fulfillment.`+fault.table+` ENABLE ALWAYS TRIGGER `+fault.trigger); err != nil {
					t.Fatal(err)
				}
				check(tx, args, nil)
			})
		})
	}
	t.Run("missing write fence", func(t *testing.T) {
		transaction(func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, `ALTER TABLE fulfillment.carrier_product_events DISABLE TRIGGER carrier_product_event_fence`); err != nil {
				t.Fatal(err)
			}
			check(tx, args, nil)
		})
	})
	t.Run("downgrade waits for in-flight historical proof", func(t *testing.T) {
		transaction(func(tx pgx.Tx) {
			check(tx, args, original)
			other, err := c.root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer other.Rollback(ctx)
			if _, err := other.Exec(ctx, `SET LOCAL lock_timeout='150ms'`); err != nil {
				t.Fatal(err)
			}
			down, err := os.ReadFile("../../migrations/fulfillment/000042_saved_address_carrier_delivery.down.sql")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := other.Exec(ctx, string(down)); err == nil || !strings.Contains(err.Error(), "lock timeout") {
				t.Fatalf("downgrade passed an in-flight proof: %v", err)
			}
		})
	})
	t.Run("down and up preserve historical fingerprint", func(t *testing.T) {
		transaction(func(tx pgx.Tx) {
			for _, suffix := range []string{"down", "up"} {
				raw, err := os.ReadFile("../../migrations/fulfillment/000042_saved_address_carrier_delivery." + suffix + ".sql")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := tx.Exec(ctx, string(raw)); err != nil {
					t.Fatal(err)
				}
			}
			check(tx, args, original)
		})
	})
	t.Run("later signed exception invalidates the closed history", func(t *testing.T) {
		var binding, consignment string
		if err := c.root.QueryRow(ctx, `SELECT id::text,consignment_reference FROM fulfillment.carrier_product_bindings WHERE order_id=$1`, c.delivered.ID).Scan(&binding, &consignment); err != nil {
			t.Fatal(err)
		}
		stamp := time.Now().UTC().Format(time.RFC3339Nano)
		body, _ := json.Marshal(carrier.Event{BindingID: binding, ConsignmentReference: consignment, EventID: "later-" + uuid.NewString(), Sequence: 4,
			Stage: carrier.StageException, OccurredAt: stamp})
		signed := carrier.SignedCallback{AuthorityID: c.generation.AuthorityID, GenerationID: c.generation.GenerationID,
			IssuedAt: stamp, Signature: carrier.SignCallback(c.callbackKey, c.generation.AuthorityID, c.generation.GenerationID, stamp, body), Body: body}
		transaction(func(tx pgx.Tx) {
			check(tx, args, original)
			if _, err := c.listener.RecordCallback(ctx, signed); err == nil {
				t.Fatal("signed exception raced an in-flight historical proof")
			}
			var count int
			if err := c.root.QueryRow(ctx, `SELECT count(*) FROM fulfillment.carrier_product_events WHERE binding_id=$1`, binding).Scan(&count); err != nil || count != 3 {
				t.Fatalf("busy callback changed carrier history: %d %v", count, err)
			}
		})
		if _, err := c.listener.RecordCallback(ctx, signed); err != nil {
			t.Fatalf("actual signed carrier exception: %v", err)
		}
		transaction(func(tx pgx.Tx) { check(tx, args, nil) })
	})
}

func testSavedCarrierClosedOrderSources(t *testing.T, c carrierCheckoutTestContext) order.Order {
	t.Helper()
	ctx, f := c.ctx, c.f
	reader := integrationfixture.RuntimePool(t, ctx, c.root, "planext4u_commerce_owner")
	const read = `SELECT ordering.saved_address_carrier_delivery_sources($1,'IN',$2,$3,$4)`
	var before []byte
	if err := reader.QueryRow(ctx, read, f.scope.TenantID, f.scope.CustomerID, c.delivered.ID, time.Now()).Scan(&before); err != nil || len(before) != 0 {
		t.Fatalf("unconfirmed carrier delivery became a closed-order privacy proof: %s %v", before, err)
	}
	databaseClock := func() time.Time {
		var stamp time.Time
		if err := c.root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&stamp); err != nil {
			t.Fatal(err)
		}
		return stamp.UTC()
	}
	fresh, err := order.NewPostgresService(c.transaction, databaseClock)
	if err != nil {
		t.Fatal(err)
	}
	current := c.delivered
	for _, part := range current.Shipments {
		if part.Status == order.StatusDeliveredPendingConfirmation {
			continue
		}
		for _, status := range []order.Status{order.StatusAccepted, order.StatusPacking, order.StatusReadyForHandover} {
			updated, _, err := fresh.TransitionShipment(orderScope(f.scope), "privacy-"+uuid.NewString(), current.ID, part.ID, part.Revision,
				status, "VENDOR", "Prepare original carrier merchant shipment")
			if err != nil {
				t.Fatal(err)
			}
			var found bool
			part, found = order.FindVendorShipment(updated, part.VendorID)
			if !found {
				t.Fatal("prepared carrier merchant disappeared from its order")
			}
		}
		bound := testBindRetainedCarrier(t, c, current.ID, part)
		for index, status := range []string{carrier.StageCustodyAccepted, carrier.StageInTransit, carrier.StageDelivered} {
			stamp := databaseClock().Format(time.RFC3339Nano)
			event := carrier.Event{BindingID: bound.BindingID, ConsignmentReference: "retained-independent-" + part.ID,
				EventID: "privacy-" + uuid.NewString(), Sequence: int64(index + 1), Stage: status, OccurredAt: stamp}
			if status == carrier.StageDelivered {
				event.ProofReference, event.ProofSHA256 = "privacy-independent-proof", strings.Repeat("e", 64)
			}
			body, _ := json.Marshal(event)
			signature := carrier.SignCallback(c.callbackKey, c.generation.AuthorityID, c.generation.GenerationID, stamp, body)
			if _, err := c.listener.RecordCallback(ctx, carrier.SignedCallback{AuthorityID: c.generation.AuthorityID, GenerationID: c.generation.GenerationID,
				IssuedAt: stamp, Signature: signature, Body: body}); err != nil {
				t.Fatalf("record independent merchant carrier stage %s: %v", status, err)
			}
		}
		ack, err := order.NewPostgresCarrierDeliveryAcknowledger(fresh, c.binder)
		if err != nil {
			t.Fatal(err)
		}
		page, err := ack.RecoverPage(ctx, order.CarrierRecoveryScope{TenantID: f.scope.TenantID, Country: "IN",
			AuthorityID: c.generation.AuthorityID, GenerationID: c.generation.GenerationID}, "", 10)
		if err != nil || page.Acknowledged != 1 {
			t.Fatalf("second signed merchant delivery was not acknowledged: %+v %v", page, err)
		}
	}
	current, err = fresh.Get(orderScope(f.scope), current.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(current.Shipments) == 0 {
		current, _, err = fresh.Transition(orderScope(f.scope), "privacy-"+uuid.NewString(), current.ID, current.Revision,
			order.StatusCompleted, "CUSTOMER", "Confirm delivered original carrier purchase")
	} else {
		for _, part := range current.Shipments {
			if _, _, err := fresh.TransitionShipment(orderScope(f.scope), "privacy-"+uuid.NewString(), current.ID, part.ID, part.Revision,
				order.StatusCompleted, "CUSTOMER", "Confirm delivered original carrier merchant purchase"); err != nil {
				t.Fatal(err)
			}
		}
		current, err = fresh.Get(orderScope(f.scope), current.ID)
	}
	if err != nil || current.Status != order.StatusCompleted {
		t.Fatalf("actual Customer confirmation did not complete original purchase: %s %v", current.Status, err)
	}
	var cutoff time.Time
	if err := c.root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&cutoff); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := reader.QueryRow(ctx, read, f.scope.TenantID, f.scope.CustomerID, current.ID, cutoff).Scan(&raw); err != nil || len(raw) == 0 {
		t.Fatalf("completed carrier purchase has no Ordering owner history: %s %v", raw, err)
	}
	var proof struct {
		Deliveries json.RawMessage `json:"deliveries"`
		History    string          `json:"history_sha256"`
	}
	if err := json.Unmarshal(raw, &proof); err != nil || len(proof.History) != 64 {
		t.Fatalf("closed order proof is malformed: %s %v", raw, err)
	}
	var deliveries []map[string]any
	if err := json.Unmarshal(proof.Deliveries, &deliveries); err != nil || len(deliveries) != max(1, len(current.Shipments)) {
		t.Fatalf("closed order omitted or added a carrier merchant: %s %v", raw, err)
	}
	var deliveryHash *string
	if err := reader.QueryRow(ctx, savedCarrierDeliverySQL, f.scope.TenantID, "IN", f.scope.CustomerID, current.ID, c.payment.ID,
		string(c.payment.Method), c.payment.Amount.AmountMinor, "INR", c.payment.OrderReference, []byte(proof.Deliveries), cutoff).Scan(&deliveryHash); err != nil || deliveryHash == nil {
		t.Fatalf("Ordering proof does not match exact signed Fulfillment history: %s %v", raw, err)
	}
	var retained []byte
	if err := reader.QueryRow(ctx, read, f.scope.TenantID, f.scope.CustomerID, current.ID, databaseClock()).Scan(&retained); err != nil || string(retained) != string(raw) {
		t.Fatalf("unchanged closed order history did not retain its fingerprint: %v", err)
	}
	t.Run("restore with India session timezone", func(t *testing.T) {
		tx, err := reader.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `SET LOCAL TIME ZONE 'Asia/Kolkata'`); err != nil {
			t.Fatal(err)
		}
		var inIndia []byte
		if err := tx.QueryRow(ctx, read, f.scope.TenantID, f.scope.CustomerID, current.ID, cutoff).Scan(&inIndia); err != nil || string(inIndia) != string(raw) {
			t.Fatalf("restored session timezone changed the retained Ordering proof: %v", err)
		}
		var signedHash *string
		if err := tx.QueryRow(ctx, savedCarrierDeliverySQL, f.scope.TenantID, "IN", f.scope.CustomerID, current.ID, c.payment.ID,
			string(c.payment.Method), c.payment.Amount.AmountMinor, "INR", c.payment.OrderReference, []byte(proof.Deliveries), cutoff).Scan(&signedHash); err != nil || signedHash == nil || *signedHash != *deliveryHash {
			t.Fatalf("restored session timezone changed the signed Fulfillment proof: %v", err)
		}
		var timezone string
		if err := tx.QueryRow(ctx, `SELECT current_setting('TimeZone')`).Scan(&timezone); err != nil || timezone != "Asia/Kolkata" {
			t.Fatalf("owner proof leaked a session timezone change: %s %v", timezone, err)
		}
	})
	t.Run("additive owner columns preserve stored history format", func(t *testing.T) {
		tx, err := c.root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		for _, table := range []string{"ordering.carrier_delivery_acknowledgments", "ordering.carrier_product_custody_authorizations",
			"fulfillment.carrier_product_bindings", "fulfillment.carrier_product_binding_authorizations"} {
			if _, err := tx.Exec(ctx, `ALTER TABLE `+table+` ADD COLUMN future_history_format_probe text`); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := tx.Exec(ctx, `SET LOCAL ROLE planext4u_commerce_owner`); err != nil {
			t.Fatal(err)
		}
		var restored []byte
		if err := tx.QueryRow(ctx, read, f.scope.TenantID, f.scope.CustomerID, current.ID, cutoff).Scan(&restored); err != nil || string(restored) != string(raw) {
			t.Fatalf("additive schema change rewrote the Ordering history format: %v", err)
		}
		var signedHash *string
		if err := tx.QueryRow(ctx, savedCarrierDeliverySQL, f.scope.TenantID, "IN", f.scope.CustomerID, current.ID, c.payment.ID,
			string(c.payment.Method), c.payment.Amount.AmountMinor, "INR", c.payment.OrderReference, []byte(proof.Deliveries), cutoff).Scan(&signedHash); err != nil || signedHash == nil || *signedHash != *deliveryHash {
			t.Fatalf("additive schema change rewrote the Fulfillment history format: %v", err)
		}
	})
	for _, fault := range []struct{ name, sql string }{
		{"incomplete parent", `UPDATE ordering.orders SET status='DELIVERED_PENDING_CONFIRMATION' WHERE id=$1`},
		{"changed public checkout", `UPDATE ordering.orders SET state_snapshot=jsonb_set(state_snapshot,'{snapshot,total,amount_minor}','1') WHERE id=$1`},
		{"missing typed event", `DELETE FROM ordering.timeline_events WHERE id=(SELECT max(id) FROM ordering.timeline_events WHERE order_id=$1)`},
		{"changed typed actor", `UPDATE ordering.timeline_events SET actor='UNVERIFIED' WHERE id=(SELECT max(id) FROM ordering.timeline_events WHERE order_id=$1)`},
		{"changed root timestamp", `UPDATE ordering.orders SET updated_at=updated_at-interval '1 second' WHERE id=$1`},
	} {
		t.Run(fault.name, func(t *testing.T) {
			tx, err := c.root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if tag, err := tx.Exec(ctx, fault.sql, current.ID); err != nil || tag.RowsAffected() != 1 {
				t.Fatalf("closed-order fault did not affect its exact source: %v", err)
			}
			if _, err := tx.Exec(ctx, `SET LOCAL ROLE planext4u_commerce_owner`); err != nil {
				t.Fatal(err)
			}
			var invalid []byte
			if err := tx.QueryRow(ctx, read, f.scope.TenantID, f.scope.CustomerID, current.ID, cutoff).Scan(&invalid); err != nil || len(invalid) != 0 {
				t.Fatalf("unrecognized closed-order history was accepted: %s %v", invalid, err)
			}
		})
	}
	return current
}
