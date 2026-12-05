//go:build integration

package addressretention

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/booking"
	"github.com/yazhsab/planext4u-backend/internal/bookingbalance"
	"github.com/yazhsab/planext4u-backend/internal/checkout"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

func TestPostgresSavedAddressErasureRetainsClosedCashWalletBookingEvidence(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "SAVED_ADDRESS_CLOSED_CASH_WALLET_BOOKING_ERASURE_DATABASE_TEST_URL")
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	commerce := integrationfixture.RuntimePool(t, ctx, root, "planext4u_commerce_owner")
	wallet := integrationfixture.RuntimePool(t, ctx, root, "planext4u_wallet_runtime")
	const erase = `SELECT commerce.execute_saved_address_erasure($1,$2,$3,$4,$5,$6,$7)`
	const reapply = `SELECT commerce.reapply_restored_saved_address_erasure($1,$2,$3,$4)`
	const balanceKey = "synthetic-cash-wallet-booking-remainder"
	expect := func(t *testing.T, q advanceErasureQuerier, query, want string, args ...any) {
		t.Helper()
		probe, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		var got string
		if err := q.QueryRow(probe, query, args...).Scan(&got); err != nil || got != want {
			t.Fatalf("address erasure result %q, %v, want %s", got, err, want)
		}
	}
	for _, test := range []struct {
		name                            string
		mode                            booking.PaymentMode
		points, cash, hosted, remainder int64
	}{
		{"cash and hosted payment", booking.PaymentFull, 0, 20000, 30000, 0},
		{"cash-only full payment", booking.PaymentFull, 0, 50000, 0, 0},
		{"cash and reward points only", booking.PaymentFull, 25, 47500, 0, 0},
		{"cash-only advance with hosted balance", booking.PaymentAdvance, 0, 10000, 0, 40000},
		{"cash, points, and hosted advance with hosted balance", booking.PaymentAdvance, 25, 3000, 4500, 40000},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newAdvanceErasureFixture(t, ctx, root, test.mode, test.points, test.cash)
			tenant, country, subject := f.scope.TenantID, f.scope.Country, f.scope.CustomerID
			walletScope := walletcash.Scope{TenantID: tenant, Country: country, CustomerID: subject}
			bookingID, bookingPaymentID, fundingPaymentID := f.booking.ID, f.booking.Payment.ID, f.funding.Payment.ID
			if f.booking.Payment.Amount != (payment.Money{AmountMinor: test.hosted, Currency: "INR"}) ||
				(test.hosted == 0) != (f.booking.Payment.Method == payment.MethodWallet) {
				t.Fatalf("unexpected external booking payment method or amount: %s %+v", f.booking.Payment.Method, f.booking.Payment.Amount)
			}
			source := walletcash.Source{Kind: "BOOKING", ID: bookingID}
			reservation, debit, found, err := f.cash.LookupPurchase(ctx, walletScope, source)
			if err != nil || !found || reservation.State != "COMMITTED" || reservation.AuthorizedUntil == nil || debit == nil ||
				reservation.Amount.AmountMinor != test.cash || debit.DeltaMinor != -test.cash || debit.ReservationID != reservation.ID {
				t.Fatalf("missing verified committed booking cash: %t, %v", found, err)
			}
			if account, err := f.cash.Account(ctx, walletScope); err != nil || account.BalanceMinor != 0 || account.AvailableMinor != 0 ||
				account.ReservedMinor != 0 || account.RequiresReconciliation {
				t.Fatalf("synthetic cash funding did not exactly cover the booking cash share: %+v, %v", account, err)
			}
			change, evidence, catalog := seedClosedBookingErasureApproval(t, ctx, root, tenant, subject, f.now)
			eraseArgs := []any{tenant, country, subject, change, 1, evidence, catalog}
			restoreArgs := []any{tenant, country, subject, change}
			blocked := func(q advanceErasureQuerier) {
				t.Helper()
				expect(t, q, erase, "BLOCKED", eraseArgs...)
				var status *string
				if err := q.QueryRow(ctx, `SELECT commerce.saved_address_erasure_status($1,$2,$3)`, tenant, country, change).Scan(&status); err != nil || status != nil {
					t.Fatalf("blocked cash erasure committed a receipt: %v, %v", status, err)
				}
			}
			paymentIDs := []string{bookingPaymentID, fundingPaymentID}
			wantProviderCalls := 1
			if test.hosted > 0 {
				wantProviderCalls++
			}
			if test.remainder > 0 {
				blocked(admin)
				wantRemainder := payment.Money{AmountMinor: test.remainder, Currency: "INR"}
				view, err := f.balance.Get(ctx, f.balanceScope, bookingID)
				if err != nil || view.State != "AVAILABLE" || view.Advance.AmountMinor != 10000 || view.Balance != wantRemainder {
					t.Fatalf("calculate exact final balance from original cash-funded deposit: %s, %+v, %v", view.State, view.Balance, err)
				}
				view, replay, err := f.balance.Collect(ctx, f.balanceScope, balanceKey, bookingID,
					bookingbalance.Request{ExpectedRevision: view.BookingRevision, PaymentMethod: payment.MethodRazorpay})
				if err != nil || replay || view.State != "PAYMENT_PENDING" || view.Payment == nil || view.Payment.Amount != wantRemainder {
					t.Fatalf("authorize cash-funded booking remainder: %s, %t, %v", view.State, replay, err)
				}
				f.step()
				f.capture(t, *view.Payment)
				blocked(admin)
				f.acknowledge(t, view.Payment.ID)
				f.assertSettledSchedule(t, view.IntentID, view.Payment.ID)
				paymentIDs = append(paymentIDs, view.Payment.ID)
				wantProviderCalls++
			}

			if test.name == "cash and hosted payment" {
				t.Run("blocked funding or active wallet lock", func(t *testing.T) {
					for _, condition := range []struct {
						name, sql string
						id        string
					}{
						{"funding refund", `UPDATE payment.payments SET status='REFUND_SUBMITTED',refund_amount_minor=1 WHERE id=$1`, fundingPaymentID},
						{"unacknowledged funding", `UPDATE payment.outcome_deliveries SET generation=generation+1,next_attempt_at=clock_timestamp() WHERE payment_id=$1`, fundingPaymentID},
						{"funding reconciliation", `UPDATE wallet.cash_topup_intents SET state='REQUIRES_REVIEW',next_attempt_at=clock_timestamp() WHERE id=$1`, f.funding.ID},
						{"incorrect funding source", `UPDATE payment.payments SET order_reference='cash-topup-'||gen_random_uuid() WHERE id=$1`, fundingPaymentID},
						{"wrong booking cash debit", `UPDATE booking.creation_intents SET progress=jsonb_set(progress,'{Cash,debit_id}',to_jsonb(gen_random_uuid())) WHERE id=$1`, bookingID},
					} {
						t.Run(condition.name, func(t *testing.T) {
							tx, err := root.Begin(ctx)
							if err != nil {
								t.Fatal(err)
							}
							defer tx.Rollback(ctx)
							execClosedBookingSQL(t, ctx, tx, condition.sql, condition.id)
							execClosedBookingSQL(t, ctx, tx, `SET LOCAL ROLE planext4u_admin_runtime`)
							blocked(tx)
						})
					}
					locker, err := wallet.Begin(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer locker.Rollback(ctx)
					execClosedBookingSQL(t, ctx, locker, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "cash-wallet:"+tenant+":"+country+":"+subject)
					blocked(admin)
				})
			}
			if test.hosted == 0 {
				t.Run("invalid zero-value booking marker", func(t *testing.T) {
					tx, err := root.Begin(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer tx.Rollback(ctx)
					execClosedBookingSQL(t, ctx, tx, `UPDATE payment.payments SET amount_minor=1 WHERE id=$1`, bookingPaymentID)
					execClosedBookingSQL(t, ctx, tx, `SET LOCAL ROLE planext4u_admin_runtime`)
					blocked(tx)
				})
			}

			var address, replay []byte
			if err := root.QueryRow(ctx, `SELECT to_jsonb(a),to_jsonb(c) FROM commerce.customer_addresses a
				JOIN commerce.checkout_commands c USING(tenant_id,country,customer_identity_id)
				WHERE a.id=$1 AND c.command_type='ADDRESS_CREATE' AND c.idempotency_key=$2`, f.address.ID, advanceErasureAddressKey).Scan(&address, &replay); err != nil {
				t.Fatal("capture original removable wallet booking address", err)
			}
			before := cashWalletBookingEvidence(t, f, paymentIDs)
			ensureEvidence := func() {
				t.Helper()
				if !bytes.Equal(before, cashWalletBookingEvidence(t, f, paymentIDs)) || f.provider.calls != wantProviderCalls {
					t.Fatal("erasure or restore changed retained booking, cash, points, or payment history")
				}
			}
			ensureHidden := func() {
				t.Helper()
				if _, found, err := f.store.Address(f.addressScope, f.address.ID); err != nil || found {
					t.Fatalf("erased wallet booking address is visible: %t, %v", found, err)
				}
				if _, _, err := f.store.CreateAddress(f.addressScope, advanceErasureAddressKey, advanceErasureAddressDraft, f.draft); !errors.Is(err, checkout.ErrAddressNotFound) {
					t.Fatalf("erased wallet booking address replay is visible: %v", err)
				}
			}
			ensurePhysicalErasure := func() {
				t.Helper()
				var verified bool
				if err := commerce.QueryRow(ctx, `SELECT NOT EXISTS(SELECT 1 FROM commerce.customer_addresses WHERE id=$1)
					AND EXISTS(SELECT 1 FROM commerce.checkout_commands c
					JOIN commerce.saved_address_erasure_receipts r USING(tenant_id,country,customer_identity_id)
					JOIN commerce.saved_address_restore_manifests m USING(change_id)
					WHERE r.change_id=$2 AND r.retained_purchase_history AND r.retained_booking_history_fingerprint ~ '^[a-f0-9]{64}$'
						AND r.addresses_removed=1 AND r.address_replays_retired=1 AND m.address_ids=ARRAY[$1::uuid]
						AND cardinality(m.address_replays)=1 AND c.command_type='ADDRESS_CREATE' AND c.idempotency_key=$3
						AND c.response_payload='{}' AND c.address_replay_retired_at IS NOT NULL)`, f.address.ID, change, advanceErasureAddressKey).Scan(&verified); err != nil || !verified {
					t.Fatalf("physical erasure or immutable receipt missing: %t, %v", verified, err)
				}
			}

			expect(t, admin, erase, "ERASED_RETAINING_HISTORY", eraseArgs...)
			expect(t, admin, erase, "ERASED_RETAINING_HISTORY", eraseArgs...)
			ensureHidden()
			ensurePhysicalErasure()
			ensureEvidence()
			restoreAdvanceAddressCopies(t, ctx, root, address, replay)
			ensureHidden()
			expect(t, commerce, reapply, "VERIFIED", restoreArgs...)
			ensurePhysicalErasure()
			ensureEvidence()

			if test.name == "cash and hosted payment" {
				t.Run("new actual cash refund invalidates restored proof", func(t *testing.T) {
					refund, replayed, err := f.cash.Refund(ctx, walletScope, "synthetic-real-cash-booking-refund", debit.ID,
						source, payment.Money{AmountMinor: 1, Currency: "INR"})
					if err != nil || replayed || refund.DeltaMinor != 1 || refund.DebitEntryID != debit.ID {
						t.Fatalf("refund original committed cash debit: %t, %v", replayed, err)
					}
					restoreAdvanceAddressCopies(t, ctx, root, address, replay)
					expect(t, commerce, reapply, "BLOCKED", restoreArgs...)
					ensureHidden()
					var stillQuarantined bool
					if err := commerce.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM commerce.customer_addresses WHERE id=$1)`, f.address.ID).Scan(&stillQuarantined); err != nil || !stillQuarantined {
						t.Fatalf("blocked restore did not preserve quarantined historical address: %t, %v", stillQuarantined, err)
					}
				})
			}
		})
	}
}

func cashWalletBookingEvidence(t *testing.T, f *advanceErasureFixture, paymentIDs []string) []byte {
	t.Helper()
	var raw []byte
	if err := f.root.QueryRow(f.ctx, `SELECT jsonb_build_object(
		'booking',(SELECT to_jsonb(b) FROM booking.bookings b WHERE id=$4),
		'intent',(SELECT to_jsonb(i) FROM booking.creation_intents i WHERE id=$4),
		'timeline',(SELECT jsonb_agg(to_jsonb(e) ORDER BY id) FROM booking.timeline_events e WHERE booking_id=$4),
		'completion',(SELECT to_jsonb(e) FROM booking.completion_evidence e WHERE booking_id=$4),
		'booking_replays',(SELECT jsonb_agg(to_jsonb(e) ORDER BY subject_id,idempotency_key) FROM booking.idempotency_records e
			WHERE tenant_id=$1 AND country=$2),
		'final_balance',(SELECT to_jsonb(b) FROM booking.final_balance_intents b WHERE booking_id=$4),
		'cash_account',(SELECT to_jsonb(a) FROM wallet.cash_accounts a WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3),
		'cash_ledger',(SELECT jsonb_agg(to_jsonb(e) ORDER BY sequence) FROM wallet.cash_ledger_entries e WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3),
		'cash_reservation',(SELECT to_jsonb(r) FROM wallet.cash_reservations r WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3),
		'cash_authorization',(SELECT to_jsonb(a) FROM wallet.cash_reservation_authorizations a WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3),
		'cash_topup',(SELECT to_jsonb(i) FROM wallet.cash_topup_intents i WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3),
		'cash_replays',(SELECT jsonb_agg(to_jsonb(c) ORDER BY idempotency_key) FROM wallet.cash_commands c WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3),
		'points_ledger',(SELECT jsonb_agg(to_jsonb(e) ORDER BY created_at,id) FROM wallet.ledger_entries e WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3),
		'points_authorization',(SELECT to_jsonb(a) FROM wallet.point_purchase_authorizations a WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3),
		'points_allocations',(SELECT jsonb_agg(to_jsonb(x) ORDER BY credit_entry_id) FROM wallet.debit_allocations x
			JOIN wallet.ledger_entries d ON d.id=x.debit_entry_id WHERE d.tenant_id=$1 AND d.country=$2 AND d.customer_identity_id=$3),
		'payments',(SELECT jsonb_agg(jsonb_build_object('payment',to_jsonb(p),
			'command',(SELECT to_jsonb(c) FROM payment.command_records c WHERE payment_id=p.id),
			'authorization',(SELECT to_jsonb(a) FROM payment.initialization_authorizations a WHERE payment_id=p.id),
			'events',(SELECT jsonb_agg(to_jsonb(e) ORDER BY provider,event_id) FROM payment.provider_events e WHERE payment_id=p.id),
			'capture',(SELECT to_jsonb(e) FROM payment.hosted_capture_evidence e WHERE payment_id=p.id),
			'outcome',(SELECT to_jsonb(o) FROM payment.outcome_deliveries o WHERE payment_id=p.id)) ORDER BY p.id)
			FROM payment.payments p WHERE p.id=ANY($5::uuid[]) AND p.tenant_id=$1 AND p.country=$2 AND p.customer_identity_id=$3))`,
		f.scope.TenantID, f.scope.Country, f.scope.CustomerID, f.booking.ID, paymentIDs).Scan(&raw); err != nil {
		t.Fatal("read exact retained cash-wallet booking source rows", err)
	}
	var facts struct {
		Payments []struct {
			Payment struct {
				Method string `json:"method"`
			} `json:"payment"`
			Command, Authorization, Events, Capture, Outcome json.RawMessage
		} `json:"payments"`
	}
	if err := json.Unmarshal(raw, &facts); err != nil || len(facts.Payments) != len(paymentIDs) {
		t.Fatalf("cash booking evidence payment count %d, %v", len(facts.Payments), err)
	}
	for _, proof := range facts.Payments {
		if bytes.Equal(proof.Command, []byte("null")) {
			t.Fatal("cash booking payment command absent")
		}
		for _, event := range []json.RawMessage{proof.Authorization, proof.Events, proof.Capture, proof.Outcome} {
			if bytes.Equal(event, []byte("null")) != (proof.Payment.Method == "WALLET") {
				t.Fatalf("hosted evidence inconsistent with payment method %s", proof.Payment.Method)
			}
		}
	}
	return raw
}
