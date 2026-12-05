//go:build integration

package addressretention

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/booking"
	"github.com/yazhsab/planext4u-backend/internal/checkout"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

func TestPostgresSavedAddressErasureRetainsClosedBookingEvidence(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "SAVED_ADDRESS_CLOSED_BOOKING_ERASURE_DATABASE_TEST_URL")
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	commerce := integrationfixture.RuntimePool(t, ctx, root, "planext4u_commerce_owner")
	transaction := integrationfixture.RuntimePool(t, ctx, root, "planext4u_transaction_runtime")
	bookingRuntime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_booking_runtime")
	paymentRuntime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_payment_runtime")
	walletRuntime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_wallet_runtime")
	const country = "IN"
	const addressKey = "synthetic-booking-address"
	const addressDraft = "synthetic booking address draft"
	const createKey = "synthetic-address-retention-booking-create"
	const acceptKey = "synthetic-address-retention-booking-accept"
	const acceptReason = "Provider accepted appointment"
	const otpKey = "booking-otp-test-key-32-bytes!!!"
	const erase = `SELECT commerce.execute_saved_address_erasure($1,$2,$3,$4,$5,$6,$7)`
	const reapply = `SELECT commerce.reapply_restored_saved_address_erasure($1,$2,$3,$4)`
	const bookingProof = `SELECT booking.saved_address_closed_history_fingerprint($1,$2,$3,ARRAY[$4::uuid])`
	tenant, subject, vendor, asset := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond).Add(-7 * 24 * time.Hour)
	clock := func() time.Time { return now }
	addressScope := checkout.Scope{TenantID: tenant, Country: country, CustomerID: subject}
	bookingScope := booking.Scope{TenantID: tenant, Country: country, CustomerID: subject}
	customer := booking.Actor{TenantID: tenant, Country: country, Subject: subject, Roles: []string{"CUSTOMER"}}
	provider := booking.Actor{TenantID: tenant, Country: country, Subject: vendor, Roles: []string{"SERVICE_VENDOR"}}

	store, err := checkout.NewPostgresStore(transaction, clock)
	if err != nil {
		t.Fatal(err)
	}
	draft := checkout.Address{Label: "Synthetic", Line1: "42 Synthetic Booking Lane", Locality: "Synthetic city", PostalCode: "600001", Serviceable: true}
	address, _, err := store.CreateAddress(addressScope, addressKey, addressDraft, draft)
	if err != nil {
		t.Fatal("create saved address", err)
	}

	synthetic := &closedBookingPaymentProvider{}
	secret := []byte("synthetic-booking-erasure-secret-32-bytes")
	payments, err := payment.NewPostgresService(paymentRuntime, clock, map[payment.Method][]byte{payment.MethodRazorpay: secret}, map[payment.Method]payment.ProviderInitializer{payment.MethodRazorpay: synthetic})
	if err != nil {
		t.Fatal(err)
	}
	points, err := wallet.NewPostgresService(walletRuntime, clock, wallet.RewardPolicy{}, wallet.Program{})
	if err != nil {
		t.Fatal(err)
	}
	service, err := booking.NewPostgresService(bookingRuntime, payments, points, clock, []byte(otpKey))
	if err != nil {
		t.Fatal(err)
	}
	service.SetPayerResolver(func(_ context.Context, got booking.Scope) (payment.Payer, error) {
		if got != bookingScope {
			return payment.Payer{}, errors.New("unexpected payer scope")
		}
		return payment.Payer{Email: "fixture@example.test"}, nil
	})
	slot := seedClosedBookingOffering(t, ctx, root, tenant, vendor, now)
	hold, _, err := service.Hold(bookingScope, "synthetic-address-retention-booking-hold", slot, draft.PostalCode)
	if err != nil {
		t.Fatal("hold slot", err)
	}
	request := booking.CreateBookingRequest{HoldID: hold.ID, AddressID: address.ID, PaymentMethod: payment.MethodRazorpay}
	if hold.PriceQuote != nil {
		request.HoldQuoteFingerprint = hold.PriceQuote.Fingerprint
	}
	value, replay, err := service.Create(ctx, bookingScope, createKey, request)
	if err != nil || replay || value.Status != booking.StatusPendingPayment || value.Payment.Amount != (payment.Money{AmountMinor: 50000, Currency: "INR"}) {
		t.Fatalf("create full provider-funded booking: status %s, replay %t, amount %+v, %v", value.Status, replay, value.Payment.Amount, err)
	}
	initialRevision := value.Revision
	bookingID, paymentID := value.ID, value.Payment.ID
	now = now.Add(time.Second)
	body, err := json.Marshal(map[string]any{
		"event": "payment.captured",
		"payload": map[string]any{"payment": map[string]any{"entity": map[string]any{
			"id": "pay_booking_" + paymentID, "order_id": value.Payment.ProviderReference,
			"amount": value.Payment.Amount.AmountMinor, "currency": value.Payment.Amount.Currency, "status": "captured",
			"notes": map[string]string{"planext4u_payment_id": paymentID},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = payments.HandleProviderWebhook(payment.MethodRazorpay, payment.Sign(secret, body), "synthetic-capture-"+paymentID, body); err != nil {
		t.Fatal("accept verified capture", err)
	}
	if done, err := payments.ProcessOutcomes(ctx, 1, func(ctx context.Context, _ string, event payment.Payment) error {
		if event.ID != paymentID || event.OrderReference != bookingID {
			return errors.New("unexpected payment outcome")
		}
		return service.ApplyProviderOutcome(ctx, event)
	}); err != nil || done != 1 {
		t.Fatalf("acknowledge payment outbox: %d, %v", done, err)
	}
	now = now.Add(time.Second)
	value, _, err = service.ConfirmPayment(bookingScope, "synthetic-address-retention-confirm-payment", bookingID, initialRevision)
	if err != nil || value.Status != booking.StatusRequested || value.Payment.Status != payment.StatusCaptured {
		t.Fatalf("confirm payment: booking %s payment %s, %v", value.Status, value.Payment.Status, err)
	}
	acceptedFromRevision := value.Revision
	now = now.Add(time.Second)
	value, _, err = service.ProviderTransition(provider, acceptKey, bookingID, value.Revision, booking.StatusAccepted, acceptReason)
	if err != nil {
		t.Fatal("accept booking", err)
	}
	accepted, err := service.Get(customer, bookingID)
	if err != nil || accepted.StartOTP == "" {
		t.Fatalf("load authorized customer start code: %v", err)
	}
	for _, status := range []booking.Status{booking.StatusProviderEnRoute, booking.StatusArrived, booking.StatusStartOTPRequired} {
		now = now.Add(time.Second)
		value, _, err = service.ProviderTransition(provider, "synthetic-address-retention-transition-"+string(status), bookingID, value.Revision, status, "Provider progress")
		if err != nil {
			t.Fatalf("booking transition %s: %v", status, err)
		}
	}
	now = now.Add(time.Second)
	value, _, err = service.Start(provider, "synthetic-address-retention-start", bookingID, value.Revision, accepted.StartOTP)
	if err != nil {
		t.Fatal("start booked service", err)
	}
	now = now.Add(time.Second)
	value, _, err = service.ProviderTransition(provider, "synthetic-address-retention-evidence-required", bookingID, value.Revision, booking.StatusCompletionEvidenceRequired, "Work finished")
	if err != nil {
		t.Fatal("require completion evidence", err)
	}
	service.SetMediaValidator(closedBookingMediaValidator(func(_ context.Context, gotTenant, gotCountry, owner, gotAsset string, purpose media.Purpose, resources ...string) error {
		if gotTenant != tenant || gotCountry != country || owner != vendor || gotAsset != asset || purpose != media.PurposeServiceCompletion || len(resources) != 1 || resources[0] != bookingID {
			return media.ErrConflict
		}
		return nil
	}))
	now = now.Add(time.Second)
	value, _, err = service.Complete(provider, "synthetic-address-retention-complete", bookingID, value.Revision, asset)
	if err != nil || value.Status != booking.StatusCompletedPendingConfirmation {
		t.Fatalf("submit scoped completion proof: %s, %v", value.Status, err)
	}

	change, evidence, catalog := seedClosedBookingErasureApproval(t, ctx, root, tenant, subject, now)
	eraseArgs := []any{tenant, country, subject, change, 1, evidence, catalog}
	reapplyArgs := []any{tenant, country, subject, change}
	assertResult := func(q interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	}, statement, want string, args ...any) {
		t.Helper()
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		var got string
		if err := q.QueryRow(probeCtx, statement, args...).Scan(&got); err != nil || got != want {
			t.Fatalf("erasure result = %q, %v, want %q", got, err, want)
		}
	}
	assertNoReceipt := func() {
		t.Helper()
		var status *string
		if err := admin.QueryRow(ctx, `SELECT commerce.saved_address_erasure_status($1,$2,$3)`, tenant, country, change).Scan(&status); err != nil || status != nil {
			t.Fatalf("blocked or foreign result published a receipt: %v, %v", status, err)
		}
		if _, found, err := store.Address(addressScope, address.ID); err != nil || !found {
			t.Fatalf("blocked execution changed saved address: %t, %v", found, err)
		}
	}
	assertResult(admin, erase, "BLOCKED", eraseArgs...)
	assertNoReceipt()

	now = now.Add(time.Second)
	value, _, err = service.ConfirmCompletion(bookingScope, "synthetic-address-retention-confirm-completion", bookingID, value.Revision)
	if err != nil || value.Status != booking.StatusCompleted {
		t.Fatalf("confirm completed service: %s, %v", value.Status, err)
	}

	t.Run("blocks unresolved or cross-actor evidence", func(t *testing.T) {
		for _, blocker := range []struct {
			name, statement string
			args            []any
		}{
			{"refund", `UPDATE payment.payments SET status='REFUND_REQUESTED' WHERE id=$1`, []any{paymentID}},
			{"pending payment outcome", `UPDATE payment.outcome_deliveries SET generation=generation+1,next_attempt_at=clock_timestamp() WHERE payment_id=$1`, []any{paymentID}},
			{"dispute", `INSERT INTO booking.disputes(id,booking_id,opened_by,reason,status,created_at,updated_at) VALUES(gen_random_uuid(),$1,$2,'Synthetic dispute','OPEN',$3,$3)`, []any{bookingID, subject, now}},
			{"balance", `INSERT INTO booking.final_balance_intents(id,tenant_id,country,customer_identity_id,booking_id,idempotency_key,fingerprint,authorized_revision,original_payment_id,original_payment_method,
				price_minor,advance_minor,amount_minor,currency,payment_method,state,expires_at,created_at,updated_at)
				VALUES(gen_random_uuid(),$1,'IN',$2,$3,'synthetic-extra-balance',$4,1,$5,'RAZORPAY',50000,10000,40000,'INR','RAZORPAY','AUTHORIZED',$6,$7,$7)`,
				[]any{tenant, subject, bookingID, catalog, paymentID, now.Add(time.Hour), now}},
			{"foreign actor with copied replay", `INSERT INTO booking.idempotency_records
				SELECT tenant_id,country,$3,idempotency_key,request_fingerprint,response_payload,created_at
				FROM booking.idempotency_records WHERE tenant_id=$1 AND country='IN' AND subject_id=$2
				AND idempotency_key LIKE 'confirm-completion:%'`, []any{tenant, subject, uuid.NewString()}},
			{"foreign country with copied replay", `INSERT INTO booking.idempotency_records
				SELECT tenant_id,'NG',subject_id,idempotency_key,request_fingerprint,response_payload,created_at
				FROM booking.idempotency_records WHERE tenant_id=$1 AND country='IN' AND subject_id=$2
				AND idempotency_key LIKE 'confirm-completion:%'`, []any{tenant, subject}},
		} {
			t.Run(blocker.name, func(t *testing.T) {
				tx, err := root.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback(ctx)
				execClosedBookingSQL(t, ctx, tx, blocker.statement, blocker.args...)
				execClosedBookingSQL(t, ctx, tx, `SET LOCAL ROLE planext4u_admin_runtime`)
				assertResult(tx, erase, "BLOCKED", eraseArgs...)
				if err := tx.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
				assertNoReceipt()
			})
		}
	})
	t.Run("locked booking remains untouched", func(t *testing.T) {
		locker, err := bookingRuntime.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer locker.Rollback(ctx)
		execClosedBookingSQL(t, ctx, locker, `SELECT 1 FROM booking.bookings WHERE id=$1 FOR UPDATE`, bookingID)
		assertResult(admin, erase, "BLOCKED", eraseArgs...)
		assertNoReceipt()
	})

	var beforeAddress, beforeReplay []byte
	if err := root.QueryRow(ctx, `SELECT to_jsonb(a),to_jsonb(c)
		FROM commerce.customer_addresses a JOIN commerce.checkout_commands c USING (tenant_id,country,customer_identity_id)
		WHERE a.id=$1 AND c.command_type='ADDRESS_CREATE' AND c.idempotency_key=$2`, address.ID, addressKey).Scan(&beforeAddress, &beforeReplay); err != nil {
		t.Fatal("capture pre-erasure owner copies", err)
	}
	retained := closedBookingEvidence(t, ctx, root, tenant, bookingID, paymentID)
	assertRetained := func() {
		t.Helper()
		if got := closedBookingEvidence(t, ctx, root, tenant, bookingID, paymentID); !bytes.Equal(got, retained) {
			t.Fatal("retained booking, payment, or audit evidence changed")
		}
	}
	var proof string
	if err := commerce.QueryRow(ctx, bookingProof, tenant, country, subject, address.ID).Scan(&proof); err != nil || len(proof) != 64 {
		t.Fatalf("normal booking lifecycle failed closed-history proof: %v", err)
	}
	var upgraded bool
	if err := root.QueryRow(ctx, `SELECT to_regprocedure('booking.saved_address_closed_history_fingerprint_v16(uuid,text,uuid,uuid[])') IS NOT NULL`).Scan(&upgraded); err != nil {
		t.Fatal("detect hosted tender proof upgrade", err)
	}
	if upgraded {
		t.Run("legacy provider-only full closure fingerprint remains stable", func(t *testing.T) {
			tx, err := root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			execClosedBookingSQL(t, ctx, tx, `ALTER TABLE payment.hosted_capture_evidence DISABLE TRIGGER hosted_capture_evidence_immutable`)
			execClosedBookingSQL(t, ctx, tx, `DELETE FROM payment.hosted_capture_evidence WHERE payment_id=$1`, paymentID)
			execClosedBookingSQL(t, ctx, tx, `ALTER TABLE payment.hosted_capture_evidence ENABLE TRIGGER hosted_capture_evidence_immutable`)
			execClosedBookingSQL(t, ctx, tx, `SET LOCAL ROLE planext4u_booking_owner`)
			var same bool
			if err := tx.QueryRow(ctx, `SELECT booking.saved_address_closed_history_fingerprint_v16($1,$2,$3,ARRAY[$4::uuid])=$5
				AND booking.saved_address_closed_history_fingerprint($1,$2,$3,ARRAY[$4::uuid])=$5`, tenant, country, subject, address.ID, proof).Scan(&same); err != nil || !same {
				t.Fatalf("legacy settled full proof changed without typed capture: %t, %v", same, err)
			}
		})
	}
	t.Run("redacts independently expired checkout quote and replay", func(t *testing.T) {
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		quoteID, quoteKey := uuid.NewString(), "synthetic-unused-booking-customer-quote"
		expires := now.Add(time.Hour)
		execClosedBookingSQL(t, ctx, tx, `INSERT INTO commerce.checkout_quotes(id,tenant_id,country,customer_identity_id,cart_id,cart_revision,
			pricing_policy_version,request_fingerprint,snapshot,created_at,expires_at)
			VALUES($1,$2,'IN',$3,gen_random_uuid(),1,'v1',$4,jsonb_build_object('id',$1::uuid,'address',jsonb_build_object('id',$5::uuid,'line1',$6::text),
			'total',jsonb_build_object('amount_minor',4250,'currency','INR'),'tax',jsonb_build_object('amount_minor',250,'currency','INR'),
			'expires_at',$7::text),$8,$9)`, quoteID, tenant, subject, catalog, address.ID, draft.Line1, expires.Format(time.RFC3339Nano), now, expires)
		execClosedBookingSQL(t, ctx, tx, `INSERT INTO commerce.checkout_commands(tenant_id,country,customer_identity_id,command_type,idempotency_key,request_fingerprint,response_payload,created_at)
			SELECT tenant_id,country,customer_identity_id,'QUOTE',$2,request_fingerprint,snapshot,created_at FROM commerce.checkout_quotes WHERE id=$1`, quoteID, quoteKey)
		execClosedBookingSQL(t, ctx, tx, `SET LOCAL ROLE planext4u_admin_runtime`)
		assertResult(tx, erase, "ERASED_RETAINING_HISTORY", eraseArgs...)
		execClosedBookingSQL(t, ctx, tx, `RESET ROLE`)
		var preserved bool
		if err := tx.QueryRow(ctx, `SELECT NOT q.snapshot ? 'address' AND q.address_retired_at IS NOT NULL
			AND q.snapshot #>> '{total,amount_minor}'='4250' AND q.snapshot #>> '{tax,amount_minor}'='250'
			AND c.response_payload=q.snapshot AND c.address_replay_retired_at IS NOT NULL
			AND r.retained_booking_history_fingerprint=$4 AND r.quote_addresses_redacted=1 AND r.quote_replays_retired=1
			AND m.quote_ids=ARRAY[q.id] AND cardinality(m.quote_replays)=1
			FROM commerce.saved_address_erasure_receipts r JOIN commerce.saved_address_restore_manifests m USING(change_id)
			JOIN commerce.checkout_quotes q USING(tenant_id,country,customer_identity_id)
			JOIN commerce.checkout_commands c USING(tenant_id,country,customer_identity_id)
			WHERE q.id=$1 AND c.command_type='QUOTE' AND c.idempotency_key=$2 AND r.change_id=$3`, quoteID, quoteKey, change, proof).
			Scan(&preserved); err != nil || !preserved {
			t.Fatalf("unused quote was not independently redacted while retaining exact booking proof: %t, %v", preserved, err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		assertNoReceipt()
		assertRetained()
	})
	inspect := func() {
		t.Helper()
		var removed, retired, redacted, quoteReplays, addresses, addressReplays int
		var history, fingerprint, locator bool
		if err := commerce.QueryRow(ctx, `SELECT r.addresses_removed,r.address_replays_retired,r.quote_addresses_redacted,r.quote_replays_retired,
			r.retained_purchase_history,r.retained_booking_history_fingerprint=$4,
			cardinality(m.address_ids),cardinality(m.address_replays),
			m.address_ids=ARRAY[$2::uuid] AND cardinality(m.quote_ids)=0 AND cardinality(m.quote_replays)=0 AND
			m.address_replays=ARRAY[commerce.saved_address_replay_locator(r.change_id,c.command_type,c.idempotency_key,c.created_at)]
			FROM commerce.saved_address_erasure_receipts r JOIN commerce.saved_address_restore_manifests m USING(change_id)
			JOIN commerce.checkout_commands c USING(tenant_id,country,customer_identity_id)
			WHERE r.change_id=$1 AND c.command_type='ADDRESS_CREATE' AND c.idempotency_key=$3`, change, address.ID, addressKey, proof).
			Scan(&removed, &retired, &redacted, &quoteReplays, &history, &fingerprint, &addresses, &addressReplays, &locator); err != nil ||
			removed != 1 || retired != 1 || redacted != 0 || quoteReplays != 0 || !history || !fingerprint || addresses != 1 || addressReplays != 1 || !locator {
			t.Fatalf("receipt and restore manifest counts %d/%d/%d/%d/%d/%d, history %t, fingerprint %t, locator %t, %v",
				removed, retired, redacted, quoteReplays, addresses, addressReplays, history, fingerprint, locator, err)
		}
	}
	assertHidden := func() {
		t.Helper()
		if _, found, err := store.Address(addressScope, address.ID); err != nil || found {
			t.Fatalf("address visible through runtime after erasure: %t, %v", found, err)
		}
		if _, _, err := store.CreateAddress(addressScope, addressKey, addressDraft, draft); !errors.Is(err, checkout.ErrAddressNotFound) {
			t.Fatalf("old address replay is accessible: %v", err)
		}
	}
	assertPhysicalErasure := func() {
		t.Helper()
		var addressGone, replayGone bool
		if err := commerce.QueryRow(ctx, `SELECT NOT EXISTS(SELECT 1 FROM commerce.customer_addresses WHERE id=$1),
			EXISTS(SELECT 1 FROM commerce.checkout_commands WHERE tenant_id=$2 AND country='IN' AND customer_identity_id=$3
			AND command_type='ADDRESS_CREATE' AND idempotency_key=$4 AND response_payload='{}' AND address_replay_retired_at IS NOT NULL)`,
			address.ID, tenant, subject, addressKey).Scan(&addressGone, &replayGone); err != nil || !addressGone || !replayGone {
			t.Fatalf("address or address replay remains physically stored: %t, %t, %v", addressGone, replayGone, err)
		}
	}

	wrongCountry := append([]any(nil), eraseArgs...)
	wrongCountry[1] = "NG"
	assertResult(admin, erase, "BLOCKED", wrongCountry...)
	assertNoReceipt()
	assertResult(admin, erase, "ERASED_RETAINING_HISTORY", eraseArgs...)
	assertResult(admin, erase, "ERASED_RETAINING_HISTORY", eraseArgs...)
	assertResult(admin, `SELECT commerce.saved_address_erasure_status($1,$2,$3)`, "ERASED_RETAINING_HISTORY", tenant, country, change)
	inspect()
	assertHidden()
	assertPhysicalErasure()
	assertRetained()
	restarted, err := booking.NewPostgresService(bookingRuntime, payments, points, clock, []byte(otpKey))
	if err != nil {
		t.Fatal("restart booking service", err)
	}
	if got, err := restarted.Get(customer, bookingID); err != nil || got.Status != booking.StatusCompleted || got.ServiceAddress == nil || got.ServiceAddress.AddressID != address.ID || got.CompletionEvidence == nil || got.CompletionEvidence.PhotoAssetID != asset {
		t.Fatalf("retained completed booking cannot be retrieved: %s, %v", got.Status, err)
	}
	if got, replay, err := restarted.Create(ctx, bookingScope, createKey, request); err != nil || !replay || got.ID != bookingID {
		t.Fatalf("booking creation replay stopped working: replay %t, %v", replay, err)
	}
	if got, replay, err := restarted.ProviderTransition(provider, acceptKey, bookingID, acceptedFromRevision, booking.StatusAccepted, acceptReason); err != nil || !replay || got.ServiceAddress != nil {
		t.Fatalf("provider's terminal booking replay exposed the destination: replay %t, %v", replay, err)
	}
	if synthetic.calls != 1 {
		t.Fatalf("retention initialized provider payment %d times", synthetic.calls)
	}
	assertRetained()

	// Simulate older address rows restored into an otherwise current database.
	// The current receipt prevents runtime disclosure before physical reconciliation.
	restore, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer restore.Rollback(ctx)
	execClosedBookingSQL(t, ctx, restore, `ALTER TABLE commerce.customer_addresses DISABLE TRIGGER address_erasure_scope_fence`)
	execClosedBookingSQL(t, ctx, restore, `INSERT INTO commerce.customer_addresses SELECT (jsonb_populate_record(NULL::commerce.customer_addresses,$1::jsonb)).*`, beforeAddress)
	execClosedBookingSQL(t, ctx, restore, `ALTER TABLE commerce.customer_addresses ENABLE TRIGGER address_erasure_scope_fence`)
	execClosedBookingSQL(t, ctx, restore, `ALTER TABLE commerce.checkout_commands DISABLE TRIGGER address_erasure_replay_fence`)
	execClosedBookingSQL(t, ctx, restore, `UPDATE commerce.checkout_commands c SET response_payload=old.response_payload,
		request_fingerprint=old.request_fingerprint,address_replay_retired_at=old.address_replay_retired_at
		FROM jsonb_populate_record(NULL::commerce.checkout_commands,$1::jsonb) old
		WHERE (c.tenant_id,c.country,c.customer_identity_id,c.command_type,c.idempotency_key)=
		(old.tenant_id,old.country,old.customer_identity_id,old.command_type,old.idempotency_key)`, beforeReplay)
	execClosedBookingSQL(t, ctx, restore, `ALTER TABLE commerce.checkout_commands ENABLE TRIGGER address_erasure_replay_fence`)
	if err := restore.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	assertHidden()
	t.Run("blocks restored pre-closure evidence", func(t *testing.T) {
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		execClosedBookingSQL(t, ctx, tx, `UPDATE booking.bookings SET status='COMPLETED_PENDING_CONFIRMATION' WHERE id=$1`, bookingID)
		execClosedBookingSQL(t, ctx, tx, `SET LOCAL ROLE planext4u_commerce_owner`)
		assertResult(tx, reapply, "BLOCKED", reapplyArgs...)
		var remains bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM commerce.customer_addresses WHERE id=$1)`, address.ID).Scan(&remains); err != nil || !remains {
			t.Fatalf("recovery removed address with incomplete booking proof: %t, %v", remains, err)
		}
	})
	t.Run("blocks different valid booking closure proof", func(t *testing.T) {
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		execClosedBookingSQL(t, ctx, tx, `UPDATE booking.completion_evidence SET photo_asset_id=gen_random_uuid() WHERE booking_id=$1`, bookingID)
		execClosedBookingSQL(t, ctx, tx, `SET LOCAL ROLE planext4u_commerce_owner`)
		var changed string
		if err := tx.QueryRow(ctx, bookingProof, tenant, country, subject, address.ID).Scan(&changed); err != nil || len(changed) != 64 || changed == proof {
			t.Fatalf("expected another independently valid closure: %v", err)
		}
		assertResult(tx, reapply, "BLOCKED", reapplyArgs...)
	})
	assertResult(commerce, reapply, "VERIFIED", reapplyArgs...)
	assertResult(commerce, reapply, "VERIFIED", reapplyArgs...)
	assertHidden()
	assertPhysicalErasure()
	assertRetained()
	inspect()
	t.Run("rollback retains committed closure proof", func(t *testing.T) {
		migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
		if migrationRoot == "" {
			migrationRoot = "../../migrations"
		}
		items, err := migrations.Discover(migrationRoot)
		if err != nil {
			t.Fatal(err)
		}
		var closureMigration []migrations.Migration
		for _, item := range items {
			if item.Service == "commerce" && item.Version == 17 {
				closureMigration = append(closureMigration, item)
			}
		}
		if len(closureMigration) != 1 {
			t.Fatal("commerce closed-booking evidence migration missing")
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
		if err := runner.Down(ctx, closureMigration, "commerce", 1); err == nil || !strings.Contains(err.Error(), "cannot discard saved address booking closure evidence") {
			t.Fatalf("expected rollback to preserve committed closure proof: %v", err)
		}
		var applied bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM platform_migrations.applied WHERE service='commerce' AND version=17)`).Scan(&applied); err != nil || !applied {
			t.Fatalf("rollback modified migration ledger: %t, %v", applied, err)
		}
		inspect()
	})
}

func seedClosedBookingOffering(t *testing.T, ctx context.Context, root *pgxpool.Pool, tenant, vendor string, now time.Time) string {
	t.Helper()
	offering, slot := uuid.NewString(), uuid.NewString()
	execClosedBookingSQL(t, ctx, root, `INSERT INTO booking.offerings(id,tenant_id,country,provider_id,category_id,name,summary,duration_minutes,price_minor,
		advance_minor,currency,payment_mode,cancellation_policy_ref,reschedule_policy_ref,active,revision,created_at,updated_at,provider_name)
		VALUES($1,$2,'IN',$3,$4,'Fixture repair','Synthetic appointment',60,50000,10000,'INR','FULL','cancel-v1','reschedule-v1',true,1,$5,$5,'Fixture provider')`,
		offering, tenant, vendor, uuid.NewString(), now)
	execClosedBookingSQL(t, ctx, root, `INSERT INTO booking.service_zones VALUES($1,'600001')`, offering)
	execClosedBookingSQL(t, ctx, root, `INSERT INTO booking.slots(id,offering_id,provider_id,starts_at,ends_at,timezone,capacity,buffer_minutes,policy_version,provider_revision)
		VALUES($1,$2,$3,$4,$5,'Asia/Kolkata',1,15,'policy-v1',1)`, slot, offering, vendor, now.Add(24*time.Hour), now.Add(25*time.Hour))
	execClosedBookingSQL(t, ctx, root, `INSERT INTO booking.policies VALUES($1,'IN','policy-v1',600,3600,2,86400,172800,100,$2)`, tenant, now)
	return slot
}

func seedClosedBookingErasureApproval(t *testing.T, ctx context.Context, root *pgxpool.Pool, tenant, subject string, effective time.Time) (string, string, string) {
	t.Helper()
	change := "change-" + strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	evidence, requester, approver, correlation := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	catalog := strings.Repeat("b", 64)
	insertVersion := `INSERT INTO configuration.erasure_registry_versions
		(tenant_id,jurisdiction,kind,entity_id,revision,active,subject_id,field_id,evidence_id,terms,change_id,fingerprint,action,issuing_country,requested_by,approved_by,created_at)
		VALUES($1,'IN',$2,$3,1,true,'','',$4,$5,$6,$7,$8,'IN',$9,$10,clock_timestamp())`
	insertHead := `INSERT INTO configuration.erasure_registry_heads(tenant_id,jurisdiction,kind,entity_id,revision) VALUES($1,'IN',$2,$3,1)`
	execClosedBookingSQL(t, ctx, root, insertVersion, tenant, "EVIDENCE", evidence, "", json.RawMessage(`{}`), uuid.NewString(), catalog, "REGISTER_ERASURE_EVIDENCE", requester, approver)
	execClosedBookingSQL(t, ctx, root, insertHead, tenant, "EVIDENCE", evidence)
	policy := json.RawMessage(`{"catalog_fingerprint":"` + catalog + `","rules":[{"field_id":"transaction.saved_addresses","trigger":"EFFECTIVE_ACCOUNT_DELETION","decision":"ERASE","retention_days":2}]}`)
	execClosedBookingSQL(t, ctx, root, insertVersion, tenant, "POLICY", "account-erasure", evidence, policy, uuid.NewString(), catalog, "PUBLISH_ERASURE_POLICY", requester, approver)
	execClosedBookingSQL(t, ctx, root, insertHead, tenant, "POLICY", "account-erasure")
	execClosedBookingSQL(t, ctx, root, `INSERT INTO admin.changes(id,revision,tenant_id,country,command,risk,status,requested_by,approved_by,created_at,updated_at)
		VALUES($1,2,$2,'IN',jsonb_build_object('domain','POLICY','action','ERASE_SAVED_ADDRESSES','target_id',$3::text,'correlation_id',$4::text,
		'payload',jsonb_build_object('jurisdiction','IN','expected_revision',1,'evidence_id',$5::text)),'HIGH','EXECUTED',$6,$7,now(),now())`,
		change, tenant, subject, correlation, evidence, requester, approver)
	execClosedBookingSQL(t, ctx, root, `INSERT INTO admin.operation_events(tenant_id,country,actor_id,action,target_id,outcome,reason,correlation_id,created_at)
		VALUES($1,'IN',$2,'POLICY.ERASE_SAVED_ADDRESSES',$3,'SUCCEEDED','FOUR_EYES_APPROVED',$4,clock_timestamp())`, tenant, approver, subject, correlation)
	if _, err := root.Exec(ctx, `INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)
		VALUES($1,$2,'synthetic',$1,$3) ON CONFLICT(id) DO NOTHING`, subject, tenant, effective.Add(-2*time.Hour)); err != nil {
		t.Fatal("seed erasure subject identity", err)
	}
	execClosedBookingSQL(t, ctx, root, `INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)
		VALUES($1,$2,'SCHEDULED',$3,$4)`, uuid.NewString(), subject, effective.Add(-time.Hour), effective)
	return change, evidence, catalog
}

func closedBookingEvidence(t *testing.T, ctx context.Context, root *pgxpool.Pool, tenant, bookingID, paymentID string) []byte {
	t.Helper()
	var raw []byte
	if err := root.QueryRow(ctx, `SELECT jsonb_build_object(
		'booking',(SELECT to_jsonb(b) FROM booking.bookings b WHERE id=$2),
		'intent',(SELECT to_jsonb(i) FROM booking.creation_intents i WHERE id=$2),
		'hold',(SELECT to_jsonb(h) FROM booking.slot_holds h JOIN booking.creation_intents i ON h.id::text=i.authorized_terms#>>'{Request,hold_id}' WHERE i.id=$2),
		'evidence',(SELECT to_jsonb(e) FROM booking.completion_evidence e WHERE booking_id=$2),
		'timeline',(SELECT jsonb_agg(to_jsonb(e) ORDER BY e.id) FROM booking.timeline_events e WHERE booking_id=$2),
		'booking_replays',(SELECT jsonb_agg(to_jsonb(r) ORDER BY subject_id,idempotency_key) FROM booking.idempotency_records r WHERE tenant_id=$1 AND country='IN'),
		'payment',(SELECT to_jsonb(p) FROM payment.payments p WHERE id=$3),
		'payment_command',(SELECT to_jsonb(c) FROM payment.command_records c WHERE payment_id=$3),
		'payment_authorization',(SELECT to_jsonb(a) FROM payment.initialization_authorizations a WHERE payment_id=$3),
		'payment_events',(SELECT jsonb_agg(to_jsonb(e) ORDER BY provider,event_id) FROM payment.provider_events e WHERE payment_id=$3),
		'payment_outcome',(SELECT to_jsonb(o) FROM payment.outcome_deliveries o WHERE payment_id=$3))`, tenant, bookingID, paymentID).Scan(&raw); err != nil {
		t.Fatal("snapshot booking and payment evidence", err)
	}
	var parts map[string]json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		t.Fatal(err)
	}
	for label, value := range parts {
		if bytes.Equal(value, []byte("null")) || bytes.Equal(value, []byte("[]")) {
			t.Fatalf("synthetic business journey missing retained %s evidence", label)
		}
	}
	return raw
}

func execClosedBookingSQL(t *testing.T, ctx context.Context, db interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, query string, args ...any) {
	t.Helper()
	if result, err := db.Exec(ctx, query, args...); err != nil || result.RowsAffected() == 0 && (result.Insert() || result.Update() || result.Delete()) {
		t.Fatalf("synthetic fixture statement %q: %s, %v", strings.Fields(query)[0], result, err)
	}
}

type closedBookingPaymentProvider struct{ calls int }

func (p *closedBookingPaymentProvider) Initialize(_ context.Context, value payment.ProviderInitialization) (payment.ProviderSession, error) {
	p.calls++
	ref := "order_booking_" + value.PaymentID
	return payment.ProviderSession{ProviderReference: ref, ClientHandoff: payment.ClientHandoff{
		Type: "RAZORPAY_CHECKOUT", PublicKey: "rzp_test_booking", ProviderOrderID: ref,
	}}, nil
}

type closedBookingMediaValidator func(context.Context, string, string, string, string, media.Purpose, ...string) error

func (f closedBookingMediaValidator) Validate(ctx context.Context, tenant, country, owner, asset string, purpose media.Purpose, resources ...string) error {
	return f(ctx, tenant, country, owner, asset, purpose, resources...)
}
