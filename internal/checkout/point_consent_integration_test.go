//go:build integration

package checkout

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

type catalogPointBarrier struct {
	*wallet.PostgresService
	entered chan time.Time
	proceed chan struct{}
}

func (w *catalogPointBarrier) RedeemBefore(ctx context.Context, scope wallet.Scope, key, source string, points int64, deadline time.Time) (wallet.LedgerEntry, bool, error) {
	select {
	case w.entered <- deadline:
	case <-ctx.Done():
		return wallet.LedgerEntry{}, false, ctx.Err()
	}
	select {
	case <-w.proceed:
	case <-ctx.Done():
		return wallet.LedgerEntry{}, false, ctx.Err()
	}
	return w.PostgresService.RedeemBefore(ctx, scope, key, source, points, deadline)
}

// This adapter retains the actual legacy debit lookup and redemption APIs,
// but deliberately lacks the new deadline capability. A marked accepted intent
// must never fall back to its unbounded Redeem method after a rolling restart.
type catalogLegacyPointAuthority struct {
	*legacyWalletAPI
	lookup debitCommandLookup
}
type legacyWalletAPI struct{ wallet.WalletService }

func (w *catalogLegacyPointAuthority) FindDebitByCommand(ctx context.Context, scope wallet.Scope, key string) (wallet.LedgerEntry, bool, error) {
	return w.lookup.FindDebitByCommand(ctx, scope, key)
}

