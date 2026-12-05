//go:build integration

package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

func TestPostgresRefillIntentScopeSlowPayerAndConcurrentRecovery(t *testing.T) {
	dsn := os.Getenv("CHECKOUT_REFILL_INTENT_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("CHECKOUT_REFILL_INTENT_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	catalogue, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrations.NewRunner(conn.Conn())
	if err != nil {
		t.Fatal(err)
	}
	if err = runner.Up(ctx, catalogue, "all"); err != nil {
		t.Fatal(err)
	}
	conn.Release()
	offer := wallet.RefillOffer{ID: "refill-reviewed-001", Country: "IN", Points: 100, BonusPoints: 5, Price: wallet.Money{AmountMinor: 5000, Currency: "INR"}, PaymentMethods: []string{"RAZORPAY"}, ExpiresAfter: 10 * 24 * time.Hour}
	fixture := func(t *testing.T) *pgPlaceFixture {
		f := newPGPlaceFixture(t, pool)
		f.points, _ = wallet.NewPostgresService(pool, f.clock, wallet.RewardPolicy{}, wallet.Program{RefillOffers: []wallet.RefillOffer{offer}})
		f.service.deps.Wallet = f.points
		return f
	}
	t.Run("scope-lookup-isolation", func(t *testing.T) {
		f := fixture(t)
		key := "refill-scope-review-0001"
		result, _, err := f.service.CreateWalletRefill(ctx, f.scope, key, offer.ID, payment.MethodRazorpay)
		if err != nil {
			t.Fatal(err)
		}
		intent, found, err := f.store.loadRefillIntent(ctx, f.scope, key, refillFingerprint(offer.ID, payment.MethodRazorpay))
		if err != nil || !found {
			t.Fatal(err)
		}
		others := []Scope{f.scope, f.scope, f.scope}
		others[0].CustomerID = uuid.NewString()
		others[1].TenantID = uuid.NewString()
		others[2].Country = "GH"
		for _, other := range others {
			if _, found, err := f.store.loadRefillIntent(ctx, other, key, refillFingerprint(offer.ID, payment.MethodRazorpay)); err != nil || found {
				t.Fatalf("intent scope leak: %+v %v %v", other, found, err)
			}
			if _, found, err := f.store.LoadRefill(other, key, refillFingerprint(offer.ID, payment.MethodRazorpay)); err != nil || found {
				t.Fatalf("receipt scope leak: %+v %v %v", other, found, err)
			}
			if _, found, err := f.payments.FindPaymentByCommand(ctx, paymentScope(other), refillPaymentKey(intent)); err != nil || found {
				t.Fatalf("payment command scope leak: %+v %v %v", other, found, err)
			}
			if _, err := f.payments.Get(paymentScope(other), result.Payment.ID); !errors.Is(err, payment.ErrPaymentNotFound) {
				t.Fatalf("payment ownership leak: %v", err)
			}
		}
		f.capture(t, result.Payment)
		if _, _, err = f.service.FinalizeProviderWalletRefill(result.Payment.ID); err != nil {
			t.Fatal(err)
		}
		for _, other := range others {
			if _, found, err := f.points.FindCreditByCommand(ctx, walletScope(other), "wallet-refill-credit-"+result.Payment.ID); err != nil || found {
				t.Fatalf("credit scope leak: %+v %v %v", other, found, err)
			}
		}
	})
	t.Run("payer-crosses-pinned-authorization", func(t *testing.T) {
		f := fixture(t)
		f.service.deps.Payers = refillReviewPayer(func(context.Context, Scope) (payment.Payer, error) {
			f.advance(16 * time.Minute)
			return payment.Payer{Email: "refill-fixture@example.test"}, nil
		})
		key := "refill-slow-payer-review-01"
		if _, _, err := f.service.CreateWalletRefill(ctx, f.scope, key, offer.ID, payment.MethodRazorpay); !errors.Is(err, ErrPlacementCancelled) {
			t.Fatalf("expired resolver %v", err)
		}
		if f.provider.initializations.Load() != 0 {
			t.Fatal("provider initialized after pinned expiry")
		}
		if _, _, err := f.service.CreateWalletRefill(ctx, f.scope, key, offer.ID, payment.MethodRazorpay); !errors.Is(err, ErrPlacementCancelled) {
			t.Fatalf("expired authorization revived: %v", err)
		}
		var count int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM payment.payments WHERE tenant_id=$1`, f.scope.TenantID).Scan(&count); err != nil || count != 0 {
			t.Fatalf("money row after expiry: %d %v", count, err)
		}
	})
	t.Run("eight-concurrent-initialize-and-credit", func(t *testing.T) {
		f := fixture(t)
		key := "refill-concurrent-review-01"
		parallel := func(action func() error) {
			t.Helper()
			var group sync.WaitGroup
			failures := make(chan error, 8)
			for range 8 {
				group.Add(1)
				go func() {
					defer group.Done()
					if err := action(); err != nil && !errors.Is(err, ErrPlacementPending) {
						failures <- err
					}
				}()
			}
			group.Wait()
			close(failures)
			for err := range failures {
				t.Fatal(err)
			}
		}
		parallel(func() error {
			_, _, err := f.service.CreateWalletRefill(ctx, f.scope, key, offer.ID, payment.MethodRazorpay)
			return err
		})
		result, _, err := f.service.CreateWalletRefill(ctx, f.scope, key, offer.ID, payment.MethodRazorpay)
		if err != nil {
			t.Fatal(err)
		}
		if f.provider.initializations.Load() != 1 {
			t.Fatalf("duplicate initialization: %d", f.provider.initializations.Load())
		}
		f.capture(t, result.Payment)
		parallel(func() error { _, _, err := f.service.FinalizeProviderWalletRefill(result.Payment.ID); return err })
		var count int
		if err = pool.QueryRow(ctx, `SELECT count(*) FROM wallet.ledger_entries WHERE tenant_id=$1 AND category='WALLET_REFILL'`, f.scope.TenantID).Scan(&count); err != nil || count != 1 {
			t.Fatalf("duplicate credit: %d %v", count, err)
		}
		account, err := f.points.Account(walletScope(f.scope))
		if err != nil || account.Balance != 1105 || !wallet.Verify(account) {
			t.Fatalf("concurrent credit ledger %+v %v", account, err)
		}
		var payments int
		if err = pool.QueryRow(ctx, `SELECT count(*) FROM payment.payments WHERE tenant_id=$1`, f.scope.TenantID).Scan(&payments); err != nil || payments != 1 {
			t.Fatalf("duplicate payments %d %v", payments, err)
		}
	})
	t.Run("reserved-expiry-before-credit-crash-refunds-once", func(t *testing.T) {
		f := fixture(t)
		result, _, err := f.service.CreateWalletRefill(ctx, f.scope, "refill-expiry-gap-review-01", offer.ID, payment.MethodRazorpay)
		if err != nil {
			t.Fatal(err)
		}
		f.capture(t, result.Payment)
		expiry, err := f.store.reserveRefillCreditExpiry(f.scope, result.Payment.ID, offer.ExpiresAfter)
		if err != nil {
			t.Fatal(err)
		}
		// Crash here: the expiry is durable, but no Credit command committed.
		f.advance(11 * 24 * time.Hour)
		f.restart(t)
		for range 2 {
			if _, _, err = f.service.FinalizeProviderWalletRefill(result.Payment.ID); !errors.Is(err, ErrPlacementPending) {
				t.Fatalf("unsettled refund must remain pending: %v", err)
			}
		}
		actual, err := f.payments.Get(paymentScope(f.scope), result.Payment.ID)
		if err != nil || actual.Status != payment.StatusRefundSubmitted {
			t.Fatalf("refund submission %+v %v", actual, err)
		}
		if f.provider.refunds.Load() != 1 {
			t.Fatalf("refund repeated: %d", f.provider.refunds.Load())
		}
		if _, err = f.service.RecoverPayments(ctx, 100); err != nil {
			t.Fatal(err)
		}
		var stillPending bool
		if err = pool.QueryRow(ctx, `SELECT recovery_next_at IS NOT NULL FROM commerce.checkout_processes WHERE payment_id=$1`, actual.ID).Scan(&stillPending); err != nil || !stillPending {
			t.Fatalf("refund submission incorrectly closed recovery %v %v", stillPending, err)
		}
		var count int
		if err = pool.QueryRow(ctx, `SELECT count(*) FROM wallet.ledger_entries WHERE tenant_id=$1 AND category='WALLET_REFILL'`, f.scope.TenantID).Scan(&count); err != nil || count != 0 {
			t.Fatalf("expired points minted %d %v", count, err)
		}
		var persisted time.Time
		if err = pool.QueryRow(ctx, `SELECT refill_credit_expires_at FROM commerce.checkout_processes WHERE payment_id=$1`, actual.ID).Scan(&persisted); err != nil || !persisted.Equal(expiry) {
			t.Fatalf("immutable expiry extended %v %v", persisted, err)
		}
		body, _ := json.Marshal(map[string]any{"event": "refund.processed", "payload": map[string]any{"refund": map[string]any{"entity": map[string]any{"id": actual.ProviderRefundReference, "payment_id": actual.ProviderTransactionReference, "amount": actual.Amount.AmountMinor, "currency": actual.Amount.Currency, "status": "processed", "notes": map[string]string{"planext4u_payment_id": actual.ID}}}}})
		if _, _, err = f.payments.HandleProviderWebhook(payment.MethodRazorpay, payment.Sign(f.secret, body), "refill-gap-refund-"+actual.ID, body); err != nil {
			t.Fatal(err)
		}
		if _, _, err = f.service.FinalizeProviderWalletRefill(actual.ID); !errors.Is(err, ErrPlacementCancelled) {
			t.Fatalf("actual refunded refill incorrectly credited: %v", err)
		}
		f.advance(time.Hour)
		if _, err = f.service.RecoverPayments(ctx, 100); err != nil {
			t.Fatal(err)
		}
		if err = pool.QueryRow(ctx, `SELECT recovery_next_at IS NOT NULL FROM commerce.checkout_processes WHERE payment_id=$1`, actual.ID).Scan(&stillPending); err != nil || stillPending {
			t.Fatalf("actual settlement did not close durable recovery %v %v", stillPending, err)
		}
		if f.provider.refunds.Load() != 1 {
			t.Fatal("settled refund submitted again")
		}
	})
	t.Run("expiry-boundary-credit-refund-decision-serialized", func(t *testing.T) {
		f := fixture(t)
		result, _, err := f.service.CreateWalletRefill(ctx, f.scope, "refill-boundary-lock-review", offer.ID, payment.MethodRazorpay)
		if err != nil {
			t.Fatal(err)
		}
		f.capture(t, result.Payment)
		blocking := &reviewBlockedCredit{PostgresService: f.points, committed: make(chan struct{}), resume: make(chan struct{})}
		f.service.deps.Wallet = blocking
		completed := make(chan error, 1)
		go func() { _, _, err := f.service.FinalizeProviderWalletRefill(result.Payment.ID); completed <- err }()
		select {
		case <-blocking.committed:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		f.advance(11 * 24 * time.Hour)
		if _, _, err := f.service.FinalizeProviderWalletRefill(result.Payment.ID); !errors.Is(err, ErrPlacementPending) {
			t.Fatalf("parallel settlement did not respect live authority lease: %v", err)
		}
		close(blocking.resume)
		select {
		case err := <-completed:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		f.service.deps.Wallet = f.points
		if _, replayed, err := f.service.FinalizeProviderWalletRefill(result.Payment.ID); err != nil || !replayed {
			t.Fatalf("committed expired credit lost: %v %v", replayed, err)
		}
		if f.provider.refunds.Load() != 0 {
			t.Fatal("an existing point credit was also refunded")
		}
	})
}

type refillReviewPayer func(context.Context, Scope) (payment.Payer, error)

func (f refillReviewPayer) ResolvePayer(ctx context.Context, s Scope) (payment.Payer, error) {
	return f(ctx, s)
}

type reviewBlockedCredit struct {
	*wallet.PostgresService
	committed, resume chan struct{}
}

func (w *reviewBlockedCredit) Credit(scope wallet.Scope, key, category, source string, points int64, expiry time.Time) (wallet.LedgerEntry, bool, error) {
	v, replayed, err := w.PostgresService.Credit(scope, key, category, source, points, expiry)
	if err == nil {
		close(w.committed)
		<-w.resume
	}
	return v, replayed, err
}
