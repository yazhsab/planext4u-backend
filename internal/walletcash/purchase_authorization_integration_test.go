//go:build integration

package walletcash

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

func TestPostgresCashPurchaseConsentSurvivesLockWaitAndLostAcknowledgement(t *testing.T) {
	dsn := os.Getenv("CASH_PURCHASE_CONSENT_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("CASH_PURCHASE_CONSENT_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	root, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	path := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if path == "" {
		path = "../../migrations"
	}
	all, err := migrations.Discover(path)
	if err != nil {
		t.Fatal(err)
	}
	c, err := root.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(c.Conn())
	err = runner.Up(ctx, all, "all")
	c.Release()
	if err != nil {
		t.Fatal(err)
	}
	walletPool := restrictedPool(t, ctx, dsn, "planext4u_wallet_runtime")
	defer walletPool.Close()
	paymentPool := restrictedPool(t, ctx, dsn, "planext4u_payment_runtime")
	defer paymentPool.Close()
	f := newCashFixture(t, ctx, root, walletPool, paymentPool)
	f.fund(t, ctx, 10000)
	if err = f.service.PurchaseAuthorizationReady(ctx); err != nil {
		t.Fatal(err)
	}
	amount := payment.Money{AmountMinor: 8000, Currency: "INR"}
	block := func() func() {
		t.Helper()
		tx, er := root.Begin(ctx)
		if er != nil {
			t.Fatal(er)
		}
		if _, er = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "cash-wallet:"+f.scope.TenantID+":"+f.scope.Country+":"+f.scope.CustomerID); er != nil {
			t.Fatal(er)
		}
		return func() {
			if er := tx.Rollback(ctx); er != nil {
				t.Fatal(er)
			}
		}
	}
	awaitBlocked := func() {
		t.Helper()
		end := time.Now().Add(3 * time.Second)
		for time.Now().Before(end) {
			var blocked bool
			if er := root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND NOT granted AND database=(SELECT oid FROM pg_database WHERE datname=current_database()))`).Scan(&blocked); er != nil {
				t.Fatal(er)
			}
			if blocked {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("cash operation did not wait on its real account lock")
	}
	t.Run("first-reservation-does-not-start-after-consent-while-waiting", func(t *testing.T) {
		expiry := f.clock.Now().Add(30 * time.Second)
		unlock := block()
		done := make(chan error, 1)
		go func() {
			_, _, er := f.service.ReserveBefore(ctx, f.scope, "cash-expired-reserve-after-lock", Source{Kind: "FOOD", ID: uuid.NewString()}, amount, expiry)
			done <- er
		}()
		awaitBlocked()
		f.clock.advance(31 * time.Second)
		unlock()
		if er := <-done; !errors.Is(er, ErrExpired) {
			t.Fatal("late first reservation accepted", er)
		}
		f.assertAccount(t, ctx, 10000, 10000)
	})
	source := Source{Kind: "BOOKING", ID: uuid.NewString()}
	expiry := f.clock.Now().Add(30 * time.Second)
	r, _, err := f.service.ReserveBefore(ctx, f.scope, "cash-original-consented-reservation", source, amount, expiry)
	if err != nil || r.AuthorizedUntil == nil {
		t.Fatal(r, err)
	}
	t.Run("first-debit-does-not-cross-original-consent-under-lock", func(t *testing.T) {
		unlock := block()
		done := make(chan error, 1)
		go func() {
			_, _, er := f.service.CommitBefore(ctx, f.scope, "cash-delayed-first-debit", r.ID, expiry)
			done <- er
		}()
		awaitBlocked()
		f.clock.advance(31 * time.Second)
		unlock()
		if er := <-done; !errors.Is(er, ErrExpired) {
			t.Fatal("late first debit spent money", er)
		}
		f.restart(t)
		if _, _, er := f.service.Commit(ctx, f.scope, "cash-legacy-call-cannot-drop-deadline", r.ID); !errors.Is(er, ErrExpired) {
			t.Fatal("legacy method dropped persisted authorization", er)
		}
		if _, _, er := f.service.CommitBefore(ctx, f.scope, "cash-cannot-extend-original-deadline", r.ID, expiry.Add(time.Hour)); !errors.Is(er, ErrConflict) {
			t.Fatal("consent deadline was extended", er)
		}
		f.assertAccount(t, ctx, 10000, 2000)
		actual, debit, found, er := f.service.LookupPurchase(ctx, f.scope, source)
		if er != nil || !found || debit != nil || actual.State != "RESERVED" || actual.AuthorizedUntil == nil || !actual.AuthorizedUntil.Equal(expiry.UTC().Truncate(time.Microsecond)) {
			t.Fatal("unknown reservation was released or deadline was lost", actual, debit, er)
		}
		// A mixed-version caller cannot backdate a new debit past persisted
		// consent even if it bypasses the new Go helper: the owner trigger fences it.
		tx, _ := walletPool.Begin(ctx)
		_, er = tx.Exec(ctx, `INSERT INTO wallet.cash_ledger_entries(id,tenant_id,country,customer_identity_id,currency,entry_type,delta_minor,balance_after_minor,source_kind,source_reference,reservation_id,created_at) VALUES($1,$2,'IN',$3,'INR','DEBIT',-8000,2000,'BOOKING',$4,$5,$6)`, uuid.NewString(), f.scope.TenantID, f.scope.CustomerID, source.ID, r.ID, expiry)
		tx.Rollback(ctx)
		if !errors.Is(cashDeadlineError(er), ErrExpired) {
			t.Fatal("database accepted a first debit at consent expiry", er)
		}
		if _, _, er = f.service.Release(ctx, f.scope, "source-cancels-expired-cash-reservation", r.ID); er != nil {
			t.Fatal(er)
		}
		f.assertAccount(t, ctx, 10000, 10000)
	})
	t.Run("committed-acknowledgement-remains-replayable-after-expiry", func(t *testing.T) {
		source := Source{Kind: "CATALOG", ID: uuid.NewString()}
		expiry := f.clock.Now().Add(30 * time.Second)
		r, _, er := f.service.ReserveBefore(ctx, f.scope, "cash-ack-loss-reservation", source, payment.Money{AmountMinor: 5000, Currency: "INR"}, expiry)
		if er != nil {
			t.Fatal(er)
		}
		entry, _, er := f.service.CommitBefore(ctx, f.scope, "cash-ack-loss-commit", r.ID, expiry)
		if er != nil {
			t.Fatal(er)
		}
		f.clock.advance(31 * time.Second)
		f.restart(t)
		for _, key := range []string{"cash-ack-loss-commit", "cash-new-recovery-read-existing-debit"} {
			actual, _, er := f.service.CommitBefore(ctx, f.scope, key, r.ID, expiry)
			if er != nil || actual.ID != entry.ID {
				t.Fatal("committed money was repeated or erased", actual, er)
			}
		}
		f.assertAccount(t, ctx, 5000, 5000)
		tx, _ := walletPool.Begin(ctx)
		_, er = tx.Exec(ctx, `UPDATE wallet.cash_reservation_authorizations SET expires_at=expires_at+interval '1 hour' WHERE reservation_id=$1`, r.ID)
		tx.Rollback(ctx)
		if er == nil {
			t.Fatal("runtime can rewrite original cash consent")
		}
	})
}
