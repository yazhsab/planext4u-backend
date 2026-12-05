//go:build integration

package addressretention

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/checkout"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/order"
)

func TestPostgresSavedAddressErasureRetiresOnlyEligibleOwnerCopies(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "SAVED_ADDRESS_ERASURE_DATABASE_TEST_URL")
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	transaction := integrationfixture.RuntimePool(t, ctx, root, "planext4u_transaction_runtime")
	commerce := integrationfixture.RuntimePool(t, ctx, root, "planext4u_commerce_owner")
	var ready bool
	if err := admin.QueryRow(ctx, `SELECT commerce.saved_address_erasure_ready()`).Scan(&ready); err != nil || !ready {
		t.Fatalf("saved address readiness: %t, %v", ready, err)
	}
	clock := time.Now().UTC().Truncate(time.Microsecond)
	old := clock.Add(-7 * 24 * time.Hour)
	young := clock.Add(-12 * time.Hour)
	tenant, evidence := uuid.NewString(), uuid.NewString()
	requester, approver := uuid.NewString(), uuid.NewString()
	catalog := strings.Repeat("a", 64)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	insertPolicy := `INSERT INTO configuration.erasure_registry_versions
		(tenant_id,jurisdiction,kind,entity_id,revision,active,subject_id,field_id,evidence_id,terms,change_id,fingerprint,action,issuing_country,requested_by,approved_by,created_at)
		VALUES($1,$2,$3,$4,1,true,$5,$6,$7,$8,$9,$10,$11,'IN',$12,$13,clock_timestamp())`
	policyHead := func(country, kind, id string) {
		t.Helper()
		exec(`INSERT INTO configuration.erasure_registry_heads(tenant_id,jurisdiction,kind,entity_id,revision) VALUES($1,$2,$3,$4,1)`, tenant, country, kind, id)
	}
	exec(insertPolicy, tenant, "IN", "EVIDENCE", evidence, "", "", "", json.RawMessage(`{}`), uuid.NewString(), catalog, "REGISTER_ERASURE_EVIDENCE", requester, approver)
	policyHead("IN", "EVIDENCE", evidence)
	policy := json.RawMessage(`{"catalog_fingerprint":"` + catalog + `","rules":[{"field_id":"transaction.saved_addresses","trigger":"EFFECTIVE_ACCOUNT_DELETION","decision":"ERASE","retention_days":2}]}`)
	exec(insertPolicy, tenant, "IN", "POLICY", "account-erasure", "", "", evidence, policy, uuid.NewString(), catalog, "PUBLISH_ERASURE_POLICY", requester, approver)
	policyHead("IN", "POLICY", "account-erasure")

	const action = "POLICY.ERASE_SAVED_ADDRESSES"
	const createKey = "synthetic-address-create"
	const updateKey = "synthetic-address-update"
	const quoteKey = "synthetic-expired-quote"
	const purge = `SELECT commerce.execute_saved_address_erasure($1,$2,$3,$4,$5,$6,$7)`
	addressInput := checkout.Address{Label: "Synthetic address", Line1: "Synthetic private street", Locality: "Synthetic city", PostalCode: "600001", Latitude: 13.12, Longitude: 80.22}
	type fixture struct {
		scope                    checkout.Scope
		addressID, change, quote string
		store                    *checkout.PostgresStore
	}
	approve := func(subject string) string {
		t.Helper()
		change := "change-" + strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
		correlation := uuid.NewString()
		exec(`INSERT INTO admin.changes(id,revision,tenant_id,country,command,risk,status,requested_by,approved_by,created_at,updated_at)
			VALUES($1,2,$2,'IN',jsonb_build_object('domain','POLICY','action','ERASE_SAVED_ADDRESSES','target_id',$3::text,'correlation_id',$4::text,
			'payload',jsonb_build_object('jurisdiction','IN','expected_revision',1,'evidence_id',$5::text)),'HIGH','EXECUTED',$6,$7,now(),now())`, change, tenant, subject, correlation, evidence, requester, approver)
		exec(`INSERT INTO admin.operation_events(tenant_id,country,actor_id,action,target_id,outcome,reason,correlation_id,created_at)
			VALUES($1,'IN',$2,$3,$4,'SUCCEEDED','FOUR_EYES_APPROVED',$5,clock_timestamp())`, tenant, approver, action, subject, correlation)
		return change
	}
	newAddress := func(timestamp, due time.Time) fixture {
		t.Helper()
		scope := checkout.Scope{TenantID: tenant, Country: "IN", CustomerID: uuid.NewString()}
		store, err := checkout.NewPostgresStore(transaction, func() time.Time { return timestamp })
		if err != nil {
			t.Fatal(err)
		}
		v, _, err := store.CreateAddress(scope, createKey, "synthetic original draft", addressInput)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = store.UpdateAddress(scope, updateKey, "synthetic update draft", v.ID, 1, addressInput); err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'synthetic',$1,$3)`, scope.CustomerID, tenant, old)
		exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at) VALUES($1,$2,'SCHEDULED',$3,$4)`, uuid.NewString(), scope.CustomerID, old.Add(-time.Hour), due)
		return fixture{scope: scope, addressID: v.ID, change: approve(scope.CustomerID), store: store}
	}
	seedQuoteWithKey := func(f *fixture, expires time.Time, routed bool, key string) {
		t.Helper()
		f.quote = uuid.NewString()
		value := map[string]any{"id": f.quote, "address": map[string]any{"id": f.addressID, "line1": addressInput.Line1},
			"total": map[string]any{"amount_minor": 4250, "currency": "INR"}, "tax": map[string]any{"amount_minor": 250, "currency": "INR"}, "expires_at": expires.Format(time.RFC3339Nano)}
		if routed {
			value["qcommerce_route"] = map[string]any{"destination": map[string]any{"address_id": f.addressID}}
		}
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = transaction.Exec(ctx, `INSERT INTO commerce.checkout_quotes(id,tenant_id,country,customer_identity_id,cart_id,cart_revision,pricing_policy_version,request_fingerprint,snapshot,created_at,expires_at)
			VALUES($1,$2,'IN',$3,gen_random_uuid(),1,'v1',$4,$5,$6,$7)`, f.quote, tenant, f.scope.CustomerID, catalog, body, old, expires); err != nil {
			t.Fatal("runtime quote insert", err)
		}
		if _, err = transaction.Exec(ctx, `INSERT INTO commerce.checkout_commands(tenant_id,country,customer_identity_id,command_type,idempotency_key,request_fingerprint,response_payload,created_at)
			VALUES($1,'IN',$2,'QUOTE',$3,$4,$5,$6)`, tenant, f.scope.CustomerID, key, catalog, body, old); err != nil {
			t.Fatal("runtime replay insert", err)
		}
		if _, err = transaction.Exec(ctx, `UPDATE commerce.checkout_commands SET response_payload=response_payload
			WHERE tenant_id=$1 AND country='IN' AND customer_identity_id=$2 AND command_type='QUOTE' AND idempotency_key=$3`, tenant, f.scope.CustomerID, key); err != nil {
			t.Fatal("runtime replay update", err)
		}
	}
	seedQuote := func(f *fixture, expires time.Time, routed bool) { seedQuoteWithKey(f, expires, routed, quoteKey) }
	check := func(f fixture, want string) {
		t.Helper()
		var result string
		if err := admin.QueryRow(ctx, purge, tenant, f.scope.Country, f.scope.CustomerID, f.change, 1, evidence, catalog).Scan(&result); err != nil || result != want {
			t.Fatalf("erasure outcome %q, want %q: %v", result, want, err)
		}
	}
	checkSaved := func(f fixture) {
		t.Helper()
		if got, found, err := f.store.Address(f.scope, f.addressID); err != nil || !found || got.Line1 != addressInput.Line1 {
			t.Fatalf("blocked address disappeared: found %t, %v", found, err)
		}
	}
	for _, tc := range []struct {
		name      string
		timestamp time.Time
		due       time.Time
		seed      func(*fixture)
	}{
		{"retention window", young, old, nil},
		{"recovery period", old, clock.Add(time.Hour), nil},
		{"active quote", old, old, func(f *fixture) { seedQuote(f, clock.Add(time.Hour), false) }},
		{"quote route", old, old, func(f *fixture) { seedQuote(f, old.Add(time.Hour), true) }},
		{"historical order", old, old, func(f *fixture) {
			exec(`INSERT INTO ordering.orders(id,tenant_id,country,customer_identity_id,revision,status,checkout_snapshot,allowed_actions,created_at,updated_at)
				VALUES(gen_random_uuid(),$1,'IN',$2,1,'COMPLETED',jsonb_build_object('address',jsonb_build_object('address_id',$3::text)),'{}',$4,$4)`, tenant, f.scope.CustomerID, f.addressID, old)
		}},
		{"orphaned provider replay", old, old, func(f *fixture) {
			exec(`INSERT INTO booking.idempotency_records(tenant_id,country,subject_id,idempotency_key,request_fingerprint,response_payload,created_at)
				VALUES($1,'IN',gen_random_uuid(),'provider-address-snapshot',$2,jsonb_build_object('service_address',jsonb_build_object('address_id',$3::text)),$4)`, tenant, catalog, f.addressID, old)
		}},
		{"global hold", old, old, func(f *fixture) {
			id := uuid.NewString()
			exec(insertPolicy, tenant, "GLOBAL", "HOLD", id, f.scope.CustomerID, "*", evidence, json.RawMessage(`{}`), uuid.NewString(), catalog, "PLACE_ERASURE_HOLD", requester, approver)
			policyHead("GLOBAL", "HOLD", id)
		}},
		{"mismatched quote replay", old, old, func(f *fixture) {
			seedQuote(f, old.Add(time.Hour), false)
			exec(`UPDATE commerce.checkout_commands SET response_payload=response_payload||'{"warnings":["unmatched"]}'::jsonb
				WHERE tenant_id=$1 AND country='IN' AND customer_identity_id=$2 AND command_type='QUOTE'`, tenant, f.scope.CustomerID)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAddress(tc.timestamp, tc.due)
			if tc.seed != nil {
				tc.seed(&f)
			}
			check(f, "BLOCKED")
			checkSaved(f)
		})
	}

	f := newAddress(old, old)
	seedQuote(&f, old.Add(time.Hour), false)
	foreign := f.scope
	foreign.Country = "NG"
	other, _, err := f.store.CreateAddress(foreign, createKey, "foreign scope", addressInput)
	if err != nil {
		t.Fatal(err)
	}
	missing := f
	missing.change = "change-" + strings.Repeat("b", 64)
	check(missing, "BLOCKED")
	checkSaved(f)
	if _, err = transaction.Exec(ctx, purge, tenant, "IN", f.scope.CustomerID, f.change, 1, evidence, catalog); err == nil {
		t.Fatal("transaction runtime directly invoked erasure")
	}
	if _, err = admin.Exec(ctx, `DELETE FROM commerce.customer_addresses WHERE id=$1`, f.addressID); err == nil {
		t.Fatal("administrator received direct address delete")
	}
	writer, err := transaction.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback(ctx)
	if _, err = writer.Exec(ctx, `UPDATE commerce.customer_addresses SET label=label WHERE id=$1`, f.addressID); err != nil {
		t.Fatal(err)
	}
	check(f, "BLOCKED")
	if err = writer.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	trial, err := admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer trial.Rollback(ctx)
	var result string
	if err = trial.QueryRow(ctx, purge, tenant, "IN", f.scope.CustomerID, f.change, 1, evidence, catalog).Scan(&result); err != nil || result != "ERASED" {
		t.Fatalf("eligible owner transaction: %q, %v", result, err)
	}
	if err = trial.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var manifestCount int
	if err = commerce.QueryRow(ctx, `SELECT count(*) FROM commerce.saved_address_restore_manifests WHERE change_id=$1`, f.change).Scan(&manifestCount); err != nil || manifestCount != 0 {
		t.Fatalf("rolled-back erasure retained a manifest: %d, %v", manifestCount, err)
	}
	checkSaved(f)
	check(f, "ERASED")
	check(f, "ERASED")
	if _, found, err := f.store.Address(f.scope, f.addressID); err != nil || found {
		t.Fatalf("address book row survived: %t, %v", found, err)
	}
	if _, found, err := f.store.Address(foreign, other.ID); err != nil || !found {
		t.Fatalf("foreign address removed: %t, %v", found, err)
	}
	if _, _, err = f.store.CreateAddress(f.scope, createKey, "synthetic original draft", addressInput); !errors.Is(err, checkout.ErrAddressNotFound) {
		t.Fatalf("retired address replay resumed: %v", err)
	}
	if _, _, err = f.store.CreateAddress(f.scope, "new-synthetic-address", "new request", addressInput); err == nil {
		t.Fatal("erased owner recreated its address book")
	} else {
		var rejected *pgconn.PgError
		if !errors.As(err, &rejected) || rejected.Code != "P4E02" {
			t.Fatalf("expected scoped resurrection fence: %v", err)
		}
	}
	if _, _, err = f.store.LoadQuote(f.scope, quoteKey, "retired request"); !errors.Is(err, checkout.ErrQuoteExpired) {
		t.Fatalf("retired quote replay resumed: %v", err)
	}
	if _, found, err := f.store.Quote(f.scope, f.quote); err != nil || found {
		t.Fatalf("redacted quote remained usable: %t, %v", found, err)
	}
	var removed, retired, redacted, quoteReplay int
	var preserved bool
	if err = commerce.QueryRow(ctx, `SELECT e.addresses_removed,e.address_replays_retired,e.quote_addresses_redacted,e.quote_replays_retired,
		NOT q.snapshot ? 'address' AND NOT c.response_payload ? 'address' AND q.snapshot=c.response_payload
		AND q.snapshot #>> '{total,amount_minor}'='4250' AND q.snapshot #>> '{tax,amount_minor}'='250'
		AND c.request_fingerprint=repeat('0',64)
		FROM commerce.saved_address_erasure_receipts e JOIN commerce.checkout_quotes q USING(tenant_id,country,customer_identity_id)
		JOIN commerce.checkout_commands c USING(tenant_id,country,customer_identity_id)
		WHERE e.change_id=$1 AND c.command_type='QUOTE'`, f.change).Scan(&removed, &retired, &redacted, &quoteReplay, &preserved); err != nil ||
		removed != 1 || retired != 2 || redacted != 1 || quoteReplay != 1 || !preserved {
		t.Fatalf("counts or quote financial terms changed: %d/%d/%d/%d, preserved %t, %v", removed, retired, redacted, quoteReplay, preserved, err)
	}
	if _, err = commerce.Exec(ctx, `DELETE FROM commerce.saved_address_erasure_receipts WHERE change_id=$1`, f.change); err == nil {
		t.Fatal("owner removed the erasure receipt")
	}
	// Recreate the older rows as a privileged offline restore could, while
	// retaining the independently recovered current receipt.
	restore, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer restore.Rollback(ctx)
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{sql: `ALTER TABLE commerce.customer_addresses DISABLE TRIGGER address_erasure_scope_fence`},
		{sql: `INSERT INTO commerce.customer_addresses(id,tenant_id,country,customer_identity_id,label,line1,postal_code,locality,active,serviceable,created_at,updated_at)
			VALUES($1,$2,'IN',$3,'Synthetic restore','Restored private street','600001','Fixture city',true,true,$4,$4)`, args: []any{f.addressID, tenant, f.scope.CustomerID, old}},
		{sql: `ALTER TABLE commerce.customer_addresses ENABLE TRIGGER address_erasure_scope_fence`},
		{sql: `ALTER TABLE commerce.checkout_quotes DISABLE TRIGGER address_erasure_quote_fence`},
		{sql: `UPDATE commerce.checkout_quotes SET snapshot=snapshot||jsonb_build_object('address',jsonb_build_object('id',$2::text)),address_retired_at=NULL WHERE id=$1`, args: []any{f.quote, f.addressID}},
		{sql: `ALTER TABLE commerce.checkout_quotes ENABLE TRIGGER address_erasure_quote_fence`},
		{sql: `ALTER TABLE commerce.checkout_commands DISABLE TRIGGER address_erasure_replay_fence`},
		{sql: `UPDATE commerce.checkout_commands SET response_payload=jsonb_build_object('id',$3::text,'line1','Restored private street'),address_replay_retired_at=NULL
			WHERE tenant_id=$1 AND country='IN' AND customer_identity_id=$2 AND command_type='ADDRESS_CREATE'`, args: []any{tenant, f.scope.CustomerID, f.addressID}},
		{sql: `ALTER TABLE commerce.checkout_commands ENABLE TRIGGER address_erasure_replay_fence`},
	} {
		if _, err = restore.Exec(ctx, statement.sql, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err = restore.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if addresses, err := f.store.Addresses(f.scope); err != nil || len(addresses) != 0 {
		t.Fatalf("restored address exposed: %d, %v", len(addresses), err)
	}
	if _, found, err := f.store.Quote(f.scope, f.quote); err != nil || found {
		t.Fatalf("restored quote exposed: %t, %v", found, err)
	}
	if _, _, err = f.store.CreateAddress(f.scope, createKey, "synthetic original draft", addressInput); !errors.Is(err, checkout.ErrAddressNotFound) {
		t.Fatalf("restored replay exposed: %v", err)
	}

	const reapply = `SELECT commerce.reapply_restored_saved_address_erasure($1,$2,$3,$4)`
	verifyRestore := func(f fixture, country, change, expected string) {
		t.Helper()
		var outcome string
		if err := commerce.QueryRow(ctx, reapply, tenant, country, f.scope.CustomerID, change).Scan(&outcome); err != nil || outcome != expected {
			t.Fatalf("restore reconciliation = %q, %v, want %s", outcome, err, expected)
		}
	}
	if _, err = admin.Exec(ctx, reapply, tenant, "IN", f.scope.CustomerID, f.change); err == nil {
		t.Fatal("admin runtime invoked offline physical restore")
	}
	if _, err = transaction.Exec(ctx, reapply, tenant, "IN", f.scope.CustomerID, f.change); err == nil {
		t.Fatal("transaction runtime invoked offline physical restore")
	}
	if _, err = commerce.Exec(ctx, `DELETE FROM commerce.saved_address_restore_manifests WHERE change_id=$1`, f.change); err == nil {
		t.Fatal("owner removed immutable restore manifest")
	}
	verifyRestore(f, "NG", f.change, "BLOCKED")
	verifyRestore(f, "IN", missing.change, "BLOCKED")
	// An earlier backup whose restored row fails the original cutoff cannot
	// be reconciled automatically, even with matching IDs and receipt.
	setRestoredTime := func(when time.Time) {
		t.Helper()
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err = tx.Exec(ctx, `ALTER TABLE commerce.customer_addresses DISABLE TRIGGER address_erasure_scope_fence`); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `UPDATE commerce.customer_addresses SET updated_at=$2 WHERE id=$1`, f.addressID, when); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `ALTER TABLE commerce.customer_addresses ENABLE TRIGGER address_erasure_scope_fence`); err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	setRestoredTime(clock)
	verifyRestore(f, "IN", f.change, "BLOCKED")
	setRestoredTime(old)
	lockedAddress, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lockedAddress.Rollback(ctx)
	if _, err = lockedAddress.Exec(ctx, `SELECT id FROM commerce.customer_addresses WHERE id=$1 FOR UPDATE`, f.addressID); err != nil {
		t.Fatal(err)
	}
	verifyRestore(f, "IN", f.change, "BLOCKED")
	if err = lockedAddress.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	verifyRestore(f, "IN", f.change, "VERIFIED")
	verifyRestore(f, "IN", f.change, "VERIFIED")
	var restoredGone bool
	if err = commerce.QueryRow(ctx, `SELECT NOT EXISTS(SELECT 1 FROM commerce.customer_addresses WHERE id=$1)
		AND EXISTS(SELECT 1 FROM commerce.customer_addresses WHERE id=$2)
		AND EXISTS(SELECT 1 FROM commerce.checkout_quotes WHERE id=$3 AND address_retired_at IS NOT NULL
			AND NOT snapshot ? 'address' AND snapshot #>> '{tax,amount_minor}'='250')
		AND NOT EXISTS(SELECT 1 FROM commerce.checkout_commands WHERE tenant_id=$4 AND country='IN'
			AND customer_identity_id=$5 AND command_type IN ('ADDRESS_CREATE','ADDRESS_UPDATE','QUOTE')
			AND address_replay_retired_at IS NULL)`, f.addressID, other.ID, f.quote, tenant, f.scope.CustomerID).
		Scan(&restoredGone); err != nil || !restoredGone {
		t.Fatalf("physical restore reconciliation or isolation failed: %t, %v", restoredGone, err)
	}

	t.Run("receipt without exact restore manifest stays protected", func(t *testing.T) {
		legacy := newAddress(old, old)
		exec(`INSERT INTO commerce.saved_address_erasure_receipts(
			tenant_id,country,customer_identity_id,change_id,policy_revision,evidence_id,catalog_fingerprint,
			retention_days,addresses_removed,address_replays_retired,quote_addresses_redacted,quote_replays_retired)
			VALUES($1,'IN',$2,$3,1,$4,$5,2,1,0,0,0)`, tenant, legacy.scope.CustomerID, legacy.change, evidence, catalog)
		verifyRestore(legacy, "IN", legacy.change, "MANIFEST_UNAVAILABLE")
		var present bool
		if err := commerce.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM commerce.customer_addresses WHERE id=$1)`, legacy.addressID).
			Scan(&present); err != nil || !present {
			t.Fatalf("legacy restore guessed row evidence: %t, %v", present, err)
		}
		if addresses, err := legacy.store.Addresses(legacy.scope); err != nil || len(addresses) != 0 {
			t.Fatalf("legacy receipt failed to suppress restored data: %d, %v", len(addresses), err)
		}
	})

	t.Run("closed purchase history keeps purchased evidence and redacts an independent quote", func(t *testing.T) {
		f := newAddress(old, old)
		seedQuote(&f, old.Add(time.Hour), false)
		purchasedQuote := f.quote
		const unusedKey = "synthetic-unused-quote"
		seedQuoteWithKey(&f, young, false, unusedKey)
		unusedQuote := f.quote
		orderID, payID, reservationID := uuid.NewString(), uuid.NewString(), uuid.NewString()
		purchase := order.Order{
			ID: orderID, Status: order.StatusCompleted, Revision: 4, CreatedAt: old, UpdatedAt: old,
			Snapshot: order.CheckoutSnapshot{Address: order.AddressSnapshot{AddressID: f.addressID, PostalCode: "600001"},
				PaymentID: payID, ReservationID: reservationID, Total: order.Money{AmountMinor: 4250, Currency: "INR"},
				Tax: order.Money{AmountMinor: 250, Currency: "INR"}},
		}
		state, err := json.Marshal(purchase)
		if err != nil {
			t.Fatal(err)
		}
		snapshot, err := json.Marshal(purchase.Snapshot)
		if err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO ordering.orders(id,tenant_id,country,customer_identity_id,revision,status,checkout_snapshot,allowed_actions,created_at,updated_at,state_snapshot)
			VALUES($1,$2,'IN',$3,4,'COMPLETED',$4,'{}',$5,$5,$6)`, orderID, tenant, f.scope.CustomerID, snapshot, old, state)
		exec(`INSERT INTO ordering.timeline_events(order_id,status,actor,created_at) VALUES($1,'COMPLETED','CUSTOMER',$2)`, orderID, old)
		exec(`INSERT INTO ordering.delivery_proofs(order_id,policy_version,otp_verified) VALUES($1,'v1',true)`, orderID)
		exec(`INSERT INTO commerce.checkout_place_intents(id,tenant_id,country,customer_identity_id,idempotency_key,request_fingerprint,authorized_terms,progress,state,created_at,updated_at)
			VALUES(gen_random_uuid(),$1,'IN',$2,'historical-place-intent',$3,jsonb_build_object('Quote',(SELECT snapshot FROM commerce.checkout_quotes WHERE id=$4)),
			jsonb_build_object('order_id',$5::text,'payment_id',$6::text),'COMPLETED',$7,$7)`, tenant, f.scope.CustomerID, catalog, purchasedQuote, orderID, payID, old)
		exec(`INSERT INTO commerce.checkout_processes(payment_id,tenant_id,country,customer_identity_id,process_type,reservation_id,order_id,created_at,recovery_next_at)
			VALUES($1,$2,'IN',$3,'CHECKOUT',$4,$5,$6,clock_timestamp())`, payID, tenant, f.scope.CustomerID, reservationID, orderID, old)
		const placeKey = "historical-place-replay"
		const placeFingerprint = "stored checkout request"
		fingerprint := sha256.Sum256([]byte(placeFingerprint))
		placed := checkout.PlaceResult{Order: purchase, Quote: checkout.Quote{ID: purchasedQuote, Address: checkout.Address{ID: f.addressID, Line1: addressInput.Line1}}}
		placeJSON, err := json.Marshal(placed)
		if err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO commerce.checkout_commands(tenant_id,country,customer_identity_id,command_type,idempotency_key,request_fingerprint,response_payload,created_at)
			VALUES($1,'IN',$2,'PLACE',$3,$4,$5,$6)`, tenant, f.scope.CustomerID, placeKey, hex.EncodeToString(fingerprint[:]), placeJSON, old)

		check(f, "BLOCKED") // Open payment recovery.
		checkSaved(f)
		exec(`UPDATE commerce.checkout_processes SET recovery_next_at=NULL WHERE payment_id=$1`, payID)
		taskID := uuid.NewString()
		exec(`INSERT INTO fulfillment.delivery_tasks(id,tenant_id,country,order_id,order_type,region_id,territory_id,zone_id,revision,status,pickup,dropoff,distance_meters,earning_minor,currency,delivery_otp_digest,updated_at)
			VALUES($1,$2,'IN',$3,'PRODUCT','test-region','test-territory','test-zone',1,'OUT_FOR_DELIVERY','{}','{}',100,100,'INR',decode('01','hex'),$4)`, taskID, tenant, orderID, old)
		check(f, "BLOCKED") // Open delivery task.
		checkSaved(f)
		exec(`UPDATE fulfillment.delivery_tasks SET status='DELIVERED',delivered_at=$2 WHERE id=$1`, taskID, old)
		exec(`INSERT INTO fulfillment.delivery_sync_outbox(id,tenant_id,country,task_id,task_revision,payload,next_attempt_at,created_at)
			VALUES(gen_random_uuid(),$1,'IN',$2,1,'{}',$3,$3)`, tenant, taskID, old)
		check(f, "BLOCKED") // Open delivery synchronization.
		exec(`UPDATE fulfillment.delivery_sync_outbox SET completed_at=$2 WHERE task_id=$1`, taskID, old)
		check(f, "BLOCKED") // Unused copy still inside retention.
		checkSaved(f)
		aged := old.Add(time.Hour)
		exec(`UPDATE commerce.checkout_quotes SET expires_at=$2,snapshot=jsonb_set(snapshot,'{expires_at}',to_jsonb($3::text)) WHERE id=$1`, unusedQuote, aged, aged.Format(time.RFC3339Nano))
		exec(`UPDATE commerce.checkout_commands SET response_payload=(SELECT snapshot FROM commerce.checkout_quotes WHERE id=$4),created_at=$5
			WHERE tenant_id=$1 AND country='IN' AND customer_identity_id=$2 AND command_type='QUOTE' AND idempotency_key=$3`, tenant, f.scope.CustomerID, unusedKey, unusedQuote, young)
		check(f, "BLOCKED") // The quote is eligible, but its replay is still within retention.
		checkSaved(f)
		exec(`UPDATE commerce.checkout_commands SET created_at=$4
			WHERE tenant_id=$1 AND country='IN' AND customer_identity_id=$2 AND command_type='QUOTE' AND idempotency_key=$3`, tenant, f.scope.CustomerID, unusedKey, old)

		check(f, "BLOCKED") // Legacy product links cannot prove a new erasure.
		checkSaved(f)
		// Reproduce a previously committed legacy receipt in this disposable
		// fixture. Its current retry and manifest remain supported.
		legacy, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer legacy.Rollback(ctx)
		if _, err = legacy.Exec(ctx, `ALTER TABLE commerce.saved_address_erasure_receipts DISABLE TRIGGER saved_address_receipt_product_closure;
			SET LOCAL ROLE planext4u_commerce_owner`); err != nil {
			t.Fatal(err)
		}
		var legacyOutcome string
		if err = legacy.QueryRow(ctx, `SELECT commerce.execute_saved_address_erasure_before_product($1,$2,$3,$4,$5,$6,$7)`,
			tenant, f.scope.Country, f.scope.CustomerID, f.change, 1, evidence, catalog).Scan(&legacyOutcome); err != nil || legacyOutcome != "ERASED_RETAINING_HISTORY" {
			t.Fatalf("previous receipt fixture: %q, %v", legacyOutcome, err)
		}
		if _, err = legacy.Exec(ctx, `ALTER TABLE commerce.saved_address_erasure_receipts ENABLE TRIGGER saved_address_receipt_product_closure`); err != nil {
			t.Fatal(err)
		}
		if err = legacy.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		check(f, "ERASED_RETAINING_HISTORY")
		check(f, "ERASED_RETAINING_HISTORY")
		var receipt *string
		if err = admin.QueryRow(ctx, `SELECT commerce.saved_address_erasure_status($1,'IN',$2)`, tenant, f.change).Scan(&receipt); err != nil || receipt == nil || *receipt != "ERASED_RETAINING_HISTORY" {
			t.Fatalf("scoped outcome receipt %v, %v", receipt, err)
		}
		if err = admin.QueryRow(ctx, `SELECT commerce.saved_address_erasure_status($1,'NG',$2)`, tenant, f.change).Scan(&receipt); err != nil || receipt != nil {
			t.Fatalf("foreign outcome receipt %v, %v", receipt, err)
		}
		if _, found, err := f.store.Address(f.scope, f.addressID); err != nil || found {
			t.Fatalf("separable address still visible: %t, %v", found, err)
		}
		if _, _, err = f.store.CreateAddress(f.scope, createKey, "synthetic original draft", addressInput); !errors.Is(err, checkout.ErrAddressNotFound) {
			t.Fatalf("separable address replay still visible: %v", err)
		}
		if replay, found, err := f.store.LoadPlace(f.scope, placeKey, placeFingerprint); err != nil || !found || replay.Order.ID != orderID || replay.Quote.Address.ID != f.addressID {
			t.Fatalf("protected checkout recovery changed: %t, %v", found, err)
		}
		orders, err := order.NewPostgresService(transaction, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		got, err := orders.Get(order.Scope{TenantID: tenant, Country: "IN", CustomerID: f.scope.CustomerID}, orderID)
		if err != nil || got.Snapshot.Address.AddressID != f.addressID || got.Snapshot.Total.AmountMinor != 4250 {
			t.Fatalf("protected order reader changed: %+v, %v", got, err)
		}
		var onlyUnusedRedacted bool
		if err = commerce.QueryRow(ctx, `SELECT bought.snapshot ? 'address' AND bought.address_retired_at IS NULL
			AND NOT unused.snapshot ? 'address' AND unused.snapshot #>> '{tax,amount_minor}'='250' AND unused.address_retired_at IS NOT NULL
			AND NOT replay.response_payload ? 'address' AND replay.response_payload=unused.snapshot
			AND receipts.quote_addresses_redacted=1 AND receipts.quote_replays_retired=1
			FROM commerce.checkout_quotes bought,commerce.checkout_quotes unused,commerce.checkout_commands replay,commerce.saved_address_erasure_receipts receipts
			WHERE bought.id=$1 AND unused.id=$2 AND replay.tenant_id=receipts.tenant_id AND replay.country=receipts.country
			AND replay.customer_identity_id=receipts.customer_identity_id AND replay.command_type='QUOTE' AND replay.idempotency_key=$3 AND receipts.change_id=$4`,
			purchasedQuote, unusedQuote, unusedKey, f.change).Scan(&onlyUnusedRedacted); err != nil || !onlyUnusedRedacted {
			t.Fatalf("protected/independent quote mismatch: %t, %v", onlyUnusedRedacted, err)
		}
		verifyRestore(f, "IN", f.change, "VERIFIED")
		if err = commerce.QueryRow(ctx, `SELECT snapshot ? 'address' AND address_retired_at IS NULL
			AND snapshot #>> '{total,amount_minor}'='4250' FROM commerce.checkout_quotes WHERE id=$1`, purchasedQuote).
			Scan(&onlyUnusedRedacted); err != nil || !onlyUnusedRedacted {
			t.Fatalf("recovery modified the retained purchased quote: %t, %v", onlyUnusedRedacted, err)
		}
	})

	t.Run("rollback protects recorded restore evidence", func(t *testing.T) {
		items, err := migrations.Discover("../../migrations")
		if err != nil {
			t.Fatal(err)
		}
		var manifestMigration []migrations.Migration
		for _, item := range items {
			if item.Service == "commerce" && item.Version == 16 {
				manifestMigration = append(manifestMigration, item)
			}
		}
		if len(manifestMigration) != 1 {
			t.Fatal("saved-address restore manifest migration missing")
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
		if err = runner.Down(ctx, manifestMigration, "commerce", 1); err == nil ||
			!strings.Contains(err.Error(), "cannot discard saved address restore evidence") {
			t.Fatalf("expected rollback to preserve committed evidence: %v", err)
		}
		var protected bool
		if err = conn.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM platform_migrations.applied WHERE service='commerce' AND version=16)
			AND EXISTS(SELECT 1 FROM commerce.saved_address_restore_manifests WHERE change_id=$1)`, f.change).Scan(&protected); err != nil || !protected {
			t.Fatalf("rollback changed the manifest or migration ledger: %t, %v", protected, err)
		}
	})
}
