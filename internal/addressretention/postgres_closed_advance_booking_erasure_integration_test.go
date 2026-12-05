//go:build integration

package addressretention

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/booking"
	"github.com/yazhsab/planext4u-backend/internal/bookingbalance"
	"github.com/yazhsab/planext4u-backend/internal/checkout"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/purchasetender"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

func TestPostgresSavedAddressErasureRetainsClosedAdvanceBookingEvidence(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "SAVED_ADDRESS_CLOSED_ADVANCE_BOOKING_ERASURE_DATABASE_TEST_URL")
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	commerce := integrationfixture.RuntimePool(t, ctx, root, "planext4u_commerce_owner")
	f := newAdvanceErasureFixture(t, ctx, root, booking.PaymentAdvance, 0, 0)
	bookingID, depositID := f.booking.ID, f.booking.Payment.ID
	tenant, country, subject := f.scope.TenantID, f.scope.Country, f.scope.CustomerID

	const erase = `SELECT commerce.execute_saved_address_erasure($1,$2,$3,$4,$5,$6,$7)`
	const reapply = `SELECT commerce.reapply_restored_saved_address_erasure($1,$2,$3,$4)`
	const outcomeStatus = `SELECT commerce.saved_address_erasure_status($1,$2,$3)`
	const bookingProof = `SELECT booking.saved_address_closed_history_fingerprint($1,$2,$3,ARRAY[$4::uuid])`
	const balanceKey = "synthetic-erasure-advance-balance-consent"
	change, evidence, catalog := seedClosedBookingErasureApproval(t, ctx, root, tenant, subject, f.now)
	eraseArgs := []any{tenant, country, subject, change, 1, evidence, catalog}
	reapplyArgs := []any{tenant, country, subject, change}
	expectResult := func(q advanceErasureQuerier, statement, expected string, args ...any) {
		t.Helper()
		probe, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		var outcome string
		if err := q.QueryRow(probe, statement, args...).Scan(&outcome); err != nil || outcome != expected {
			t.Fatalf("address erasure result %q, %v, want %s", outcome, err, expected)
		}
	}
	expectUnchanged := func() {
		t.Helper()
		var status *string
		if err := admin.QueryRow(ctx, outcomeStatus, tenant, country, change).Scan(&status); err != nil || status != nil {
			t.Fatalf("blocked erase committed a receipt: %v, %v", status, err)
		}
		address, found, err := f.store.Address(f.addressScope, f.address.ID)
		if err != nil || !found || address.Line1 != f.draft.Line1 {
			t.Fatalf("blocked erase changed address: found %t, %v", found, err)
		}
	}
	expectBlocked := func() {
		t.Helper()
		expectResult(admin, erase, "BLOCKED", eraseArgs...)
		expectUnchanged()
	}

	// A completed service with its deposit captured still has an open
	// commercial obligation until the separately authorized balance settles.
	view, err := f.balance.Get(ctx, f.balanceScope, bookingID)
	if err != nil || view.State != "AVAILABLE" || view.Price.AmountMinor != 50000 || view.Advance.AmountMinor != 10000 || view.Balance != (payment.Money{AmountMinor: 40000, Currency: "INR"}) {
		t.Fatalf("get advance balance: %s, %v", view.State, err)
	}
	expectBlocked()
	balanceRequest := bookingbalance.Request{ExpectedRevision: view.BookingRevision, PaymentMethod: payment.MethodRazorpay}
	view, replay, err := f.balance.Collect(ctx, f.balanceScope, balanceKey, bookingID, balanceRequest)
	if err != nil || replay || view.State != "PAYMENT_PENDING" || view.Payment == nil || view.Payment.ID == depositID || view.Payment.OrderReference != "booking-balance-"+view.IntentID {
		t.Fatalf("authorize independent balance payment: %s, replay %t, %v", view.State, replay, err)
	}
	balanceID, intentID := view.Payment.ID, view.IntentID
	expectBlocked()

	// Exercise the periodic owner worker before the captured outcome is
	// acknowledged. Its normal settled schedule remains active afterward.
	f.now = f.now.Add(31 * time.Second)
	f.capture(t, *view.Payment)
	if count, err := f.balance.Recover(ctx, 1); err != nil || count != 1 {
		t.Fatalf("recover captured balance: %d, %v", count, err)
	}
	f.assertSettledSchedule(t, intentID, balanceID)
	expectBlocked()
	f.acknowledge(t, balanceID)
	f.assertSettledSchedule(t, intentID, balanceID)

	t.Run("blocks mismatched or unresolved payment evidence", func(t *testing.T) {
		for _, test := range []struct {
			name, sql string
			args      []any
		}{
			{"deposit refund", `UPDATE payment.payments SET status='REFUND_REQUESTED' WHERE id=$1`, []any{depositID}},
			{"balance refund", `UPDATE payment.payments SET status='REFUND_REQUESTED' WHERE id=$1`, []any{balanceID}},
			{"wrong final source", `UPDATE payment.payments SET order_reference='booking-balance-'||gen_random_uuid() WHERE id=$1`, []any{balanceID}},
			{"wrong original deposit", `UPDATE booking.final_balance_intents SET original_payment_id=$2 WHERE id=$1`, []any{intentID, balanceID}},
			{"wrong authorized revision", `UPDATE booking.final_balance_intents SET authorized_revision=authorized_revision+1 WHERE id=$1`, []any{intentID}},
			{"unacknowledged deposit", `UPDATE payment.outcome_deliveries SET generation=generation+1,next_attempt_at=clock_timestamp() WHERE payment_id=$1`, []any{depositID}},
			{"extra closed balance attempt", `INSERT INTO booking.final_balance_intents(id,tenant_id,country,customer_identity_id,booking_id,idempotency_key,
				fingerprint,authorized_revision,original_payment_id,original_payment_method,price_minor,advance_minor,amount_minor,currency,payment_method,state,
				expires_at,created_at,updated_at)
				SELECT gen_random_uuid(),tenant_id,country,customer_identity_id,booking_id,'synthetic-duplicate-balance',fingerprint,authorized_revision,
				original_payment_id,original_payment_method,price_minor,advance_minor,amount_minor,currency,payment_method,'EXPIRED',expires_at,created_at,updated_at
				FROM booking.final_balance_intents WHERE id=$1`, []any{intentID}},
		} {
			t.Run(test.name, func(t *testing.T) {
				tx, err := root.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback(ctx)
				execClosedBookingSQL(t, ctx, tx, test.sql, test.args...)
				execClosedBookingSQL(t, ctx, tx, `SET LOCAL ROLE planext4u_admin_runtime`)
				expectResult(tx, erase, "BLOCKED", eraseArgs...)
				if err := tx.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
				expectUnchanged()
			})
		}
	})
	t.Run("legacy capture without typed balance evidence remains blocked", func(t *testing.T) {
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		execClosedBookingSQL(t, ctx, tx, `ALTER TABLE payment.hosted_capture_evidence DISABLE TRIGGER hosted_capture_evidence_immutable`)
		execClosedBookingSQL(t, ctx, tx, `DELETE FROM payment.hosted_capture_evidence WHERE payment_id=$1`, balanceID)
		execClosedBookingSQL(t, ctx, tx, `ALTER TABLE payment.hosted_capture_evidence ENABLE TRIGGER hosted_capture_evidence_immutable`)
		execClosedBookingSQL(t, ctx, tx, `SET LOCAL ROLE planext4u_admin_runtime`)
		expectResult(tx, erase, "BLOCKED", eraseArgs...)
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		expectUnchanged()
	})

	t.Run("active balance owner recovery excludes erasure", func(t *testing.T) {
		tx, err := f.bookingRuntime.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		execClosedBookingSQL(t, ctx, tx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "booking-balance:"+tenant+":"+country+":"+bookingID)
		expectBlocked()
	})

	var beforeAddress, beforeReplay []byte
	if err := root.QueryRow(ctx, `SELECT to_jsonb(a),to_jsonb(c) FROM commerce.customer_addresses a
		JOIN commerce.checkout_commands c USING(tenant_id,country,customer_identity_id)
		WHERE a.id=$1 AND c.command_type='ADDRESS_CREATE' AND c.idempotency_key=$2`,
		f.address.ID, advanceErasureAddressKey).Scan(&beforeAddress, &beforeReplay); err != nil {
		t.Fatal("read pre-erasure address and replay", err)
	}
	bookingEvidence := closedBookingEvidence(t, ctx, root, tenant, bookingID, depositID)
	balanceEvidence := f.balanceEvidence(t, intentID, depositID, balanceID)
	assertEvidence := func() {
		t.Helper()
		if actual := closedBookingEvidence(t, ctx, root, tenant, bookingID, depositID); !bytes.Equal(actual, bookingEvidence) {
			t.Fatal("booking, deposit, completion evidence, or original booking replay changed")
		}
		if actual := f.balanceEvidence(t, intentID, depositID, balanceID); !bytes.Equal(actual, balanceEvidence) {
			t.Fatal("balance authorization, captured payment, or outbox changed")
		}
	}
	assertAddressHidden := func() {
		t.Helper()
		if _, found, err := f.store.Address(f.addressScope, f.address.ID); err != nil || found {
			t.Fatalf("erased address exposed by runtime: %t, %v", found, err)
		}
		if _, _, err := f.store.CreateAddress(f.addressScope, advanceErasureAddressKey, advanceErasureAddressDraft, f.draft); !errors.Is(err, checkout.ErrAddressNotFound) {
			t.Fatalf("erased address create replay exposed by runtime: %v", err)
		}
	}
	assertPhysicalErasure := func() {
		t.Helper()
		var addressGone, replayGone bool
		if err := commerce.QueryRow(ctx, `SELECT NOT EXISTS(SELECT 1 FROM commerce.customer_addresses WHERE id=$1),
			EXISTS(SELECT 1 FROM commerce.checkout_commands WHERE tenant_id=$2 AND country=$3 AND customer_identity_id=$4
				AND command_type='ADDRESS_CREATE' AND idempotency_key=$5 AND response_payload='{}' AND address_replay_retired_at IS NOT NULL)`,
			f.address.ID, tenant, country, subject, advanceErasureAddressKey).Scan(&addressGone, &replayGone); err != nil || !addressGone || !replayGone {
			t.Fatalf("address or replay remains physically stored: %t/%t, %v", addressGone, replayGone, err)
		}
	}
	var proof string
	if err := commerce.QueryRow(ctx, bookingProof, tenant, country, subject, f.address.ID).Scan(&proof); err != nil || len(proof) != 64 {
		t.Fatalf("completed advance booking is missing eligible closure proof: %v", err)
	}
	assertCashUpgradePreservesPriorTenderProof(t, f)
	expectResult(admin, erase, "ERASED_RETAINING_HISTORY", eraseArgs...)
	expectResult(admin, erase, "ERASED_RETAINING_HISTORY", eraseArgs...)
	expectResult(admin, outcomeStatus, "ERASED_RETAINING_HISTORY", tenant, country, change)
	var manifest bool
	if err := commerce.QueryRow(ctx, `SELECT r.retained_booking_history_fingerprint=$2 AND r.retained_purchase_history
		AND r.addresses_removed=1 AND r.address_replays_retired=1 AND r.quote_addresses_redacted=0 AND r.quote_replays_retired=0
		AND m.address_ids=ARRAY[$3::uuid] AND cardinality(m.address_replays)=1
		FROM commerce.saved_address_erasure_receipts r JOIN commerce.saved_address_restore_manifests m USING(change_id) WHERE r.change_id=$1`,
		change, proof, f.address.ID).Scan(&manifest); err != nil || !manifest {
		t.Fatalf("incorrect advance-booking erasure manifest: %t, %v", manifest, err)
	}
	assertAddressHidden()
	assertPhysicalErasure()
	assertEvidence()

	restoreAdvanceAddressCopies(t, ctx, root, beforeAddress, beforeReplay)
	assertAddressHidden()
	t.Run("restored pre-settlement balance proof blocks reapply", func(t *testing.T) {
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		execClosedBookingSQL(t, ctx, tx, `UPDATE booking.final_balance_intents SET state='PAYMENT_PENDING' WHERE id=$1`, intentID)
		execClosedBookingSQL(t, ctx, tx, `SET LOCAL ROLE planext4u_commerce_owner`)
		expectResult(tx, reapply, "BLOCKED", reapplyArgs...)
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM commerce.customer_addresses WHERE id=$1)`, f.address.ID).Scan(&exists); err != nil || !exists {
			t.Fatalf("blocked restore changed the quarantined address: %t, %v", exists, err)
		}
	})
	expectResult(commerce, reapply, "VERIFIED", reapplyArgs...)
	expectResult(commerce, reapply, "VERIFIED", reapplyArgs...)
	assertAddressHidden()
	assertPhysicalErasure()
	assertEvidence()

	// A real restart can re-read retained money and replay the exact original
	// customer command without initiating another provider payment.
	restarted, err := bookingbalance.NewService(f.bookingRuntime, f.payments, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	restarted.SetMonetaryWallet(f.cash)
	view, replay, err = restarted.Collect(ctx, f.balanceScope, balanceKey, bookingID, balanceRequest)
	if err != nil || !replay || view.State != "SETTLED" || view.Payment == nil || view.Payment.ID != balanceID || f.provider.calls != 2 {
		t.Fatalf("restored balance replay: %s, replay %t, provider calls %d, %v", view.State, replay, f.provider.calls, err)
	}

	for _, mixedPayment := range []struct {
		mode               booking.PaymentMode
		deposit, remainder int64
	}{
		{booking.PaymentFull, 47500, 0},
		{booking.PaymentAdvance, 7500, 40000},
	} {
		t.Run("closed reviewed points and hosted "+string(mixedPayment.mode), func(t *testing.T) {
			const points = 25
			mixed := newAdvanceErasureFixture(t, ctx, root, mixedPayment.mode, points, 0)
			id, paymentID := mixed.booking.ID, mixed.booking.Payment.ID
			scope := mixed.scope
			if mixed.booking.Payment.Amount != (payment.Money{AmountMinor: mixedPayment.deposit, Currency: "INR"}) {
				t.Fatalf("wrong hosted amount after 25-point redemption: %+v", mixed.booking.Payment.Amount)
			}
			var remainderID, remainderIntent string
			var beforeRemainder []byte
			wantProviderCalls := 1
			if mixedPayment.remainder > 0 {
				wantRemainder := payment.Money{AmountMinor: mixedPayment.remainder, Currency: "INR"}
				balance, err := mixed.balance.Get(ctx, mixed.balanceScope, id)
				if err != nil || balance.State != "AVAILABLE" || balance.Advance.AmountMinor != 10000 || balance.Balance != wantRemainder {
					t.Fatalf("points reduced the hosted deposit without changing the original balance: %+v, %v", balance, err)
				}
				balance, replay, err := mixed.balance.Collect(ctx, mixed.balanceScope, balanceKey, id,
					bookingbalance.Request{ExpectedRevision: balance.BookingRevision, PaymentMethod: payment.MethodRazorpay})
				if err != nil || replay || balance.State != "PAYMENT_PENDING" || balance.Payment == nil || balance.Payment.Amount != wantRemainder || balance.Payment.ID == paymentID {
					t.Fatalf("authorize hosted remainder after points-funded deposit: %s, replay %t, %v", balance.State, replay, err)
				}
				remainderID, remainderIntent = balance.Payment.ID, balance.IntentID
				mixed.step()
				mixed.capture(t, *balance.Payment)
				mixed.acknowledge(t, remainderID)
				mixed.assertSettledSchedule(t, remainderIntent, remainderID)
				beforeRemainder = mixed.balanceEvidence(t, remainderIntent, paymentID, remainderID)
				wantProviderCalls = 2
			}
			assertCashUpgradePreservesPriorTenderProof(t, mixed)
			change, evidence, catalog := seedClosedBookingErasureApproval(t, ctx, root, scope.TenantID, scope.CustomerID, mixed.now)
			eraseArgs := []any{scope.TenantID, scope.Country, scope.CustomerID, change, 1, evidence, catalog}
			reapplyArgs := []any{scope.TenantID, scope.Country, scope.CustomerID, change}
			var debitID string
			if err := root.QueryRow(ctx, `SELECT wallet_debit_entry_id::text FROM booking.bookings WHERE id=$1`, id).Scan(&debitID); err != nil {
				t.Fatal("reviewed wallet debit not persisted", err)
			}
			const walletEvidence = `SELECT jsonb_build_object('debit',to_jsonb(d),'authorization',to_jsonb(a),
			'allocations',(SELECT jsonb_agg(to_jsonb(x) ORDER BY credit_entry_id) FROM wallet.debit_allocations x WHERE debit_entry_id=d.id),
			'capture',(SELECT to_jsonb(e) FROM payment.hosted_capture_evidence e WHERE e.payment_id=$4 AND e.amount_minor=$5))
			FROM wallet.ledger_entries d JOIN wallet.point_purchase_authorizations a ON a.debit_entry_id=d.id
			WHERE d.id=$1 AND d.source_reference=$2 AND d.delta_points=-$3::bigint AND a.points=$3`
			walletSnapshot := func() []byte {
				t.Helper()
				var result []byte
				if err := root.QueryRow(ctx, walletEvidence, debitID, id, points, paymentID, mixedPayment.deposit).Scan(&result); err != nil {
					t.Fatal("read reviewed wallet and provider evidence", err)
				}
				var parts map[string]json.RawMessage
				if err := json.Unmarshal(result, &parts); err != nil || bytes.Equal(parts["capture"], []byte("null")) || bytes.Equal(parts["allocations"], []byte("null")) {
					t.Fatal("reviewed wallet allocations or typed provider receipt missing", err)
				}
				return result
			}
			beforeWallet := walletSnapshot()
			beforeBooking := closedBookingEvidence(t, ctx, root, scope.TenantID, id, paymentID)
			tx, err := root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			execClosedBookingSQL(t, ctx, tx, `UPDATE wallet.debit_allocations SET refunded_points=1 WHERE debit_entry_id=$1`, debitID)
			execClosedBookingSQL(t, ctx, tx, `SET LOCAL ROLE planext4u_admin_runtime`)
			expectResult(tx, erase, "BLOCKED", eraseArgs...)
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			var beforeAddress, beforeReplay []byte
			if err := root.QueryRow(ctx, `SELECT to_jsonb(a),to_jsonb(c) FROM commerce.customer_addresses a
			JOIN commerce.checkout_commands c USING(tenant_id,country,customer_identity_id)
			WHERE a.id=$1 AND c.command_type='ADDRESS_CREATE' AND c.idempotency_key=$2`,
				mixed.address.ID, advanceErasureAddressKey).Scan(&beforeAddress, &beforeReplay); err != nil {
				t.Fatal("reviewed booking owner copies changed before erasure", err)
			}
			expectResult(admin, erase, "ERASED_RETAINING_HISTORY", eraseArgs...)
			restoreAdvanceAddressCopies(t, ctx, root, beforeAddress, beforeReplay)
			expectResult(commerce, reapply, "VERIFIED", reapplyArgs...)
			if _, found, err := mixed.store.Address(mixed.addressScope, mixed.address.ID); err != nil || found {
				t.Fatalf("reapplied reviewed booking address still visible: %t, %v", found, err)
			}
			if !bytes.Equal(walletSnapshot(), beforeWallet) || !bytes.Equal(closedBookingEvidence(t, ctx, root, scope.TenantID, id, paymentID), beforeBooking) || mixed.provider.calls != wantProviderCalls {
				t.Fatal("reviewed wallet or payment and booking evidence changed during erasure and restore")
			}
			if remainderID != "" && !bytes.Equal(mixed.balanceEvidence(t, remainderIntent, paymentID, remainderID), beforeRemainder) {
				t.Fatal("reviewed advance booking remainder changed during erasure and restore")
			}
		})
	}
}

type advanceErasureQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func assertCashUpgradePreservesPriorTenderProof(t *testing.T, f *advanceErasureFixture) {
	t.Helper()
	var upgraded bool
	if err := f.root.QueryRow(f.ctx, `SELECT to_regprocedure('booking.saved_address_settled_booking_tender_v17(uuid,text,uuid,uuid)') IS NOT NULL`).Scan(&upgraded); err != nil {
		t.Fatal("detect cash wallet proof upgrade", err)
	}
	if !upgraded {
		return
	}
	tx, err := f.root.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	execClosedBookingSQL(t, f.ctx, tx, `SET LOCAL ROLE planext4u_booking_owner`)
	var equal bool
	if err := tx.QueryRow(f.ctx, `SELECT COALESCE(
		booking.saved_address_settled_booking_tender_v17($1,$2,$3,$4)=booking.saved_address_settled_booking_tender($1,$2,$3,$4)
		AND booking.saved_address_closed_history_fingerprint_v17($1,$2,$3,ARRAY[$5::uuid])=booking.saved_address_closed_history_fingerprint($1,$2,$3,ARRAY[$5::uuid]),false)`,
		f.scope.TenantID, f.scope.Country, f.scope.CustomerID, f.booking.ID, f.address.ID).Scan(&equal); err != nil || !equal {
		t.Fatalf("cash wallet upgrade changed original hosted or points closure proof: %t, %v", equal, err)
	}
}

const advanceErasureAddressKey = "synthetic-advance-booking-address"
const advanceErasureAddressDraft = "synthetic advance booking address draft"

type advanceErasureFixture struct {
	ctx                  context.Context
	root, bookingRuntime *pgxpool.Pool
	now                  time.Time
	scope                booking.Scope
	addressScope         checkout.Scope
	balanceScope         bookingbalance.Scope
	store                *checkout.PostgresStore
	service              *booking.PostgresService
	balance              *bookingbalance.Service
	payments             *payment.PostgresService
	provider             *closedBookingPaymentProvider
	cash                 *walletcash.Service
	funding              walletcash.Topup
	draft, address       checkout.Address
	booking              booking.Booking
	secret               []byte
}

func newAdvanceErasureFixture(t *testing.T, ctx context.Context, root *pgxpool.Pool, mode booking.PaymentMode, rewardPoints, cashMinor int64) *advanceErasureFixture {
	t.Helper()
	tenant, subject, vendor, asset := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)
	addressCreatedAt := now.Add(-7 * 24 * time.Hour)
	bookingClock := addressCreatedAt
	if rewardPoints > 0 || cashMinor > 0 {
		// The wallet compares the first debit's deadline to database wall time.
		// Only the removable address copies need to satisfy the retention age.
		bookingClock = now.Add(-time.Minute)
	}
	f := &advanceErasureFixture{
		ctx: ctx, root: root,
		bookingRuntime: integrationfixture.RuntimePool(t, ctx, root, "planext4u_booking_runtime"),
		now:            bookingClock,
		scope:          booking.Scope{TenantID: tenant, Country: "IN", CustomerID: subject},
		addressScope:   checkout.Scope{TenantID: tenant, Country: "IN", CustomerID: subject},
		balanceScope:   bookingbalance.Scope{TenantID: tenant, Country: "IN", CustomerID: subject},
		draft:          checkout.Address{Label: "Synthetic", Line1: "17 Synthetic Booking Lane", Locality: "Synthetic city", PostalCode: "600001", Serviceable: true},
		secret:         []byte("synthetic-advance-erasure-provider-secret"),
		provider:       &closedBookingPaymentProvider{},
	}
	transaction := integrationfixture.RuntimePool(t, ctx, root, "planext4u_transaction_runtime")
	paymentRuntime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_payment_runtime")
	walletRuntime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_wallet_runtime")
	var err error
	f.store, err = checkout.NewPostgresStore(transaction, func() time.Time { return addressCreatedAt })
	if err != nil {
		t.Fatal(err)
	}
	f.address, _, err = f.store.CreateAddress(f.addressScope, advanceErasureAddressKey, advanceErasureAddressDraft, f.draft)
	if err != nil {
		t.Fatal("create saved address", err)
	}
	f.payments, err = payment.NewPostgresService(paymentRuntime, f.clock, map[payment.Method][]byte{payment.MethodRazorpay: f.secret},
		map[payment.Method]payment.ProviderInitializer{payment.MethodRazorpay: f.provider})
	if err != nil {
		t.Fatal(err)
	}
	points, err := wallet.NewPostgresService(walletRuntime, f.clock, wallet.RewardPolicy{}, wallet.Program{})
	if err != nil {
		t.Fatal(err)
	}
	f.cash = integrationfixture.CashWallet(t, ctx, root, f.payments, f.clock)
	supplier, authority, policy := integrationfixture.SupplierAuthority(t, ctx, root, f.clock, tenant, subject, vendor, "BOOKING")
	if rewardPoints > 0 {
		walletCap := int64(4000)
		policy.ExpectedRevision, policy.Version = 1, "synthetic-booking-reviewed-wallet-terms"
		policy.TierRates[0].WalletRedemptionBasisPoints = &walletCap
		authority.ChangeID = uuid.NewString()
		integrationfixture.PublishSupplier(t, ctx, supplier, authority, policy)
		if _, _, err := points.Credit(wallet.Scope{TenantID: tenant, Country: "IN", CustomerID: subject},
			"synthetic-booking-reward-credit", "FIXTURE", "synthetic-earned-points", rewardPoints, f.now.Add(48*time.Hour)); err != nil {
			t.Fatal("credit synthetic earned rewards", err)
		}
	}
	f.service, err = booking.NewPostgresService(f.bookingRuntime, f.payments, points, f.clock, []byte("booking-otp-test-key-32-bytes!!!"))
	if err != nil {
		t.Fatal(err)
	}
	f.service.SetSupplierTermsAuthorizer(supplier)
	f.service.SetMonetaryWallet(f.cash)
	f.service.SetPayerResolver(func(_ context.Context, scope booking.Scope) (payment.Payer, error) {
		if scope != f.scope {
			return payment.Payer{}, errors.New("unexpected advance payer scope")
		}
		return payment.Payer{Email: "synthetic@example.test"}, nil
	})
	f.balance, err = bookingbalance.NewService(f.bookingRuntime, f.payments, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	f.balance.SetMonetaryWallet(f.cash)
	f.balance.SetPayerResolver(func(_ context.Context, scope bookingbalance.Scope) (payment.Payer, error) {
		if scope != f.balanceScope {
			return payment.Payer{}, errors.New("unexpected remainder payer scope")
		}
		return payment.Payer{Email: "synthetic@example.test"}, nil
	})
	if cashMinor > 0 {
		cashScope := walletcash.Scope{TenantID: tenant, Country: "IN", CustomerID: subject}
		topup, replay, err := f.cash.CreateTopup(ctx, cashScope, "synthetic-booking-erasure-cash-funding",
			walletcash.TopupRequest{AmountMinor: cashMinor, Currency: "INR", PaymentMethod: payment.MethodRazorpay})
		if err != nil || replay || topup.Payment == nil || topup.State != "PAYMENT_PENDING" {
			t.Fatalf("authorize cash funding: %s, replay %t, %v", topup.State, replay, err)
		}
		f.step()
		f.capture(t, *topup.Payment)
		f.acknowledge(t, topup.Payment.ID)
		f.funding, err = f.cash.GetTopup(ctx, cashScope, topup.ID)
		if err != nil || f.funding.State != "CREDITED" || f.funding.CreditedMinor != cashMinor || f.funding.Payment == nil {
			t.Fatalf("verified cash funding not credited: %s, %v", f.funding.State, err)
		}
	}

	slot := seedClosedBookingOffering(t, ctx, root, tenant, vendor, f.now)
	if mode == booking.PaymentAdvance {
		execClosedBookingSQL(t, ctx, root, `UPDATE booking.offerings SET payment_mode='ADVANCE' WHERE id=(SELECT offering_id FROM booking.slots WHERE id=$1)`, slot)
	}
	hold, _, err := f.service.Hold(f.scope, "synthetic-advance-booking-hold", slot, f.draft.PostalCode)
	if err != nil || hold.PriceQuote == nil {
		t.Fatalf("hold advance booking slot: %v", err)
	}
	gross := hold.PriceQuote.Price.AmountMinor
	if mode == booking.PaymentAdvance {
		gross = hold.PriceQuote.Advance.AmountMinor
	}
	quote, err := f.service.TenderQuote(f.scope, hold.ID, purchasetender.QuoteRequest{WalletPoints: rewardPoints, CashWalletMinor: cashMinor})
	wantExternal := gross - rewardPoints*100 - cashMinor
	wantMethod, wantState := payment.MethodRazorpay, booking.StatusPendingPayment
	if wantExternal == 0 {
		wantMethod, wantState = payment.MethodWallet, booking.StatusRequested
	}
	if err != nil || quote.PaymentMethod != wantMethod || quote.ExternalDue != (payment.Money{AmountMinor: wantExternal, Currency: "INR"}) {
		t.Fatalf("review booking tender: %v", err)
	}
	request := booking.CreateBookingRequest{
		HoldID: hold.ID, AddressID: f.address.ID, PaymentMethod: quote.PaymentMethod,
		HoldQuoteFingerprint: hold.PriceQuote.Fingerprint, TenderFingerprint: quote.Fingerprint, WalletPoints: rewardPoints, CashWalletMinor: cashMinor,
	}
	f.booking, _, err = f.service.Create(ctx, f.scope, "synthetic-advance-booking-create", request)
	if err != nil || f.booking.Status != wantState || f.booking.Payment.Amount != quote.ExternalDue {
		t.Fatalf("create reviewed booking: %s, %v", f.booking.Status, err)
	}
	if wantExternal > 0 {
		f.step()
		f.capture(t, f.booking.Payment)
		f.acknowledge(t, f.booking.Payment.ID)
		f.step()
		f.booking, _, err = f.service.ConfirmPayment(f.scope, "synthetic-advance-confirm-payment", f.booking.ID, f.booking.Revision)
	}
	if err != nil || f.booking.Status != booking.StatusRequested || f.booking.Payment.Status != payment.StatusCaptured {
		t.Fatalf("confirm reviewed booking funding: %s/%s, %v", f.booking.Status, f.booking.Payment.Status, err)
	}
	f.complete(t, vendor, asset)
	return f
}

func (f *advanceErasureFixture) clock() time.Time { return f.now }

func (f *advanceErasureFixture) step() { f.now = f.now.Add(time.Second) }

func (f *advanceErasureFixture) complete(t *testing.T, vendor, photo string) {
	t.Helper()
	id := f.booking.ID
	provider := booking.Actor{TenantID: f.scope.TenantID, Country: f.scope.Country, Subject: vendor, Roles: []string{"SERVICE_VENDOR"}}
	customer := booking.Actor{TenantID: f.scope.TenantID, Country: f.scope.Country, Subject: f.scope.CustomerID, Roles: []string{"CUSTOMER"}}
	transition := func(status booking.Status) {
		t.Helper()
		f.step()
		var err error
		f.booking, _, err = f.service.ProviderTransition(provider, "synthetic-advance-transition-"+string(status), id, f.booking.Revision, status, "Synthetic provider progress")
		if err != nil {
			t.Fatalf("advance booking transition %s: %v", status, err)
		}
	}
	transition(booking.StatusAccepted)
	accepted, err := f.service.Get(customer, id)
	if err != nil || accepted.StartOTP == "" {
		t.Fatalf("load advance booking OTP: %v", err)
	}
	transition(booking.StatusProviderEnRoute)
	transition(booking.StatusArrived)
	transition(booking.StatusStartOTPRequired)
	f.step()
	f.booking, _, err = f.service.Start(provider, "synthetic-advance-start-service", id, f.booking.Revision, accepted.StartOTP)
	if err != nil {
		t.Fatal("start advance service", err)
	}
	transition(booking.StatusCompletionEvidenceRequired)
	f.service.SetMediaValidator(closedBookingMediaValidator(func(_ context.Context, tenant, country, owner, asset string, purpose media.Purpose, refs ...string) error {
		if tenant != f.scope.TenantID || country != f.scope.Country || owner != vendor || asset != photo || purpose != media.PurposeServiceCompletion || len(refs) != 1 || refs[0] != id {
			return media.ErrConflict
		}
		return nil
	}))
	f.step()
	f.booking, _, err = f.service.Complete(provider, "synthetic-advance-complete-service", id, f.booking.Revision, photo)
	if err != nil {
		t.Fatal("submit advance booking completion evidence", err)
	}
	f.step()
	f.booking, _, err = f.service.ConfirmCompletion(f.scope, "synthetic-advance-confirm-completion", id, f.booking.Revision)
	if err != nil || f.booking.Status != booking.StatusCompleted {
		t.Fatalf("confirm completed advance booking: %s, %v", f.booking.Status, err)
	}
}

func (f *advanceErasureFixture) capture(t *testing.T, p payment.Payment) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"event": "payment.captured", "payload": map[string]any{"payment": map[string]any{"entity": map[string]any{
			"id": "pay_booking_" + p.ID, "order_id": p.ProviderReference,
			"amount": p.Amount.AmountMinor, "currency": p.Amount.Currency, "status": "captured",
			"notes": map[string]string{"planext4u_payment_id": p.ID},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.payments.HandleProviderWebhook(payment.MethodRazorpay, payment.Sign(f.secret, body), "synthetic-advance-capture-"+p.ID, body); err != nil {
		t.Fatal("verified provider capture", err)
	}
}

func (f *advanceErasureFixture) acknowledge(t *testing.T, paymentID string) {
	t.Helper()
	count, err := f.payments.ProcessOutcomes(f.ctx, 1, func(ctx context.Context, _ string, paid payment.Payment) error {
		if paid.ID != paymentID {
			return errors.New("unexpected payment outcome")
		}
		if err := f.cash.ApplyProviderOutcome(ctx, paid); err != nil {
			return err
		}
		if err := f.service.ApplyProviderOutcome(ctx, paid); err != nil {
			return err
		}
		return f.balance.ApplyProviderOutcome(ctx, paid)
	})
	if err != nil || count != 1 {
		t.Fatalf("acknowledge provider capture: %d, %v", count, err)
	}
}

func (f *advanceErasureFixture) assertSettledSchedule(t *testing.T, intentID, paymentID string) {
	t.Helper()
	var settled bool
	if err := f.bookingRuntime.QueryRow(f.ctx, `SELECT state='SETTLED' AND payment_id=$2 AND next_attempt_at=updated_at+interval '15 minutes'
		FROM booking.final_balance_intents WHERE id=$1`, intentID, paymentID).Scan(&settled); err != nil || !settled {
		t.Fatalf("production balance recovery schedule or receipt is missing: %t, %v", settled, err)
	}
}

func (f *advanceErasureFixture) balanceEvidence(t *testing.T, intentID, depositID, paymentID string) []byte {
	t.Helper()
	var raw []byte
	if err := f.root.QueryRow(f.ctx, `SELECT jsonb_build_object(
		'intent',(SELECT to_jsonb(i) FROM booking.final_balance_intents i WHERE id=$1),
		'payment',(SELECT to_jsonb(p) FROM payment.payments p WHERE id=$2),
		'command',(SELECT to_jsonb(c) FROM payment.command_records c WHERE payment_id=$2),
		'authorization',(SELECT to_jsonb(a) FROM payment.initialization_authorizations a WHERE payment_id=$2),
		'events',(SELECT jsonb_agg(to_jsonb(e) ORDER BY provider,event_id) FROM payment.provider_events e WHERE payment_id=$2),
		'outcome',(SELECT to_jsonb(o) FROM payment.outcome_deliveries o WHERE payment_id=$2),
		'balance_capture',(SELECT to_jsonb(e) FROM payment.hosted_capture_evidence e WHERE payment_id=$2 AND source='SIGNED_WEBHOOK'),
		'deposit_capture',(SELECT to_jsonb(e) FROM payment.hosted_capture_evidence e WHERE payment_id=$3 AND source='SIGNED_WEBHOOK'))`, intentID, paymentID, depositID).Scan(&raw); err != nil {
		t.Fatal("read durable balance evidence", err)
	}
	var parts map[string]json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		t.Fatal(err)
	}
	for name, part := range parts {
		if bytes.Equal(part, []byte("null")) {
			t.Fatalf("synthetic balance missing %s evidence", name)
		}
	}
	return raw
}

func restoreAdvanceAddressCopies(t *testing.T, ctx context.Context, root *pgxpool.Pool, address, replay []byte) {
	t.Helper()
	tx, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	execClosedBookingSQL(t, ctx, tx, `ALTER TABLE commerce.customer_addresses DISABLE TRIGGER address_erasure_scope_fence`)
	execClosedBookingSQL(t, ctx, tx, `INSERT INTO commerce.customer_addresses SELECT (jsonb_populate_record(NULL::commerce.customer_addresses,$1::jsonb)).*`, address)
	execClosedBookingSQL(t, ctx, tx, `ALTER TABLE commerce.customer_addresses ENABLE TRIGGER address_erasure_scope_fence`)
	execClosedBookingSQL(t, ctx, tx, `ALTER TABLE commerce.checkout_commands DISABLE TRIGGER address_erasure_replay_fence`)
	execClosedBookingSQL(t, ctx, tx, `UPDATE commerce.checkout_commands c SET response_payload=old.response_payload,
		request_fingerprint=old.request_fingerprint,address_replay_retired_at=old.address_replay_retired_at
		FROM jsonb_populate_record(NULL::commerce.checkout_commands,$1::jsonb) old
		WHERE (c.tenant_id,c.country,c.customer_identity_id,c.command_type,c.idempotency_key)=
		(old.tenant_id,old.country,old.customer_identity_id,old.command_type,old.idempotency_key)`, replay)
	execClosedBookingSQL(t, ctx, tx, `ALTER TABLE commerce.checkout_commands ENABLE TRIGGER address_erasure_replay_fence`)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}
