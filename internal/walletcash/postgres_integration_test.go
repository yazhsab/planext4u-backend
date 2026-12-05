//go:build integration

package walletcash

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time          { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *testClock) advance(d time.Duration) { c.mu.Lock(); c.now = c.now.Add(d); c.mu.Unlock() }

type balanceProvider struct {
	mu              sync.Mutex
	calls, refunds  int
	refundError     bool
	initializeError bool
	initializeHook  func(payment.ProviderInitialization)
}

func (p *balanceProvider) Initialize(_ context.Context, v payment.ProviderInitialization) (payment.ProviderSession, error) {
	p.mu.Lock()
	p.calls++
	fail := p.initializeError
	hook := p.initializeHook
	p.mu.Unlock()
	if hook != nil {
		hook(v)
	}
	if fail {
		return payment.ProviderSession{}, errors.New("ambiguous provider initialization")
	}
	ref := "order_" + strings.ReplaceAll(v.PaymentID, "-", "")
	return payment.ProviderSession{ProviderReference: ref, ClientHandoff: payment.ClientHandoff{Type: "RAZORPAY_CHECKOUT", PublicKey: "rzp_test_balance", ProviderOrderID: ref}}, nil
}
func (p *balanceProvider) Refund(_ context.Context, v payment.ProviderRefundRequest) (payment.ProviderRefundSubmission, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refunds++
	if p.refundError {
		return payment.ProviderRefundSubmission{}, errors.New("lost refund acknowledgement")
	}
	return payment.ProviderRefundSubmission{ProviderRefundReference: "refund_" + strings.ReplaceAll(v.AllocationID, "-", ""), Status: payment.StatusRefundSubmitted}, nil
}
func (p *balanceProvider) counts() (int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls, p.refunds
}

type cashFixture struct {
	root, pool *pgxpool.Pool
	payments   *payment.PostgresService
	provider   *balanceProvider
	clock      *testClock
	service    *Service
	scope      Scope
	secret     []byte
}

