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

func TestPostgresSavedAddressBookingReceiptRequiresExactAcknowledgedCapture(t *testing.T) {
	dsn := os.Getenv("SAVED_ADDRESS_BOOKING_PAYMENT_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("SAVED_ADDRESS_BOOKING_PAYMENT_DATABASE_TEST_URL is not set")
	}
	target, err := url.Parse(dsn)
	if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") ||
		!strings.HasPrefix(target.Path, "/p4u_authority_") {
		t.Fatal("booking payment test requires a disposable local authority database")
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
	connection, err := root.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrations.NewRunner(connection.Conn())
	if err == nil {
		err = runner.Up(ctx, all, "all")
	}
	connection.Release()
	if err != nil {
		t.Fatal(err)
	}
	rolePool := func(role string) *pgxpool.Pool {
		t.Helper()
		config := root.Config()
		config.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
			_, err := c.Exec(ctx, "SET ROLE "+pgx.Identifier{role}.Sanitize())
			return err
		}
		pool, err := pgxpool.NewWithConfig(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		return pool
	}
	paymentPool := rolePool("planext4u_payment_runtime")
	bookingOwner := rolePool("planext4u_booking_owner")
	bookingRuntime := rolePool("planext4u_booking_runtime")
	now := time.Now().UTC()
	secret := []byte("booking-receipt-synthetic-webhook-secret")
	provider := &postgresPaymentProvider{}
	service, err := NewPostgresService(paymentPool, func() time.Time { return now },
		map[Method][]byte{MethodRazorpay: secret}, map[Method]ProviderInitializer{MethodRazorpay: provider})
	if err != nil {
		t.Fatal(err)
	}
	scope := Scope{TenantID: uuid.NewString(), Country: "IN", CustomerID: uuid.NewString()}
	booking := uuid.NewString()
	amount := Money{AmountMinor: 50000, Currency: "INR"}
	key := "booking-create-" + booking + "-payment"
	created, _, err := CreateHostedBefore(ctx, service, scope, key, booking, MethodRazorpay, amount, Payer{}, now.Add(10*time.Minute))
	if err != nil || created.Status != StatusProviderOrderCreated {
		t.Fatalf("hosted deposit did not initialize: %v, %s", err, created.Status)
	}
	const proofSQL = `SELECT payment.saved_address_booking_deposit_closed($1,$2,$3,$4,$5,$6,$7,$8)`
	args := []any{scope.TenantID, scope.Country, scope.CustomerID, booking, created.ID, MethodRazorpay, amount.AmountMinor, amount.Currency}
	assertProof := func(want bool, arguments ...any) {
		t.Helper()
		tx, err := bookingOwner.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		var got bool
		if err := tx.QueryRow(ctx, proofSQL, arguments...).Scan(&got); err != nil || got != want {
			t.Fatalf("closed booking proof=%t want %t: %v", got, want, err)
		}
	}
	assertProof(false, args...)
	body := razorpayPaymentEvent(t, "payment.captured", created.ID, created.ProviderReference, "pay_verified_"+created.ID[:8], amount.AmountMinor)
	if _, _, err = service.HandleProviderWebhook(MethodRazorpay, Sign(secret, body), "capture-"+created.ID, body); err != nil {
		t.Fatal(err)
	}
	assertProof(false, args...)
	acknowledge := func() {
		t.Helper()
		count, err := service.ProcessOutcomes(ctx, 10, func(_ context.Context, _ string, actual Payment) error {
			if actual.ID != created.ID || actual.Amount != amount || (actual.Status != StatusCaptured && actual.Status != StatusReconciled) {
				return ErrReconciliation
			}
			return nil
		})
		if err != nil || count != 1 {
			t.Fatalf("capture was not acknowledged: %d, %v", count, err)
		}
	}
	acknowledge()
	assertProof(true, args...)
	for i, wrong := range []any{uuid.NewString(), "NG", uuid.NewString(), uuid.NewString(), uuid.NewString(), MethodPaystack, int64(49999), "NGN"} {
		other := append([]any{}, args...)
		other[i] = wrong
		assertProof(false, other...)
	}
	if _, err = bookingRuntime.Exec(ctx, proofSQL, args...); err == nil {
		t.Fatal("ordinary booking runtime could execute the payment owner projection")
	}
	if _, err = bookingOwner.Exec(ctx, `SELECT provider_reference FROM payment.payments`); err == nil {
		t.Fatal("booking owner gained access to raw payment rows")
	}
	otherIsolation, err := bookingOwner.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	var closed bool
	if err := otherIsolation.QueryRow(ctx, proofSQL, args...).Scan(&closed); err != nil || closed {
		t.Fatalf("a stale isolation mode accepted the proof: %t, %v", closed, err)
	}
	if err := otherIsolation.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	writer, err := paymentPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback(ctx)
	if _, err = writer.Exec(ctx, `UPDATE payment.payments SET updated_at=updated_at WHERE id=$1`, created.ID); err != nil {
		t.Fatal(err)
	}
	assertProof(false, args...)
	if err := writer.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	assertProof(true, args...)

	if _, err = service.ReconcileWithProvider(ctx, scope, created.ID); err != nil {
		t.Fatal(err)
	}
	assertProof(false, args...)
	acknowledge()
	assertProof(true, args...)

	mismatch := razorpayPaymentEvent(t, "payment.captured", created.ID, created.ProviderReference, "pay_verified_"+created.ID[:8], amount.AmountMinor-1)
	if _, _, err = service.HandleProviderWebhook(MethodRazorpay, Sign(secret, mismatch), "mismatch-"+created.ID, mismatch); !errors.Is(err, ErrReconciliation) {
		t.Fatalf("provider mismatch did not record an exception: %v", err)
	}
	assertProof(false, args...)
}
