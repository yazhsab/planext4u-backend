//go:build integration

package checkout

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/deliverysync"
	"github.com/yazhsab/planext4u-backend/internal/food"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

func TestPostgresSavedAddressCarrierErasureAndRestorePreserveOriginalFinancialHistory(t *testing.T) {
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
				name = "multi-merchant/" + mode.name
				if points+cash == 20000 {
					if cash > 0 {
						cash += 10000
					} else {
						points += 10000
					}
				}
			}
			t.Run(name, func(t *testing.T) {
				testGovernedCarrierCheckout(t, "SAVED_ADDRESS_CARRIER_ERASURE_DATABASE_TEST_URL", points, cash, multi,
					carrierCheckoutTestOptions{quoteTTL: 5 * time.Second, afterDelivery: func(t *testing.T, c carrierCheckoutTestContext) {
						testSavedCarrierClosedOrderSources(t, c)
						if multi && points == 400 && cash == 8000 {
							testAddClosedRiderPurchaseToCarrierHistory(t, c)
						}
						testCarrierSavedAddressErasure(t, c)
					}})
			})
		}
	}
}

func testCarrierSavedAddressErasure(t *testing.T, c carrierCheckoutTestContext) {
	t.Helper()
	ctx, root, f := c.ctx, c.root, c.f
	tenant, subject, address := f.scope.TenantID, f.scope.CustomerID, f.quote.Address.ID
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	owner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_commerce_owner")
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	for {
		var mature bool
		if err := root.QueryRow(ctx, `SELECT NOT EXISTS(SELECT 1 FROM commerce.checkout_quotes
            WHERE tenant_id=$1 AND customer_identity_id=$2 AND expires_at>clock_timestamp())`, tenant, subject).Scan(&mature); err != nil {
			t.Fatal(err)
		}
		if mature {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	var addressRow, addressReplay, quoteRow, quoteReplay []byte
	if err := root.QueryRow(ctx, `SELECT to_jsonb(a),to_jsonb(c),to_jsonb(q),to_jsonb(qc)
        FROM commerce.customer_addresses a JOIN commerce.checkout_commands c
        ON (c.tenant_id,c.country,c.customer_identity_id)=(a.tenant_id,a.country,a.customer_identity_id)
            AND c.command_type='ADDRESS_CREATE' AND c.response_payload->>'id'=a.id::text
        JOIN commerce.checkout_quotes q ON q.id=$2 JOIN commerce.checkout_commands qc
        ON (qc.tenant_id,qc.country,qc.customer_identity_id)=(a.tenant_id,a.country,a.customer_identity_id)
            AND qc.command_type='QUOTE' AND qc.response_payload->>'id'=q.id::text WHERE a.id=$1`, address, f.quote.ID).
		Scan(&addressRow, &addressReplay, &quoteRow, &quoteReplay); err != nil {
		t.Fatal(err)
	}
	evidence, requester, approver := uuid.NewString(), uuid.NewString(), uuid.NewString()
	change, correlation := "change-"+strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", ""), uuid.NewString()
	catalog := strings.Repeat("a", 64)
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)
        VALUES($1,$2,'synthetic',$1,clock_timestamp()-interval '1 hour') ON CONFLICT DO NOTHING`, subject, tenant)
	exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)
        VALUES(gen_random_uuid(),$1,'SCHEDULED',clock_timestamp()-interval '1 hour',clock_timestamp()-interval '1 second')`, subject)
	const register = `INSERT INTO configuration.erasure_registry_versions
        (tenant_id,jurisdiction,kind,entity_id,revision,active,subject_id,field_id,evidence_id,terms,change_id,
         fingerprint,action,issuing_country,requested_by,approved_by,created_at)
        VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,gen_random_uuid(),$11,$12,'IN',$13,$14,clock_timestamp())`
	const head = `INSERT INTO configuration.erasure_registry_heads(tenant_id,jurisdiction,kind,entity_id,revision)
        VALUES($1,$2,$3,$4,$5) ON CONFLICT(tenant_id,jurisdiction,kind,entity_id) DO UPDATE SET revision=EXCLUDED.revision`
	exec(register, tenant, "IN", "EVIDENCE", evidence, 1, true, "", "", "", `{}`, catalog, "REGISTER_ERASURE_EVIDENCE", requester, approver)
	exec(head, tenant, "IN", "EVIDENCE", evidence, 1)
	policy := fmt.Sprintf(`{"catalog_fingerprint":"%s","rules":[{"field_id":"transaction.saved_addresses","trigger":"EFFECTIVE_ACCOUNT_DELETION","decision":"ERASE","retention_days":0}]}`, catalog)
	exec(register, tenant, "IN", "POLICY", "account-erasure", 1, true, "", "", evidence, policy, catalog, "PUBLISH_ERASURE_POLICY", requester, approver)
	exec(head, tenant, "IN", "POLICY", "account-erasure", 1)
	exec(`INSERT INTO admin.changes(id,revision,tenant_id,country,command,risk,status,requested_by,approved_by,created_at,updated_at)
        VALUES($1,2,$2,'IN',jsonb_build_object('domain','POLICY','action','ERASE_SAVED_ADDRESSES','target_id',$3::text,'correlation_id',$4::text,
        'payload',jsonb_build_object('jurisdiction','IN','expected_revision',1,'evidence_id',$5::text)),'HIGH','EXECUTED',$6,$7,now(),now())`,
		change, tenant, subject, correlation, evidence, requester, approver)
	exec(`INSERT INTO admin.operation_events(tenant_id,country,actor_id,action,target_id,outcome,reason,correlation_id,created_at)
        VALUES($1,'IN',$2,'POLICY.ERASE_SAVED_ADDRESSES',$3,'SUCCEEDED','FOUR_EYES_APPROVED',$4,clock_timestamp())`, tenant, approver, subject, correlation)
	const erase = `SELECT commerce.execute_saved_address_erasure($1,'IN',$2,$3,1,$4,$5)`
	const reapply = `SELECT commerce.reapply_restored_saved_address_erasure($1,'IN',$2,$3)`
	check := func(row pgx.Row, want string) {
		t.Helper()
		var outcome string
		if err := row.Scan(&outcome); err != nil || outcome != want {
			t.Fatalf("carrier saved-address outcome=%q want %q: %v", outcome, want, err)
		}
	}
	holdID := uuid.NewString()
	hold := func(active bool, revision int) {
		t.Helper()
		action := "PLACE_ERASURE_HOLD"
		if !active {
			action = "RELEASE_ERASURE_HOLD"
		}
		exec(register, tenant, "IN", "HOLD", holdID, revision, active, subject, "transaction.saved_addresses", evidence, `{}`, catalog, action, requester, approver)
		exec(head, tenant, "IN", "HOLD", holdID, revision)
	}
	hold(true, 1)
	check(admin.QueryRow(ctx, erase, tenant, subject, change, evidence, catalog), "BLOCKED")
	hold(false, 2)
	t.Run("unexpired approved retention", func(t *testing.T) {
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		retentionPolicy := strings.Replace(policy, `"retention_days":0`, `"retention_days":1`, 1)
		if _, err := tx.Exec(ctx, register, tenant, "IN", "POLICY", "account-erasure", 2, true, "", "", evidence, retentionPolicy, catalog,
			"PUBLISH_ERASURE_POLICY", requester, approver); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, head, tenant, "IN", "POLICY", "account-erasure", 2); err != nil {
			t.Fatal(err)
		}
		retentionChange, retentionCorrelation := "change-"+strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", ""), uuid.NewString()
		if _, err := tx.Exec(ctx, `INSERT INTO admin.changes(id,revision,tenant_id,country,command,risk,status,requested_by,approved_by,created_at,updated_at)
            VALUES($1,2,$2,'IN',jsonb_build_object('domain','POLICY','action','ERASE_SAVED_ADDRESSES','target_id',$3::text,'correlation_id',$4::text,
            'payload',jsonb_build_object('jurisdiction','IN','expected_revision',2,'evidence_id',$5::text)),'HIGH','EXECUTED',$6,$7,now(),now())`,
			retentionChange, tenant, subject, retentionCorrelation, evidence, requester, approver); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO admin.operation_events(tenant_id,country,actor_id,action,target_id,outcome,reason,correlation_id,created_at)
            VALUES($1,'IN',$2,'POLICY.ERASE_SAVED_ADDRESSES',$3,'SUCCEEDED','FOUR_EYES_APPROVED',$4,clock_timestamp())`, tenant, approver, subject, retentionCorrelation); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SET LOCAL ROLE planext4u_commerce_owner`); err != nil {
			t.Fatal(err)
		}
		var days *int
		if err := tx.QueryRow(ctx, `SELECT configuration.scoped_account_erasure_retention_days($1,'IN',$2,2,$3,$4,'transaction.saved_addresses')`,
			tenant, subject, evidence, catalog).Scan(&days); err != nil || days == nil || *days != 1 {
			t.Fatalf("new retention policy was not authoritative: %v %v", days, err)
		}
		if _, err := tx.Exec(ctx, `SET LOCAL ROLE planext4u_admin_runtime`); err != nil {
			t.Fatal(err)
		}
		check(tx.QueryRow(ctx, `SELECT commerce.execute_saved_address_erasure($1,'IN',$2,$3,2,$4,$5)`, tenant, subject, retentionChange, evidence, catalog), "BLOCKED")
	})
	if f.service.deps.CashWallet != nil {
		// The shared carrier fixture deliberately leaves an unrelated hold to
		// prove that shipping authority survives other wallet activity. Erasure
		// requires a quiescent pool and must wait for its ordinary release.
		check(admin.QueryRow(ctx, erase, tenant, subject, change, evidence, catalog), "BLOCKED")
		rows, err := root.Query(ctx, `SELECT id::text FROM wallet.cash_reservations
            WHERE tenant_id=$1 AND country='IN' AND customer_identity_id=$2 AND source_kind='CATALOG'
                AND (source_reference LIKE 'later-hold-%' OR source_reference LIKE 'unrelated-hold-%') AND state='RESERVED'`, tenant, subject)
		if err != nil {
			t.Fatal(err)
		}
		var reservations []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			reservations = append(reservations, id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil || len(reservations) != 2 {
			t.Fatalf("expected the two original unrelated wallet holds: %d %v", len(reservations), err)
		}
		for _, reservation := range reservations {
			if released, _, err := f.service.deps.CashWallet.Release(ctx, cashScope(f.scope), "privacy-release-"+uuid.NewString(), reservation); err != nil || released.State != "RELEASED" {
				t.Fatalf("release original pending wallet reservation: %v", err)
			}
		}
	}
	snapshot := func() []byte {
		t.Helper()
		var raw []byte
		if err := root.QueryRow(ctx, `SELECT jsonb_build_array(
            (SELECT jsonb_agg(to_jsonb(o) ORDER BY id) FROM ordering.orders o WHERE tenant_id=$1),
            (SELECT jsonb_agg(to_jsonb(s) ORDER BY id) FROM ordering.shipments s WHERE tenant_id=$1),
            (SELECT jsonb_agg(to_jsonb(a) ORDER BY binding_id) FROM ordering.carrier_delivery_acknowledgments a WHERE tenant_id=$1),
            (SELECT jsonb_agg(to_jsonb(b) ORDER BY id) FROM fulfillment.carrier_product_bindings b WHERE tenant_id=$1),
            (SELECT jsonb_agg(to_jsonb(a) ORDER BY binding_id) FROM fulfillment.carrier_product_binding_authorizations a
                WHERE binding_id IN (SELECT id FROM fulfillment.carrier_product_bindings WHERE tenant_id=$1)),
            (SELECT jsonb_agg(to_jsonb(e) ORDER BY binding_id,sequence) FROM fulfillment.carrier_product_events e
                WHERE binding_id IN (SELECT id FROM fulfillment.carrier_product_bindings WHERE tenant_id=$1)),
            (SELECT jsonb_agg(to_jsonb(a) ORDER BY binding_id) FROM fulfillment.carrier_signed_delivery_attestations a
                WHERE binding_id IN (SELECT id FROM fulfillment.carrier_product_bindings WHERE tenant_id=$1)),
            (SELECT jsonb_agg(to_jsonb(t) ORDER BY id) FROM fulfillment.delivery_tasks t WHERE tenant_id=$1),
            (SELECT jsonb_agg(to_jsonb(e) ORDER BY id) FROM fulfillment.delivery_sync_outbox e WHERE tenant_id=$1),
            (SELECT jsonb_agg(to_jsonb(a) ORDER BY customer_identity_id,currency) FROM wallet.cash_accounts a WHERE tenant_id=$1),
            (SELECT jsonb_agg(to_jsonb(r) ORDER BY id) FROM wallet.cash_reservations r WHERE tenant_id=$1),
            (SELECT jsonb_agg(to_jsonb(p) ORDER BY id) FROM payment.payments p WHERE tenant_id=$1),
            (SELECT jsonb_agg(to_jsonb(w) ORDER BY id) FROM wallet.ledger_entries w WHERE tenant_id=$1),
            (SELECT jsonb_agg(to_jsonb(w) ORDER BY id) FROM wallet.cash_ledger_entries w WHERE tenant_id=$1),
            (SELECT jsonb_agg(to_jsonb(i) ORDER BY id) FROM commerce.checkout_place_intents i WHERE tenant_id=$1),
            (SELECT jsonb_agg(to_jsonb(c) ORDER BY idempotency_key) FROM commerce.checkout_commands c WHERE tenant_id=$1 AND command_type='PLACE'),
            (SELECT jsonb_agg(to_jsonb(q) ORDER BY id) FROM commerce.checkout_quotes q WHERE tenant_id=$1 AND id<>$2))`, tenant, f.quote.ID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	retainedBefore := snapshot()
	var ready bool
	if err := admin.QueryRow(ctx, `SELECT commerce.saved_address_erasure_ready()`).Scan(&ready); err != nil || !ready {
		t.Fatalf("paired carrier saved-address erasure is not ready: %v", err)
	}
	if f.service.deps.CashWallet == nil && c.delivered.Snapshot.WalletApplied.AmountMinor == 0 && len(c.delivered.Shipments) == 0 {
		erasure, err := admin.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer erasure.Rollback(ctx)
		check(erasure.QueryRow(ctx, erase, tenant, subject, change, evidence, catalog), "ERASED_RETAINING_HISTORY")
		other, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := other.Exec(ctx, `SET LOCAL lock_timeout='150ms'`); err != nil {
			t.Fatal(err)
		}
		down, err := os.ReadFile("../../migrations/commerce/000029_saved_address_carrier_restore.down.sql")
		if err != nil {
			t.Fatal(err)
		}
		_, blocked := other.Exec(ctx, string(down))
		other.Rollback(ctx)
		if blocked == nil || !strings.Contains(blocked.Error(), "lock timeout") {
			t.Fatalf("downgrade passed an in-flight carrier erasure: %v", blocked)
		}
		if err := erasure.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	} else {
		check(admin.QueryRow(ctx, erase, tenant, subject, change, evidence, catalog), "ERASED_RETAINING_HISTORY")
	}
	check(admin.QueryRow(ctx, erase, tenant, subject, change, evidence, catalog), "ERASED_RETAINING_HISTORY")
	assertErased := func() {
		t.Helper()
		var valid bool
		if err := owner.QueryRow(ctx, `SELECT NOT EXISTS (SELECT 1 FROM commerce.customer_addresses WHERE id=$1)
            AND EXISTS (SELECT 1 FROM commerce.checkout_quotes WHERE id=$2 AND address_retired_at IS NOT NULL AND NOT snapshot?'address')
            AND EXISTS (SELECT 1 FROM commerce.saved_address_erasure_receipts r WHERE change_id=$3
                AND retained_product_history_carrier AND length(retained_product_history_fingerprint)=64
                AND retained_product_history_cash IS NULL AND retained_product_history_proof_version IS NULL
                AND retained_product_history_shipments IS NULL AND retained_product_history_zero_points IS NULL
                AND retained_product_history_zero_shipped IS NULL AND retained_product_history_cash_shipped IS NULL)`,
			address, f.quote.ID, change).Scan(&valid); err != nil || !valid {
			t.Fatalf("saved address or its distinct immutable carrier receipt is wrong: %v", err)
		}
		if !bytes.Equal(retainedBefore, snapshot()) {
			t.Fatal("address erasure changed retained carrier, purchase or financial history")
		}
	}
	assertErased()
	for _, member := range []struct{ owner, name string }{
		{"commerce", "000029_saved_address_carrier_restore"}, {"ordering", "000031_saved_address_carrier_delivery"},
		{"fulfillment", "000042_saved_address_carrier_delivery"},
	} {
		t.Run("refuse used "+member.owner+" downgrade", func(t *testing.T) {
			raw, err := os.ReadFile("../../migrations/" + member.owner + "/" + member.name + ".down.sql")
			if err != nil {
				t.Fatal(err)
			}
			tx, err := root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if _, err := tx.Exec(ctx, string(raw)); err == nil || !strings.Contains(err.Error(), "roll-forward repair") {
				t.Fatalf("%s discarded a carrier erasure receipt: %v", member.owner, err)
			}
		})
	}
	restore, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer restore.Rollback(ctx)
	for _, pair := range [][2]string{{"customer_addresses", "address_erasure_scope_fence"}, {"checkout_quotes", "address_erasure_quote_fence"}, {"checkout_commands", "address_erasure_replay_fence"}} {
		if _, err := restore.Exec(ctx, `ALTER TABLE commerce.`+pair[0]+` DISABLE TRIGGER `+pair[1]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := restore.Exec(ctx, `INSERT INTO commerce.customer_addresses SELECT * FROM jsonb_populate_record(NULL::commerce.customer_addresses,$1::jsonb)`, addressRow); err != nil {
		t.Fatal(err)
	}
	if _, err := restore.Exec(ctx, `UPDATE commerce.checkout_quotes q SET snapshot=v.snapshot,address_retired_at=v.address_retired_at
        FROM jsonb_populate_record(NULL::commerce.checkout_quotes,$1::jsonb) v WHERE q.id=v.id`, quoteRow); err != nil {
		t.Fatal(err)
	}
	for _, raw := range [][]byte{addressReplay, quoteReplay} {
		if _, err := restore.Exec(ctx, `UPDATE commerce.checkout_commands c SET response_payload=v.response_payload,
            request_fingerprint=v.request_fingerprint,address_replay_retired_at=v.address_replay_retired_at
            FROM jsonb_populate_record(NULL::commerce.checkout_commands,$1::jsonb) v
            WHERE (c.tenant_id,c.country,c.customer_identity_id,c.command_type,c.idempotency_key)=
                (v.tenant_id,v.country,v.customer_identity_id,v.command_type,v.idempotency_key)`, raw); err != nil {
			t.Fatal(err)
		}
	}
	for _, pair := range [][2]string{{"customer_addresses", "address_erasure_scope_fence"}, {"checkout_quotes", "address_erasure_quote_fence"}, {"checkout_commands", "address_erasure_replay_fence"}} {
		if _, err := restore.Exec(ctx, `ALTER TABLE commerce.`+pair[0]+` ENABLE TRIGGER `+pair[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := restore.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	hold(true, 3)
	check(owner.QueryRow(ctx, reapply, tenant, subject, change), "BLOCKED")
	hold(false, 4)
	for _, fault := range []struct{ name, table, trigger, sql string }{
		{"missing signed delivery after restore", "fulfillment.carrier_signed_delivery_attestations", "carrier_signed_delivery_attestation_immutable",
			`DELETE FROM fulfillment.carrier_signed_delivery_attestations WHERE binding_id IN (SELECT id FROM fulfillment.carrier_product_bindings WHERE order_id=$1)`},
		{"changed checkout after restore", "", "",
			`UPDATE commerce.checkout_place_intents SET authorized_terms=authorized_terms||'{"unexpected_recovery":"unverified"}' WHERE progress->>'order_id'=$1`},
	} {
		t.Run(fault.name, func(t *testing.T) {
			tx, err := root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if fault.trigger != "" {
				if _, err := tx.Exec(ctx, `ALTER TABLE `+fault.table+` DISABLE TRIGGER `+fault.trigger); err != nil {
					t.Fatal(err)
				}
			}
			if tag, err := tx.Exec(ctx, fault.sql, c.delivered.ID); err != nil || tag.RowsAffected() == 0 {
				t.Fatalf("restore fault did not affect its exact source: %v", err)
			}
			if fault.trigger != "" {
				if _, err := tx.Exec(ctx, `ALTER TABLE `+fault.table+` ENABLE ALWAYS TRIGGER `+fault.trigger); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := tx.Exec(ctx, `SET LOCAL ROLE planext4u_commerce_owner`); err != nil {
				t.Fatal(err)
			}
			check(tx.QueryRow(ctx, reapply, tenant, subject, change), "BLOCKED")
			var present bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM commerce.customer_addresses WHERE id=$1)`, address).Scan(&present); err != nil || !present {
				t.Fatalf("blocked restore recovery removed the restored address: %v", err)
			}
		})
	}
	check(owner.QueryRow(ctx, reapply, tenant, subject, change), "VERIFIED")
	check(owner.QueryRow(ctx, reapply, tenant, subject, change), "VERIFIED")
	assertErased()
}

func testAddClosedRiderPurchaseToCarrierHistory(t *testing.T, c carrierCheckoutTestContext) {
	t.Helper()
	ctx, root, f := c.ctx, c.root, c.f
	key := func() string { return "privacy-rider-" + uuid.NewString() }
	tick := func() {
		var stamp time.Time
		if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&stamp); err != nil {
			t.Fatal(err)
		}
		f.now.Store(stamp.UnixNano())
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	tick()
	quote, _, err := f.service.Quote(ctx, f.scope, key(), QuoteRequest{CartRevision: f.quote.CartRevision,
		AddressID: f.quote.Address.ID, DeliverySlot: f.quote.Delivery.ID})
	if err != nil {
		t.Fatal(err)
	}
	placed, _, err := f.service.Place(ctx, f.scope, key(), quote.ID, payment.MethodRazorpay)
	if err != nil {
		t.Fatal(err)
	}
	tick()
	f.capture(t, placed.Payment)
	if count, err := f.payments.ProcessOutcomes(ctx, 10, f.service.ApplyProviderOutcome); err != nil || count != 1 {
		t.Fatalf("acknowledge original mixed-history Rider payment: %d %v", count, err)
	}
	tick()
	if count, err := f.service.RecoverPayments(ctx, 10); err != nil || count != 1 {
		t.Fatalf("recover original mixed-history Rider purchase: %d %v", count, err)
	}
	runtime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_runtime")
	riders, err := fulfillment.NewPostgresService(runtime, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	meals, err := food.NewPostgresService(c.transaction, f.payments, f.points, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	bridge, err := deliverysync.New(f.orders, meals, func(context.Context, string, string, string) (string, error) { return "", food.ErrNotFound })
	if err != nil {
		t.Fatal(err)
	}
	riders.SetDispatchAuthority(bridge)
	rider, territory := uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO fulfillment.policies(tenant_id,country,version,offer_ttl_seconds,location_ttl_seconds,
        chat_after_delivery_seconds,settlement_cooling_seconds,commission_basis_points,tax_basis_points,updated_at)
        VALUES($1,'IN','synthetic-carrier-privacy',60,60,60,0,0,0,clock_timestamp())`, f.scope.TenantID)
	exec(`INSERT INTO fulfillment.rider_profiles(id,tenant_id,country,rider_identity_id,revision,status,full_name,phone_masked,
        vehicle_type,vehicle_number,bank_reference,bank_status,zones,max_concurrent,documents,created_at,updated_at)
        VALUES(gen_random_uuid(),$1,'IN',$2,1,'APPROVED','Synthetic mixed-history rider','****0001','BIKE','SYNTHETIC',
        'synthetic-bank','VERIFIED',ARRAY['600001'],2,'[]',clock_timestamp(),clock_timestamp())`, f.scope.TenantID, rider)
	riderActor := fulfillment.Actor{TenantID: f.scope.TenantID, Country: "IN", Subject: rider, Roles: []string{"RIDER"}}
	dispatch := fulfillment.Actor{TenantID: f.scope.TenantID, Country: "IN", Subject: uuid.NewString(), Roles: []string{"DISPATCH"}, MFAVerified: true}
	tick()
	if _, _, err := riders.StartDuty(riderActor, key(), "600001"); err != nil {
		t.Fatal(err)
	}
	current, err := f.orders.Get(orderScope(f.scope), placed.Order.ID)
	if err != nil || len(current.Shipments) != 2 {
		t.Fatalf("mixed-history purchase did not use original two-merchant checkout: %v", err)
	}
	for _, part := range current.Shipments {
		for _, target := range []order.Status{order.StatusAccepted, order.StatusPacking, order.StatusReadyForHandover} {
			tick()
			updated, _, err := f.orders.TransitionShipment(orderScope(f.scope), key(), current.ID, part.ID, part.Revision,
				target, "VENDOR", "Prepare original mixed-history Rider shipment")
			if err != nil {
				t.Fatal(err)
			}
			part, _ = order.FindVendorShipment(updated, part.VendorID)
		}
		taskID, photo := uuid.NewString(), uuid.NewString()
		tick()
		task, err := riders.SeedTask(dispatch, fulfillment.TaskSeed{ID: taskID, OrderID: current.ID, ShipmentID: part.ID,
			OrderType: "PRODUCT", RegionID: "CHENNAI", TerritoryID: territory, ZoneID: "600001", DistanceMeters: 500,
			Earning: fulfillment.Money{AmountMinor: 3000, Currency: "INR"}, DeliveryOTP: "123456", CustomerID: f.scope.CustomerID, CounterpartyID: part.VendorID,
			Pickup:  fulfillment.Stop{Label: "Synthetic pickup", AddressToken: "pickup_token", Point: fulfillment.Point{Latitude: 13.0827, Longitude: 80.2707}},
			Dropoff: fulfillment.Stop{Label: "Synthetic dropoff", AddressToken: f.quote.Address.ID, Point: fulfillment.Point{Latitude: 13.083, Longitude: 80.271}}})
		if err != nil {
			t.Fatal(err)
		}
		task, _, err = riders.OfferTask(dispatch, key(), task.ID, task.Revision)
		if err != nil {
			t.Fatal(err)
		}
		tick()
		task, _, err = riders.AcceptOffer(riderActor, key(), task.ID, task.Revision)
		if err != nil {
			t.Fatal(err)
		}
		tick()
		task, _, err = riders.MarkPickedUp(riderActor, key(), task.ID, task.Revision)
		if err != nil {
			t.Fatal(err)
		}
		tick()
		riders.SetMediaValidator(productErasureMediaFixture{f.scope.TenantID, rider, taskID, photo})
		integrationfixture.ReadyDeliveryPhoto(t, ctx, root, f.scope.TenantID, "IN", rider, taskID, photo, f.clock())
		if _, _, err := riders.CompleteDelivery(riderActor, key(), task.ID, task.Revision,
			fulfillment.CompletionRequest{OTP: "123456", BlurredPhotoAssetID: photo}); err != nil {
			t.Fatal(err)
		}
		tick()
		if count, err := riders.ProcessDeliveryEvents(ctx, bridge, 10); err != nil || count != 3 {
			t.Fatalf("acknowledge original mixed-history Rider delivery: %d %v", count, err)
		}
	}
	tick()
	current, err = f.orders.Get(orderScope(f.scope), current.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.orders.Transition(orderScope(f.scope), key(), current.ID, current.Revision, order.StatusCompleted,
		"CUSTOMER", "Confirm original mixed-history Rider purchase"); err != nil {
		t.Fatal(err)
	}
}