func TestPostgresCashWalletFundingLedgerIsolationAndRecovery(t *testing.T) {
	dsn := os.Getenv("CASH_WALLET_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("CASH_WALLET_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	root, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	conn, err := root.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	all, err := migrations.Discover(migrationRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	runner, _ := migrations.NewRunner(conn.Conn())
	if err = runner.Up(ctx, all, "all"); err != nil {
		t.Fatal(err)
	}
	conn.Release()
	walletPool := restrictedPool(t, ctx, dsn, "planext4u_wallet_runtime")
	defer walletPool.Close()
	paymentPool := restrictedPool(t, ctx, dsn, "planext4u_payment_runtime")
	defer paymentPool.Close()
	fixture := func(t *testing.T) *cashFixture { return newCashFixture(t, ctx, root, walletPool, paymentPool) }
	t.Run("explicit-topup-exact-scope-actual-authority-and-concurrent-replay", func(t *testing.T) {
		f := fixture(t)
		for _, r := range []TopupRequest{{10000, "NGN", payment.MethodRazorpay}, {10000, "INR", payment.MethodPaystack}, {0, "INR", payment.MethodRazorpay}} {
			if _, _, err := f.service.CreateTopup(ctx, f.scope, "invalid-topup-authorization", r); !errors.Is(err, ErrInvalid) {
				t.Fatal("invalid tender", err)
			}
		}
		f.assertAccount(t, ctx, 0, 0)
		var wg sync.WaitGroup
		errs := make(chan error, 12)
		for range 12 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _, err := f.service.CreateTopup(ctx, f.scope, "one-customer-topup-consent", TopupRequest{10000, "INR", payment.MethodRazorpay})
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil && !errors.Is(err, ErrPending) {
				t.Fatal(err)
			}
		}
		list, err := f.service.ListTopups(ctx, f.scope)
		if err != nil || len(list) != 1 {
			t.Fatal("topup identity", list, err)
		}
		v, err := f.service.GetTopup(ctx, f.scope, list[0].ID)
		if err != nil || v.Payment == nil || v.State != "PAYMENT_PENDING" {
			t.Fatal("pending topup", v, err)
		}
		f.assertAccount(t, ctx, 0, 0)
		fake := *v.Payment
		fake.Status = payment.StatusCaptured
		if err = f.service.ApplyProviderOutcome(ctx, fake); err != nil {
			t.Fatal(err)
		}
		f.assertAccount(t, ctx, 0, 0) // the callback argument is never funding authority
		other := f.scope
		other.CustomerID = uuid.NewString()
		if _, err = f.service.GetTopup(ctx, other, v.ID); !errors.Is(err, ErrNotFound) {
			t.Fatal("customer leakage", err)
		}
		other = f.scope
		other.TenantID = uuid.NewString()
		if _, err = f.service.GetTopup(ctx, other, v.ID); !errors.Is(err, ErrNotFound) {
			t.Fatal("tenant leakage", err)
		}
		other = f.scope
		other.Country = "NG"
		if _, err = f.service.GetTopup(ctx, other, v.ID); !errors.Is(err, ErrNotFound) {
			t.Fatal("country leakage", err)
		}
		captured := f.event(t, ctx, *v.Payment, payment.StatusCaptured)
		f.restart(t)
		for range 3 {
			if err = f.service.ApplyProviderOutcome(ctx, captured); err != nil {
				t.Fatal(err)
			}
		}
		f.assertAccount(t, ctx, 10000, 10000)
		f.clock.advance(16 * time.Minute)
		if _, _, err = f.payments.RetryProvider(ctx, payScope(f.scope), "retry-cannot-cancel-captured-funds", captured.ID); !errors.Is(err, payment.ErrInvalidTransition) {
			t.Fatal("retry changed actual captured money", err)
		}
		f.assertAccount(t, ctx, 10000, 10000)
		if _, replay, err := f.service.CreateTopup(ctx, f.scope, "one-customer-topup-consent", TopupRequest{10000, "INR", payment.MethodRazorpay}); err != nil || !replay {
			t.Fatal("stable consent", err)
		}
		if _, _, err := f.service.CreateTopup(ctx, f.scope, "one-customer-topup-consent", TopupRequest{10001, "INR", payment.MethodRazorpay}); !errors.Is(err, ErrConflict) {
			t.Fatal("changed consent", err)
		}
		if calls, _ := f.provider.counts(); calls != 1 {
			t.Fatal("duplicate provider effect", calls)
		}
		for _, sql := range []string{`UPDATE wallet.cash_ledger_entries SET delta_minor=20000`, `DELETE FROM wallet.cash_ledger_entries`, `UPDATE wallet.cash_topup_intents SET amount_minor=20000`} {
			tx, _ := f.pool.Begin(ctx)
			if _, err = tx.Exec(ctx, sql); err == nil {
				t.Fatal("runtime altered immutable financial terms", sql)
			}
			_ = tx.Rollback(ctx)
		}
	})
	t.Run("reserves-serialize-and-refunds-are-original-debit-bounded", func(t *testing.T) {
		f := fixture(t)
		f.fund(t, ctx, 10000)
		source := Source{Kind: "CATALOG", ID: uuid.NewString()}
		r, _, err := f.service.Reserve(ctx, f.scope, "cash-reserve-original-key", source, payment.Money{8000, "INR"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = f.service.Reserve(ctx, f.scope, "cash-reserve-sibling-key", Source{Kind: "FOOD", ID: uuid.NewString()}, payment.Money{3000, "INR"}); !errors.Is(err, ErrInsufficient) {
			t.Fatal("reserved funds spent twice", err)
		}
		f.assertAccount(t, ctx, 10000, 2000)
		f.clock.advance(48 * time.Hour)
		f.assertAccount(t, ctx, 10000, 2000) // unknown purchase outcomes retain reservations
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _, e := f.service.Commit(ctx, f.scope, "cash-commit-original-key", r.ID)
				errs <- e
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		d, _, err := f.service.Commit(ctx, f.scope, "cash-commit-recovery-key", r.ID)
		if err != nil || d.DeltaMinor != -8000 {
			t.Fatal(d, err)
		}
		f.assertAccount(t, ctx, 2000, 2000)
		if _, _, err = f.service.Release(ctx, f.scope, "release-after-cash-debit", r.ID); !errors.Is(err, ErrConflict) {
			t.Fatal("committed funds released", err)
		}
		for i, amount := range []int64{3000, 5000} {
			key := []string{"cash-return-first-parcel", "cash-return-final-parcel"}[i]
			if _, _, err = f.service.Refund(ctx, f.scope, key, d.ID, source, payment.Money{amount, "INR"}); err != nil {
				t.Fatal(err)
			}
			if _, replay, err := f.service.Refund(ctx, f.scope, key, d.ID, source, payment.Money{amount, "INR"}); err != nil || !replay {
				t.Fatal("return replay", err)
			}
		}
		if _, _, err = f.service.Refund(ctx, f.scope, "cash-return-over-original", d.ID, source, payment.Money{1, "INR"}); !errors.Is(err, ErrConflict) {
			t.Fatal("cash return exceeds purchased tender", err)
		}
		if _, _, err = f.service.Refund(ctx, f.scope, "cash-return-different-source", d.ID, Source{Kind: "FOOD", ID: source.ID}, payment.Money{1, "INR"}); !errors.Is(err, ErrInvalid) {
			t.Fatal("cash returned to another purchase", err)
		}
		f.assertAccount(t, ctx, 10000, 10000)
		r, _, err = f.service.Reserve(ctx, f.scope, "reserve-cancelled-purchase", Source{Kind: "BOOKING", ID: uuid.NewString()}, payment.Money{10000, "INR"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = f.service.Release(ctx, f.scope, "release-cancelled-purchase", r.ID); err != nil {
			t.Fatal(err)
		}
		if _, _, err = f.service.Commit(ctx, f.scope, "commit-released-purchase", r.ID); !errors.Is(err, ErrConflict) {
			t.Fatal("released hold debited", err)
		}
		f.assertAccount(t, ctx, 10000, 10000)
	})
	t.Run("generic-refunds-denied-and-verified-funding-reversal-becomes-debt", func(t *testing.T) {
		f := fixture(t)
		topup := f.fund(t, ctx, 10000)
		source := Source{Kind: "CATALOG", ID: uuid.NewString()}
		r, _, err := f.service.Reserve(ctx, f.scope, "funding-reversal-reservation", source, payment.Money{8000, "INR"})
		if err != nil {
			t.Fatal(err)
		}
		d, _, err := f.service.Commit(ctx, f.scope, "funding-reversal-spend", r.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.payments.RequestRefundOnce(ctx, payScope(f.scope), topup.Payment.ID, payment.Money{4000, "INR"}, "Generic topup refund"); !errors.Is(err, payment.ErrInvalidTransition) {
			t.Fatal("spent funding refunded generically", err)
		}
		if _, err = f.payments.RefundAllocationOnce(ctx, payScope(f.scope), topup.Payment.ID, "generic-cash-topup-allocation", payment.Money{4000, "INR"}, "Generic topup allocation"); !errors.Is(err, payment.ErrInvalidTransition) {
			t.Fatal("allocated funding refund bypassed wallet", err)
		}
		if _, refunds := f.provider.counts(); refunds != 0 {
			t.Fatal("unauthorized refund reached provider", refunds)
		}
		// Simulate an externally initiated refund intent, then require a real
		// signed provider result. The operator's pending intent alone freezes
		// spending; it never writes a successful wallet refund ledger entry.
		if _, err = f.root.Exec(ctx, `UPDATE payment.payments SET status='REFUND_SUBMITTED',refund_amount_minor=4000 WHERE id=$1`, topup.Payment.ID); err != nil {
			t.Fatal(err)
		}
		a, err := f.service.Account(ctx, f.scope)
		if err != nil || a.BalanceMinor != 2000 || a.AvailableMinor != 0 || !a.RequiresReconciliation {
			t.Fatal("pending funding refund remained spendable", a, err)
		}
		if _, _, err = f.service.Reserve(ctx, f.scope, "spend-during-funding-refund", Source{Kind: "FOOD", ID: uuid.NewString()}, payment.Money{1, "INR"}); !errors.Is(err, ErrReview) {
			t.Fatal("unknown funding outcome spent", err)
		}
		p, err := f.payments.Get(payScope(f.scope), topup.Payment.ID)
		if err != nil {
			t.Fatal(err)
		}
		refunded := f.event(t, ctx, p, payment.StatusRefunded)
		for range 2 {
			if err = f.service.ApplyProviderOutcome(ctx, refunded); err != nil {
				t.Fatal(err)
			}
		}
		a, err = f.service.Account(ctx, f.scope)
		if err != nil || a.BalanceMinor != -2000 || a.DebtMinor != 2000 || a.AvailableMinor != 0 {
			t.Fatal("reversal did not preserve debt", a, err)
		}
		if _, _, err = f.service.Refund(ctx, f.scope, "return-after-funding-refund", d.ID, source, payment.Money{8000, "INR"}); err != nil {
			t.Fatal(err)
		}
		f.assertAccount(t, ctx, 6000, 6000)
	})
	t.Run("lost-reference-and-lost-credit-commit-recover-once", func(t *testing.T) {
		f := fixture(t)
		drop := f.failTopupUpdate(t, ctx, `NEW.payment_id IS NOT NULL`)
		if _, _, err := f.service.CreateTopup(ctx, f.scope, "lost-topup-payment-reference", TopupRequest{10000, "INR", payment.MethodRazorpay}); err == nil {
			t.Fatal("fault not reached")
		}
		drop()
		f.restart(t)
		if _, err = f.service.Recover(ctx, 100); err != nil {
			t.Fatal(err)
		}
		list, err := f.service.ListTopups(ctx, f.scope)
		if err != nil || len(list) != 1 {
			t.Fatal(err)
		}
		v, err := f.service.GetTopup(ctx, f.scope, list[0].ID)
		if err != nil || v.Payment == nil {
			t.Fatal(err)
		}
		paid := f.event(t, ctx, *v.Payment, payment.StatusCaptured)
		drop = f.failTopupUpdate(t, ctx, `NEW.credited_minor>0`)
		if err = f.service.ApplyProviderOutcome(ctx, paid); err == nil {
			t.Fatal("credit commit fault not reached")
		}
		drop()
		f.restart(t)
		f.clock.advance(31 * time.Second)
		if _, err = f.service.Recover(ctx, 100); err != nil {
			t.Fatal(err)
		}
		if err = f.service.ApplyProviderOutcome(ctx, paid); err != nil {
			t.Fatal(err)
		}
		f.assertAccount(t, ctx, 10000, 10000)
		if calls, _ := f.provider.counts(); calls != 1 {
			t.Fatal("lost acknowledgement created another provider order", calls)
		}
	})
	t.Run("verified-capture-and-cancellation-win-in-flight-initialization", func(t *testing.T) {
		f := fixture(t)
		v, _, err := f.service.CreateTopup(ctx, f.scope, "capture-during-provider-retry", TopupRequest{10000, "INR", payment.MethodRazorpay})
		if err != nil || v.Payment == nil {
			t.Fatal(err)
		}
		failed := f.event(t, ctx, *v.Payment, payment.StatusFailedRetryable)
		f.provider.mu.Lock()
		f.provider.initializeHook = func(payment.ProviderInitialization) {
			if _, _, err := f.payments.RetryProvider(ctx, payScope(f.scope), "parallel-retry-during-provider-call", failed.ID); !errors.Is(err, payment.ErrInvalidTransition) {
				t.Fatal("parallel retry initialized another session", err)
			}
			f.event(t, ctx, failed, payment.StatusCaptured)
		}
		f.provider.mu.Unlock()
		retried, _, err := f.payments.RetryProvider(ctx, payScope(f.scope), "provider-retry-with-winning-capture", failed.ID)
		if err != nil || retried.Status != payment.StatusCaptured {
			t.Fatal("HTTP initialization downgraded captured funds", retried.Status, err)
		}
		if err = f.service.ApplyProviderOutcome(ctx, retried); err != nil {
			t.Fatal(err)
		}
		f.assertAccount(t, ctx, 10000, 10000)
		g := fixture(t)
		g.provider.mu.Lock()
		g.provider.initializeHook = func(input payment.ProviderInitialization) {
			if _, err := g.payments.CancelUncaptured(payScope(g.scope), input.PaymentID); err != nil {
				t.Fatal(err)
			}
		}
		g.provider.mu.Unlock()
		cancelled, _, err := g.service.CreateTopup(ctx, g.scope, "cancel-during-hosted-initialization", TopupRequest{10000, "INR", payment.MethodRazorpay})
		if err != nil || cancelled.State != "CANCELLED" || cancelled.Payment == nil || cancelled.Payment.Status != payment.StatusCancelled || cancelled.Payment.ClientHandoff != nil {
			t.Fatal("HTTP initialization reactivated cancelled money", cancelled, err)
		}
		late := g.event(t, ctx, *cancelled.Payment, payment.StatusCaptured)
		if err = g.service.ApplyProviderOutcome(ctx, late); err != nil {
			t.Fatal(err)
		}
		g.assertAccount(t, ctx, 0, 0)
		status, err := g.service.GetTopup(ctx, g.scope, cancelled.ID)
		if err != nil || status.State != "REFUND_PENDING" {
			t.Fatal("cancelled late capture not compensated", status, err)
		}
		g.clock.advance(31 * time.Second)
		if _, err = g.service.Recover(ctx, 100); err != nil {
			t.Fatal(err)
		}
		refund, err := g.payments.Get(payScope(g.scope), late.ID)
		if err != nil {
			t.Fatal(err)
		}
		refund = g.event(t, ctx, refund, payment.StatusRefunded)
		if err = g.service.ApplyProviderOutcome(ctx, refund); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("payment-command-lock-cannot-outlive-authorized-initialization", func(t *testing.T) {
		f := fixture(t)
		expires := f.clock.Now().Add(time.Minute)
		key := "blocked-provider-initialization-key"
		tx, err := f.root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, f.scope.TenantID+":"+f.scope.Country+":"+f.scope.CustomerID+":"+key); err != nil {
			t.Fatal(err)
		}
		started := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			close(started)
			_, _, e := f.payments.CreateWithPayerBefore(ctx, payScope(f.scope), key, "deadline-bound-provider-order", payment.MethodRazorpay, payment.Money{10000, "INR"}, payment.Payer{Name: "Synthetic customer"}, expires)
			done <- e
		}()
		<-started
		waiting := false
		until := time.Now().Add(2 * time.Second)
		for time.Now().Before(until) {
			if err = f.root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event='advisory' AND pid<>pg_backend_pid())`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting {
				break
			}
			time.Sleep(time.Millisecond)
		}
		if !waiting {
			t.Fatal("payment command never waited on authority lock")
		}
		// The persisted payment command lock is held until after the injected
		// service clock crosses the original deadline. No real sleep needed.
		f.clock.advance(time.Minute)
		if err = tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err = <-done; !errors.Is(err, payment.ErrInvalidTransition) {
			t.Fatal("expired queued command initialized", err)
		}
		if calls, _ := f.provider.counts(); calls != 0 {
			t.Fatal("expired command reached provider", calls)
		}
		f.clock.advance(-time.Minute)
		f.provider.mu.Lock()
		f.provider.initializeError = true
		f.provider.mu.Unlock()
		p, _, err := f.payments.CreateWithPayerBefore(ctx, payScope(f.scope), "failed-provider-before-deadline", "failed-deadline-bound-order", payment.MethodRazorpay, payment.Money{10000, "INR"}, payment.Payer{Name: "Synthetic customer"}, expires)
		if err != nil || p.Status != payment.StatusFailedRetryable {
			t.Fatal(p, err)
		}
		f.clock.advance(time.Minute)
		if p, _, err = f.payments.RetryProvider(ctx, payScope(f.scope), "retry-after-original-authorization", p.ID); err != nil || p.Status != payment.StatusCancelled {
			t.Fatal("retry ignored persisted original deadline", p, err)
		}
		if calls, _ := f.provider.counts(); calls != 1 {
			t.Fatal("expired retry reached provider", calls)
		}
	})
	t.Run("expired-uninitialized-consent-never-mints-late-money", func(t *testing.T) {
		f := fixture(t)
		f.service.SetPayerResolver(func(context.Context, Scope) (payment.Payer, error) {
			return payment.Payer{}, errors.New("payer temporarily unavailable")
		})
		v, _, err := f.service.CreateTopup(ctx, f.scope, "expiring-topup-consent", TopupRequest{10000, "INR", payment.MethodRazorpay})
		if !errors.Is(err, ErrPending) {
			t.Fatal(err)
		}
		f.clock.advance(16 * time.Minute)
		f.restart(t)
		if _, err = f.service.Recover(ctx, 100); err != nil {
			t.Fatal(err)
		}
		v, err = f.service.GetTopup(ctx, f.scope, v.ID)
		if err != nil || v.State != "EXPIRED" {
			t.Fatal(v, err)
		}
		f.clock.advance(-16 * time.Minute)
		if _, _, err = f.service.CreateTopup(ctx, f.scope, "expiring-topup-consent", TopupRequest{10000, "INR", payment.MethodRazorpay}); err != nil {
			t.Fatal(err)
		}
		if calls, _ := f.provider.counts(); calls != 0 {
			t.Fatal("clock rollback reactivated consent", calls)
		}
		f.clock.advance(16 * time.Minute)
		p, _, err := f.payments.CreateWithPayer(ctx, payScope(f.scope), topupKey(v.ID), topupKey(v.ID), payment.MethodRazorpay, v.Amount, payment.Payer{Name: "Synthetic customer"})
		if err != nil {
			t.Fatal(err)
		}
		paid := f.event(t, ctx, p, payment.StatusCaptured)
		if err = f.service.ApplyProviderOutcome(ctx, paid); err != nil {
			t.Fatal(err)
		}
		v, err = f.service.GetTopup(ctx, f.scope, v.ID)
		if err != nil || v.State != "REFUND_PENDING" {
			t.Fatal("late capture not queued for compensation", v, err)
		}
		f.assertAccount(t, ctx, 0, 0)
		f.clock.advance(31 * time.Second)
		if _, err = f.service.Recover(ctx, 100); err != nil {
			t.Fatal(err)
		}
		p, err = f.payments.Get(payScope(f.scope), p.ID)
		if err != nil || p.Status != payment.StatusRefundSubmitted {
			t.Fatal("no authorized compensation", p, err)
		}
		refunded := f.event(t, ctx, p, payment.StatusRefunded)
		if err = f.service.ApplyProviderOutcome(ctx, refunded); err != nil {
			t.Fatal(err)
		}
		v, err = f.service.GetTopup(ctx, f.scope, v.ID)
		if err != nil || v.State != "REFUNDED" {
			t.Fatal("refund authority missing", v, err)
		}
		f.assertAccount(t, ctx, 0, 0)
		if calls, refunds := f.provider.counts(); calls != 1 || refunds != 1 {
			t.Fatal("compensation duplicated", calls, refunds)
		}
	})
	for _, m := range all {
		if !(m.Service == "wallet" && (m.Version == 4 || m.Version == 5 || m.Version == 7) || m.Service == "payment" && (m.Version == 10 || m.Version == 11 || m.Version == 12)) {
			continue
		}
		tx, _ := root.Begin(ctx)
		var dependents []migrations.Migration
		if m.Service == "wallet" && m.Version == 4 {
			for i := range all {
				if all[i].Service == "wallet" && (all[i].Version == 5 || all[i].Version == 7 || all[i].Version == 11) {
					dependents = append(dependents, all[i])
				}
			}
			for i := len(dependents) - 1; i >= 0; i-- {
				if _, err = tx.Exec(ctx, dependents[i].Down); err != nil {
					t.Fatal(err)
				}
			}
		}
		_, err = tx.Exec(ctx, m.Down)
		if err == nil {
			_, err = tx.Exec(ctx, m.Up)
		}
		for _, dependent := range dependents {
			if err == nil {
				_, err = tx.Exec(ctx, dependent.Up)
			}
		}
		if err == nil {
			for _, dependent := range dependents {
				if dependent.Version == 11 {
					if _, err = tx.Exec(ctx, `SET LOCAL ROLE planext4u_admin_runtime`); err == nil {
						_, err = tx.Exec(ctx, `SELECT 1 FROM wallet.retained_cash_receipts LIMIT 0`)
					}
					if err == nil {
						_, err = tx.Exec(ctx, `SELECT 1 FROM wallet.retained_point_receipts LIMIT 0`)
					}
					break
				}
			}
		}
		_ = tx.Rollback(ctx)
		if err != nil {
			t.Fatal("cash migration rollback/upgrade", err)
		}
	}
}

func restrictedPool(t *testing.T, ctx context.Context, dsn, role string) *pgxpool.Pool {
	t.Helper()
	c, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	c.MaxConns = 8
	c.AfterConnect = func(ctx context.Context, c *pgx.Conn) error { _, err := c.Exec(ctx, "SET ROLE "+role); return err }
	p, err := pgxpool.NewWithConfig(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	return p
}
func newCashFixture(t *testing.T, ctx context.Context, root, pool, paymentPool *pgxpool.Pool) *cashFixture {
	t.Helper()
	clock := &testClock{now: time.Now().UTC()}
	provider := &balanceProvider{}
	secret := []byte(strings.Repeat("cash-wallet-provider", 2))
	payments, err := payment.NewPostgresService(paymentPool, clock.Now, map[payment.Method][]byte{payment.MethodRazorpay: secret}, map[payment.Method]payment.ProviderInitializer{payment.MethodRazorpay: provider})
	if err != nil {
		t.Fatal(err)
	}
	f := &cashFixture{root: root, pool: pool, payments: payments, provider: provider, clock: clock, scope: Scope{TenantID: uuid.NewString(), Country: "IN", CustomerID: uuid.NewString()}, secret: secret}
	f.restart(t)
	return f
}
func (f *cashFixture) restart(t *testing.T) {
	t.Helper()
	s, err := NewService(f.pool, f.payments, f.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	s.SetPayerResolver(func(context.Context, Scope) (payment.Payer, error) {
		return payment.Payer{Name: "Synthetic customer"}, nil
	})
	f.service = s
	if err = s.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
}
func (f *cashFixture) event(t *testing.T, ctx context.Context, p payment.Payment, status payment.Status) payment.Payment {
	t.Helper()
	amount := p.Amount
	if status == payment.StatusRefunded && p.RefundAmount != nil {
		amount = *p.RefundAmount
	}
	body, _ := json.Marshal(payment.ProviderEvent{EventID: "event_" + uuid.NewString(), PaymentID: p.ID, ProviderReference: p.ProviderReference, ProviderTransactionReference: "pay_" + strings.ReplaceAll(p.ID, "-", ""), ProviderRefundReference: p.ProviderRefundReference, Status: status, AmountMinor: amount.AmountMinor, Currency: amount.Currency})
	mac := hmac.New(sha256.New, f.secret)
	_, _ = mac.Write(body)
	value, _, err := f.payments.HandleWebhook(payment.MethodRazorpay, hex.EncodeToString(mac.Sum(nil)), body)
	if err != nil {
		t.Fatal(err)
	}
	return value
}
func (f *cashFixture) assertAccount(t *testing.T, ctx context.Context, balance, available int64) {
	t.Helper()
	a, err := f.service.Account(ctx, f.scope)
	if err != nil || a.BalanceMinor != balance || a.AvailableMinor != available {
		t.Fatalf("account got %+v %v, want balance %d available %d", a, err, balance, available)
	}
}
func (f *cashFixture) fund(t *testing.T, ctx context.Context, amount int64) Topup {
	t.Helper()
	v, _, err := f.service.CreateTopup(ctx, f.scope, "synthetic-topup-"+uuid.NewString(), TopupRequest{amount, "INR", payment.MethodRazorpay})
	if err != nil || v.Payment == nil {
		t.Fatal(err)
	}
	p := f.event(t, ctx, *v.Payment, payment.StatusCaptured)
	if err = f.service.ApplyProviderOutcome(ctx, p); err != nil {
		t.Fatal(err)
	}
	v, err = f.service.GetTopup(ctx, f.scope, v.ID)
	if err != nil || v.State != "CREDITED" {
		t.Fatal(v, err)
	}
	return v
}
func (f *cashFixture) failTopupUpdate(t *testing.T, ctx context.Context, condition string) func() {
	t.Helper()
	name := "cash_fault_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err := f.root.Exec(ctx, `CREATE FUNCTION wallet.`+name+`() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.tenant_id='`+f.scope.TenantID+`'::uuid AND (`+condition+`) THEN RAISE EXCEPTION 'simulated lost cash commit'; END IF; RETURN NEW; END; $$; CREATE TRIGGER `+name+` BEFORE UPDATE ON wallet.cash_topup_intents FOR EACH ROW EXECUTE FUNCTION wallet.`+name+`()`)
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		_, err := f.root.Exec(ctx, `DROP TRIGGER `+name+` ON wallet.cash_topup_intents; DROP FUNCTION wallet.`+name+`() `)
		if err != nil {
			t.Fatal(err)
		}
	}
}
