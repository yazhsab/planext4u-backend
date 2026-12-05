//go:build integration

package walletcash

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

func TestPostgresSavedAddressBookingCashRequiresReconciledFundingPool(t *testing.T) {
	dsn := os.Getenv("SAVED_ADDRESS_BOOKING_CASH_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("SAVED_ADDRESS_BOOKING_CASH_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	root, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	items, err := migrations.Discover(migrationRoot)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := root.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	err = runner.Up(ctx, items, "all")
	conn.Release()
	if err != nil {
		t.Fatal(err)
	}
	walletPool := restrictedPool(t, ctx, dsn, "planext4u_wallet_runtime")
	defer walletPool.Close()
	paymentPool := restrictedPool(t, ctx, dsn, "planext4u_payment_runtime")
	defer paymentPool.Close()
	bookingOwner := restrictedPool(t, ctx, dsn, "planext4u_booking_owner")
	defer bookingOwner.Close()
	f := newCashFixture(t, ctx, root, walletPool, paymentPool)

	fund := func(amount int64) string {
		t.Helper()
		topup, _, err := f.service.CreateTopup(ctx, f.scope, "synthetic-cash-closure-topup-"+uuid.NewString(), TopupRequest{amount, "INR", payment.MethodRazorpay})
		if err != nil || topup.Payment == nil {
			t.Fatalf("create scoped synthetic topup: %v", err)
		}
		p := topup.Payment
		body, err := json.Marshal(map[string]any{
			"event": "payment.captured", "payload": map[string]any{"payment": map[string]any{"entity": map[string]any{
				"id": "pay_cash_closure_" + p.ID, "order_id": p.ProviderReference, "amount": p.Amount.AmountMinor,
				"currency": p.Amount.Currency, "status": "captured", "notes": map[string]string{"planext4u_payment_id": p.ID},
			}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		f.clock.advance(time.Second)
		if _, _, err := f.payments.HandleProviderWebhook(payment.MethodRazorpay, payment.Sign(f.secret, body), "synthetic-cash-closure-capture-"+p.ID, body); err != nil {
			t.Fatalf("record exact synthetic provider capture: %v", err)
		}
		if count, err := f.payments.ProcessOutcomes(ctx, 1, func(ctx context.Context, _ string, value payment.Payment) error {
			if value.ID != p.ID {
				return errors.New("payment owner returned an unexpected outcome")
			}
			return f.service.ApplyProviderOutcome(ctx, value)
		}); err != nil || count != 1 {
			t.Fatalf("acknowledge exact credited funding: count %d, %v", count, err)
		}
		return p.ID
	}
	fundingID := fund(10000)
	_ = fund(4000)
	deadline := f.clock.Now().Add(10 * time.Minute).Truncate(time.Microsecond)
	reserve := func(source Source, minor int64) Reservation {
		t.Helper()
		r, _, err := f.service.ReserveBefore(ctx, f.scope, "synthetic-cash-closure-reserve-"+source.ID, source,
			payment.Money{AmountMinor: minor, Currency: "INR"}, deadline)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	commit := func(r Reservation) Entry {
		t.Helper()
		d, _, err := f.service.CommitBefore(ctx, f.scope, "synthetic-cash-closure-commit-"+r.ID, r.ID, deadline)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	booking := Source{Kind: "BOOKING", ID: uuid.NewString()}
	reserved := reserve(booking, 8000)
	debit := commit(reserved)
	other := Source{Kind: "BOOKING", ID: uuid.NewString()}
	otherDebit := commit(reserve(other, 2500))
	refund, _, err := f.service.Refund(ctx, f.scope, "synthetic-cash-closure-other-refund", otherDebit.ID, other,
		payment.Money{AmountMinor: 500, Currency: "INR"})
	if err != nil {
		t.Fatal(err)
	}
	backed := reserve(Source{Kind: "BOOKING", ID: uuid.NewString()}, 1000)
	f.assertAccount(t, ctx, 4000, 3000)

	const proof = `SELECT wallet.saved_address_booking_cash_debit_closed($1,$2,$3,$4,$5,$6,$7,$8,$9)`
	args := []any{f.scope.TenantID, f.scope.Country, f.scope.CustomerID, booking.ID, reserved.ID, debit.ID, int64(8000), "INR", deadline}
	assertProof := func(q interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	}, expected bool, arguments ...any) {
		t.Helper()
		probe, stop := context.WithTimeout(ctx, 3*time.Second)
		defer stop()
		var actual bool
		if err := q.QueryRow(probe, proof, arguments...).Scan(&actual); err != nil || actual != expected {
			t.Fatalf("cash closure returned %t, %v, want %t", actual, err, expected)
		}
	}
	assertProof(bookingOwner, true, args...)
	wrong := append([]any(nil), args...)
	wrong[5] = otherDebit.ID
	assertProof(bookingOwner, false, wrong...)
	wrong[5], wrong[8] = debit.ID, deadline.Add(time.Second)
	assertProof(bookingOwner, false, wrong...)
	var ignored bool
	err = walletPool.QueryRow(ctx, proof, args...).Scan(&ignored)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("wallet runtime received cross-owner proof authority: %v", err)
	}

	for _, test := range []struct {
		name, statement string
		parameters      []any
	}{
		{"unacknowledged funding", `UPDATE payment.outcome_deliveries SET generation=generation+1,next_attempt_at=clock_timestamp() WHERE payment_id=$1`, []any{fundingID}},
		{"underfunded pending escrow", `UPDATE wallet.cash_reservations SET amount_minor=5000 WHERE id=$1`, []any{backed.ID}},
		{"mismatched running ledger", `UPDATE wallet.cash_ledger_entries SET balance_after_minor=balance_after_minor+1 WHERE id=$1`, []any{debit.ID}},
		{"unrelated refund linked to wrong source", `UPDATE wallet.cash_ledger_entries SET source_reference=$2 WHERE id=$1`, []any{refund.ID, booking.ID}},
	} {
		t.Run(test.name, func(t *testing.T) {
			tx, err := root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if _, err := tx.Exec(ctx, test.statement, test.parameters...); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `SET LOCAL ROLE planext4u_booking_owner`); err != nil {
				t.Fatal(err)
			}
			assertProof(tx, false, args...)
		})
	}
	t.Run("busy cash scope fails promptly", func(t *testing.T) {
		tx, err := walletPool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`,
			"cash-wallet:"+f.scope.TenantID+":"+f.scope.Country+":"+f.scope.CustomerID); err != nil {
			t.Fatal(err)
		}
		assertProof(bookingOwner, false, args...)
	})
	assertProof(bookingOwner, true, args...)
	if _, _, err := f.service.Refund(ctx, f.scope, "synthetic-cash-closure-booking-refund", debit.ID, booking,
		payment.Money{AmountMinor: 1, Currency: "INR"}); err != nil {
		t.Fatal(err)
	}
	assertProof(bookingOwner, false, args...)
}
