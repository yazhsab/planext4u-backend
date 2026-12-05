//go:build integration

package payment

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

func TestPostgresSavedAddressCashWalletPaymentReceiptsRequireExactSource(t *testing.T) {
	dsn := os.Getenv("SAVED_ADDRESS_CASH_WALLET_PAYMENT_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("SAVED_ADDRESS_CASH_WALLET_PAYMENT_DATABASE_TEST_URL is not set")
	}
	target, err := url.Parse(dsn)
	if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") ||
		!strings.HasPrefix(target.Path, "/p4u_authority_") {
		t.Fatal("cash wallet payment test requires a disposable local authority database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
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
	all, err := migrations.Discover(migrationRoot)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := root.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrations.NewRunner(conn.Conn())
	if err == nil {
		err = runner.Up(ctx, all, "all")
	}
	conn.Release()
	if err != nil {
		t.Fatal(err)
	}
	rolePool := func(role string) *pgxpool.Pool {
		t.Helper()
		config := root.Config()
		config.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
			_, err := conn.Exec(ctx, "SET ROLE "+pgx.Identifier{role}.Sanitize())
			return err
		}
		pool, err := pgxpool.NewWithConfig(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		return pool
	}
	paymentPool := rolePool("planext4u_transaction_runtime")
	bookingOwner := rolePool("planext4u_booking_owner")
	walletOwner := rolePool("planext4u_wallet_owner")
	now := time.Now().UTC().Truncate(time.Microsecond)
	expires := now.Add(time.Hour)
	secret := []byte("synthetic-cash-wallet-payment-source-secret")
	payments, err := NewPostgresService(paymentPool, func() time.Time { return now },
		map[Method][]byte{MethodRazorpay: secret},
		map[Method]ProviderInitializer{MethodRazorpay: &postgresPaymentProvider{}})
	if err != nil {
		t.Fatal(err)
	}
	scope := Scope{TenantID: uuid.NewString(), Country: "IN", CustomerID: uuid.NewString()}
	const markerSQL = `SELECT payment.saved_address_booking_wallet_marker_closed($1,$2,$3,$4,$5,$6,$7)`
	const topupSQL = `SELECT payment.saved_address_cash_topup_funding_closed($1,$2,$3,$4,$5,$6,$7,$8,$9)`
	proof := func(pool *pgxpool.Pool, sql string, want bool, args ...any) {
		t.Helper()
		var valid bool
		if err := pool.QueryRow(ctx, sql, args...).Scan(&valid); err != nil || valid != want {
			t.Fatalf("scoped payment proof=%t want %t: %v", valid, want, err)
		}
	}

	booking := uuid.NewString()
	marker, replayed, err := payments.Create(scope, "booking-create-"+booking+"-payment", booking, MethodWallet, Money{Currency: "INR"})
	if err != nil || replayed || marker.Status != StatusCaptured {
		t.Fatalf("actual zero booking marker: %s %t %v", marker.Status, replayed, err)
	}
	markerArgs := []any{scope.TenantID, scope.Country, scope.CustomerID, booking, marker.ID, "INR", expires}
	proof(bookingOwner, markerSQL, true, markerArgs...)
	proof(bookingOwner, markerSQL, false, scope.TenantID, scope.Country, scope.CustomerID, booking, marker.ID, "INR", now)
	proof(bookingOwner, markerSQL, false, scope.TenantID, scope.Country, uuid.NewString(), booking, marker.ID, "INR", expires)
	if _, err := walletOwner.Exec(ctx, markerSQL, markerArgs...); err == nil {
		t.Fatal("wallet owner gained access to the booking marker proof")
	}
	fundedBooking := uuid.NewString()
	funded, _, err := payments.Create(scope, "booking-create-"+fundedBooking+"-payment", fundedBooking, MethodWallet, Money{AmountMinor: 1, Currency: "INR"})
	if err != nil {
		t.Fatal(err)
	}
	proof(bookingOwner, markerSQL, false, scope.TenantID, scope.Country, scope.CustomerID, fundedBooking, funded.ID, "INR", expires)

	topup := uuid.NewString()
	key := "cash-topup-" + topup
	money := Money{AmountMinor: 12345, Currency: "INR"}
	funding, _, err := CreateHostedBefore(ctx, payments, scope, key, key, MethodRazorpay, money, Payer{}, expires)
	if err != nil || funding.Status != StatusProviderOrderCreated {
		t.Fatalf("actual hosted top-up initialization: %s %v", funding.Status, err)
	}
	topupArgs := []any{scope.TenantID, scope.Country, scope.CustomerID, topup, funding.ID, MethodRazorpay, money.AmountMinor, money.Currency, expires}
	proof(walletOwner, topupSQL, false, topupArgs...)
	transaction := "pay_cash_topup_" + funding.ID[:8]
	body := razorpayPaymentEvent(t, "payment.captured", funding.ID, funding.ProviderReference, transaction, money.AmountMinor)
	if _, _, err := payments.HandleProviderWebhook(MethodRazorpay, Sign(secret, body), "cash-topup-capture-"+funding.ID, body); err != nil {
		t.Fatal(err)
	}
	proof(walletOwner, topupSQL, false, topupArgs...)
	if count, err := payments.ProcessOutcomes(ctx, 10, func(_ context.Context, _ string, value Payment) error {
		if value.ID != funding.ID || value.Amount != money {
			return ErrReconciliation
		}
		return nil
	}); err != nil || count != 1 {
		t.Fatalf("hosted top-up acknowledgement: %d %v", count, err)
	}
	proof(walletOwner, topupSQL, true, topupArgs...)
	proof(walletOwner, topupSQL, false, scope.TenantID, scope.Country, scope.CustomerID, uuid.NewString(), funding.ID, MethodRazorpay, money.AmountMinor, money.Currency, expires)
	proof(walletOwner, topupSQL, false, scope.TenantID, scope.Country, scope.CustomerID, topup, funding.ID, MethodRazorpay, money.AmountMinor, money.Currency, expires.Add(time.Second))
	if _, err := bookingOwner.Exec(ctx, topupSQL, topupArgs...); err == nil {
		t.Fatal("booking owner gained access to the wallet funding proof")
	}
	if _, err := paymentPool.Exec(ctx, topupSQL, topupArgs...); err == nil {
		t.Fatal("transaction runtime gained access to the owner funding proof")
	}
	if _, err := walletOwner.Exec(ctx, `SELECT provider_transaction_reference FROM payment.payments`); err == nil {
		t.Fatal("wallet owner gained access to raw payment rows")
	}

	writer, err := paymentPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback(ctx)
	if _, err := writer.Exec(ctx, `UPDATE payment.payments SET updated_at=updated_at WHERE id=$1`, funding.ID); err != nil {
		t.Fatal(err)
	}
	proof(bookingOwner, markerSQL, false, markerArgs...)
	proof(walletOwner, topupSQL, false, topupArgs...)
	if err := writer.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	proof(bookingOwner, markerSQL, true, markerArgs...)
	proof(walletOwner, topupSQL, true, topupArgs...)

	mismatch := razorpayPaymentEvent(t, "payment.captured", funding.ID, funding.ProviderReference, transaction, money.AmountMinor-1)
	if _, _, err := payments.HandleProviderWebhook(MethodRazorpay, Sign(secret, mismatch), "cash-topup-conflict-"+funding.ID, mismatch); !errors.Is(err, ErrReconciliation) {
		t.Fatalf("mismatched funding did not record an exception: %v", err)
	}
	proof(walletOwner, topupSQL, false, topupArgs...)
	proof(bookingOwner, markerSQL, true, markerArgs...)
}
