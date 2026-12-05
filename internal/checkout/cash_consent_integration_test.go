//go:build integration

package checkout

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

type cashReserveBarrier struct {
	*walletcash.Service
	reserved chan walletcash.Reservation
	proceed  chan struct{}
}

func (b *cashReserveBarrier) ReserveBefore(ctx context.Context, scope walletcash.Scope, key string, source walletcash.Source, amount payment.Money, expiry time.Time) (walletcash.Reservation, bool, error) {
	v, replay, err := b.Service.ReserveBefore(ctx, scope, key, source, amount, expiry)
	if err != nil {
		return v, replay, err
	}
	b.reserved <- v
	select {
	case <-b.proceed:
		return v, replay, nil
	case <-ctx.Done():
		return v, replay, ctx.Err()
	}
}

func TestPostgresCatalogCashFirstDebitCannotCrossHeldConsentDeadline(t *testing.T) {
	dsn := os.Getenv("CHECKOUT_CASH_CONSENT_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("CHECKOUT_CASH_CONSENT_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	path := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if path == "" {
		path = "../../migrations"
	}
	all, err := migrations.Discover(path)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	err = runner.Up(ctx, all, "all")
	conn.Release()
	if err != nil {
		t.Fatal(err)
	}
	f := newPGPlaceFixture(t, pool)
	cash, err := walletcash.NewService(pool, f.payments, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	cash.SetPayerResolver(func(context.Context, walletcash.Scope) (payment.Payer, error) {
		return payment.Payer{Name: "Synthetic customer"}, nil
	})
	f.service.deps.CashWallet = cash
	topup, _, err := cash.CreateTopup(ctx, cashScope(f.scope), "catalog-consent-actual-funding", walletcash.TopupRequest{AmountMinor: 30000, Currency: "INR", PaymentMethod: payment.MethodRazorpay})
	if err != nil || topup.Payment == nil {
		t.Fatal(err)
	}
	f.capture(t, *topup.Payment)
	funded, _ := f.payments.Get(paymentScope(f.scope), topup.Payment.ID)
	if err = cash.ApplyProviderOutcome(ctx, funded); err != nil {
		t.Fatal(err)
	}
	quote, _, err := f.service.Quote(ctx, f.scope, "catalog-original-cash-consent-quote", QuoteRequest{CartRevision: 1, AddressID: f.quote.Address.ID, DeliverySlot: f.quote.Delivery.ID, WalletPoints: 400, CashWalletMinor: 8000})
	if err != nil {
		t.Fatal(err)
	}
	barrier := &cashReserveBarrier{Service: cash, reserved: make(chan walletcash.Reservation, 1), proceed: make(chan struct{})}
	f.service.deps.CashWallet = barrier
	done := make(chan error, 1)
	go func() { _, _, er := f.service.Place(ctx, f.scope, f.key, quote.ID, payment.MethodRazorpay); done <- er }()
	var reservation walletcash.Reservation
	select {
	case reservation = <-barrier.reserved:
	case er := <-done:
		t.Fatal("cash reserve was not reached", er)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if reservation.AuthorizedUntil == nil || !reservation.AuthorizedUntil.Equal(quote.ExpiresAt.UTC().Truncate(time.Microsecond)) {
		t.Fatal("fresh catalog intent omitted original cash consent", reservation)
	}
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(ctx)
	if _, err = blocker.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "cash-wallet:"+f.scope.TenantID+":"+f.scope.Country+":"+f.scope.CustomerID); err != nil {
		t.Fatal(err)
	}
	close(barrier.proceed)
	blocked := false
	end := time.Now().Add(3 * time.Second)
	for time.Now().Before(end) {
		if err = pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND NOT granted AND database=(SELECT oid FROM pg_database WHERE datname=current_database()))`).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !blocked {
		t.Fatal("catalog first debit did not wait on the real account lock")
	}
	f.advance(11 * time.Minute)
	if err = blocker.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-done; !errors.Is(err, ErrPlacementPending) {
		t.Fatal("expired first debit was not recoverable", err)
	}
	a, err := cash.Account(ctx, cashScope(f.scope))
	if err != nil || a.BalanceMinor != 30000 || a.ReservedMinor != 8000 {
		t.Fatal("expired account-lock waiter charged money or released uncertain reserve", a, err)
	}
	var debits, orders, payments int
	if err = pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM wallet.cash_ledger_entries WHERE tenant_id=$1 AND entry_type='DEBIT'),(SELECT count(*) FROM ordering.orders WHERE tenant_id=$1),(SELECT count(*) FROM payment.payments WHERE tenant_id=$1)`, f.scope.TenantID).Scan(&debits, &orders, &payments); err != nil || debits != 0 || orders != 0 || payments != 1 {
		t.Fatal("late first cash effect or provider charge occurred", debits, orders, payments, err)
	}
	f.restart(t)
	f.service.deps.CashWallet = cash
	f.advance(3 * time.Second)
	if n, e := f.service.RecoverPlaceIntents(ctx, 100); e != nil || n != 1 {
		t.Fatal(n, e)
	}
	a, err = cash.Account(ctx, cashScope(f.scope))
	if err != nil || a.BalanceMinor != 30000 || a.AvailableMinor != 30000 || a.ReservedMinor != 0 {
		t.Fatal("owning expired source did not recover reservation", a, err)
	}
	f.assertExactlyOnce(t, ctx, 1, 1, 1, 0, 1000, 10)
	if f.provider.initializations.Load() != 1 {
		t.Fatal("expired catalog consent initialized an external purchase")
	}
}