func TestPostgresCatalogPointConsentGuardsFirstDebitAndLostAcknowledgements(t *testing.T) {
	ctx, pool := integrationfixture.Database(t, "CHECKOUT_POINT_CONSENT_DATABASE_TEST_URL")
	setup := func(t *testing.T) *pgPlaceFixture {
		f := newPGPlaceFixture(t, pool)
		useRestrictedCatalogPoints(t, ctx, pool, f)
		f.service.deps.RequirePointConsent = true
		return f
	}
	t.Run("account-lock-wait-cannot-create-first-debit-after-consent", func(t *testing.T) {
		f := setup(t)
		barrier := &catalogPointBarrier{PostgresService: f.points, entered: make(chan time.Time, 1), proceed: make(chan struct{})}
		f.service.deps.Wallet = barrier
		done := make(chan error, 1)
		go func() {
			_, _, err := f.service.Place(ctx, f.scope, f.key, f.quote.ID, payment.MethodRazorpay)
			done <- err
		}()
		select {
		case deadline := <-barrier.entered:
			if !deadline.Equal(f.quote.ExpiresAt) {
				t.Fatal("points did not use original quote expiry", deadline, f.quote.ExpiresAt)
			}
		case err := <-done:
			t.Fatal("required deadline API was not reached", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		blocker, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer blocker.Rollback(ctx)
		if _, err = blocker.Exec(ctx, `SELECT balance_points FROM wallet.accounts WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 FOR UPDATE`, f.scope.TenantID, f.scope.Country, f.scope.CustomerID); err != nil {
			t.Fatal(err)
		}
		var blockerPID int
		if err = blocker.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); err != nil {
			t.Fatal(err)
		}
		close(barrier.proceed)
		blocked := false
		until := time.Now().Add(3 * time.Second)
		for time.Now().Before(until) {
			if err = pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity a WHERE a.datname=current_database() AND $1=ANY(pg_blocking_pids(a.pid)))`, blockerPID).Scan(&blocked); err != nil {
				t.Fatal(err)
			}
			if blocked {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if !blocked {
			t.Fatal("first points debit did not wait on the real wallet account lock")
		}
		f.advance(11 * time.Minute)
		if err = blocker.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if err = <-done; !errors.Is(err, ErrPlacementPending) || !errors.Is(err, wallet.ErrConsentExpired) {
			t.Fatal("expired first debit was not rejected and recoverable", err)
		}
		f.assertExactlyOnce(t, ctx, 1, 0, 0, 0, 1000, 8)
		intent, found, err := f.store.loadPlaceIntent(ctx, f.scope, f.key, f.quote.ID+"\x00RAZORPAY")
		if err != nil || !found || intent.PointAuthorizationVersion != pointPurchaseDeadlineVersion {
			t.Fatal("original mandatory point authority was not durable", intent.PointAuthorizationVersion, found, err)
		}
		f.restart(t)
		useRestrictedCatalogPoints(t, ctx, pool, f)
		f.advance(3 * time.Second)
		if n, err := f.service.RecoverPlaceIntents(ctx, 100); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		f.assertExactlyOnce(t, ctx, 1, 0, 0, 0, 1000, 10)
		if f.provider.initializations.Load() != 0 {
			t.Fatal("expired first points debit initialized a provider charge")
		}
	})
	t.Run("lost-debit-ack-reconciles-before-expiry-compensation", func(t *testing.T) {
		f := setup(t)
		f.service.store = &pgPlaceFaultStore{PostgresStore: f.store, stage: "wallet"}
		if _, _, err := f.service.Place(ctx, f.scope, f.key, f.quote.ID, payment.MethodRazorpay); !errors.Is(err, ErrPlacementPending) {
			t.Fatal(err)
		}
		assertCatalogPointDeadline(t, ctx, pool, f, 1)
		f.advance(11 * time.Minute)
		f.restart(t)
		useRestrictedCatalogPoints(t, ctx, pool, f)
		if n, err := f.service.RecoverPlaceIntents(ctx, 100); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		f.assertExactlyOnce(t, ctx, 1, 1, 0, 0, 1000, 10)
		assertCatalogPointDeadline(t, ctx, pool, f, 1)
		var reversals int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM wallet.ledger_entries WHERE tenant_id=$1 AND entry_type='REVERSAL'`, f.scope.TenantID).Scan(&reversals); err != nil || reversals != 1 {
			t.Fatal("lost acknowledgement did not reverse exactly the original debit", reversals, err)
		}
		if _, _, err := f.service.Place(ctx, f.scope, f.key, f.quote.ID, payment.MethodRazorpay); !errors.Is(err, ErrPlacementCancelled) {
			t.Fatal("expired command recharged points", err)
		}
	})
	t.Run("captured-payment-recovers-original-points-after-quote-expiry", func(t *testing.T) {
		f := setup(t)
		f.service.store = &pgPlaceFaultStore{PostgresStore: f.store, stage: "payment"}
		if _, _, err := f.service.Place(ctx, f.scope, f.key, f.quote.ID, payment.MethodRazorpay); !errors.Is(err, ErrPlacementPending) {
			t.Fatal(err)
		}
		intent, found, err := f.store.loadPlaceIntent(ctx, f.scope, f.key, f.quote.ID+"\x00RAZORPAY")
		if err != nil || !found {
			t.Fatal(found, err)
		}
		p, found, err := f.payments.FindPaymentByCommand(ctx, paymentScope(f.scope), placeStep(intent, "payment"))
		if err != nil || !found {
			t.Fatal(found, err)
		}
		f.capture(t, p)
		f.advance(11 * time.Minute)
		f.restart(t)
		useRestrictedCatalogPoints(t, ctx, pool, f)
		if n, err := f.service.RecoverPlaceIntents(ctx, 100); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		result, replay, err := f.service.Place(ctx, f.scope, f.key, f.quote.ID, payment.MethodRazorpay)
		if err != nil || !replay || result.Order.Status != order.StatusPlaced {
			t.Fatal(result, replay, err)
		}
		f.assertExactlyOnce(t, ctx, 1, 1, 1, 1, 600, 8)
		assertCatalogPointDeadline(t, ctx, pool, f, 1)
		if f.provider.initializations.Load() != 1 {
			t.Fatal("provider or points duplicated after original receipt recovery")
		}
	})
	t.Run("marked-intent-cannot-downgrade-when-runtime-flag-changes", func(t *testing.T) {
		f := setup(t)
		f.service.store = &pgPlaceFaultStore{PostgresStore: f.store, stage: "stock"}
		if _, _, err := f.service.Place(ctx, f.scope, f.key, f.quote.ID, payment.MethodRazorpay); !errors.Is(err, ErrPlacementPending) {
			t.Fatal(err)
		}
		f.restart(t)
		useRestrictedCatalogPoints(t, ctx, pool, f)
		f.service.deps.RequirePointConsent = false
		f.service.deps.Wallet = &catalogLegacyPointAuthority{legacyWalletAPI: &legacyWalletAPI{WalletService: f.points}, lookup: f.points}
		if _, _, err := f.service.Place(ctx, f.scope, f.key, f.quote.ID, payment.MethodRazorpay); !errors.Is(err, payment.ErrProviderUnavailable) {
			t.Fatal("new accepted intent downgraded to unbounded legacy points", err)
		}
		f.assertExactlyOnce(t, ctx, 1, 0, 0, 0, 1000, 8)
		f.service.deps.Wallet = f.points
		f.advance(3 * time.Second)
		result, _, err := f.service.Place(ctx, f.scope, f.key, f.quote.ID, payment.MethodCOD)
		if !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatal("original method changed", result, err)
		}
		if _, _, err = f.service.Place(ctx, f.scope, f.key, f.quote.ID, payment.MethodRazorpay); err != nil {
			t.Fatal(err)
		}
		assertCatalogPointDeadline(t, ctx, pool, f, 1)
	})
	t.Run("fresh-required-points-fail-before-intent-without-actual-grants", func(t *testing.T) {
		f := setup(t)
		if _, err := pool.Exec(ctx, `REVOKE INSERT ON wallet.point_purchase_authorizations FROM planext4u_wallet_runtime`); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if _, err := pool.Exec(ctx, `GRANT INSERT ON wallet.point_purchase_authorizations TO planext4u_wallet_runtime`); err != nil {
				t.Fatal(err)
			}
		}()
		if _, _, err := f.service.Place(ctx, f.scope, f.key, f.quote.ID, payment.MethodRazorpay); err == nil {
			t.Fatal("unavailable deadline authority accepted a fresh points purchase")
		}
		var intents int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM commerce.checkout_place_intents WHERE tenant_id=$1`, f.scope.TenantID).Scan(&intents); err != nil || intents != 0 {
			t.Fatal("unready dependency persisted new authority", intents, err)
		}
		f.assertExactlyOnce(t, ctx, 0, 0, 0, 0, 1000, 10)
	})
}

func useRestrictedCatalogPoints(t *testing.T, ctx context.Context, pool *pgxpool.Pool, f *pgPlaceFixture) {
	t.Helper()
	points, err := wallet.NewPostgresService(integrationfixture.RuntimePool(t, ctx, pool, "planext4u_wallet_runtime"), f.clock, wallet.RewardPolicy{}, wallet.Program{})
	if err != nil {
		t.Fatal(err)
	}
	f.points = points
	f.service.deps.Wallet = points
}

func assertCatalogPointDeadline(t *testing.T, ctx context.Context, pool *pgxpool.Pool, f *pgPlaceFixture, want int) {
	t.Helper()
	var count int
	var expiry time.Time
	err := pool.QueryRow(ctx, `SELECT count(*),COALESCE(min(a.expires_at),'epoch'::timestamptz) FROM wallet.point_purchase_authorizations a JOIN wallet.ledger_entries e ON e.id=a.debit_entry_id AND e.tenant_id=a.tenant_id AND e.country=a.country AND e.customer_identity_id=a.customer_identity_id AND e.idempotency_key=a.idempotency_key AND e.source_reference=a.source_reference AND e.delta_points=-a.points AND e.request_fingerprint=a.request_fingerprint WHERE a.tenant_id=$1`, f.scope.TenantID).Scan(&count, &expiry)
	if err != nil || count != want || want > 0 && !expiry.Equal(f.quote.ExpiresAt.UTC().Truncate(time.Microsecond)) {
		t.Fatal("original points debit deadline was not conserved", count, expiry, err)
	}
}
