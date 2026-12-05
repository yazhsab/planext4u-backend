//go:build integration

package bookingbalance

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time          { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *testClock) advance(d time.Duration) { c.mu.Lock(); c.now = c.now.Add(d); c.mu.Unlock() }

type balanceProvider struct {
	mu             sync.Mutex
	calls, refunds int
	refundError    bool
}

func (p *balanceProvider) Initialize(_ context.Context, v payment.ProviderInitialization) (payment.ProviderSession, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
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

type balanceFixture struct {
	root     *pgxpool.Pool
	pool     *pgxpool.Pool
	payments *payment.PostgresService
	provider *balanceProvider
	clock    *testClock
	service  *Service
	scope    Scope
	id       string
	original payment.Payment
	secret   []byte
}

func TestPostgresBookingFinalBalanceAuthorityConsentRecoveryAndRefunds(t *testing.T) {
	dsn := os.Getenv("BOOKING_FINAL_BALANCE_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("BOOKING_FINAL_BALANCE_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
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
	bookingPool := restrictedPool(t, ctx, dsn, "planext4u_booking_runtime")
	defer bookingPool.Close()
	paymentPool := restrictedPool(t, ctx, dsn, "planext4u_payment_runtime")
	defer paymentPool.Close()
	walletPool := restrictedPool(t, ctx, dsn, "planext4u_wallet_runtime")
	defer walletPool.Close()
	newFixture := func(t *testing.T) *balanceFixture { return newBalanceFixture(t, ctx, root, bookingPool, paymentPool) }
	t.Run("single-owner-connection-does-not-reborrow-during-recovery", func(t *testing.T) {
		config := bookingPool.Config()
		config.MaxConns, config.MinConns = 1, 0
		single, err := pgxpool.NewWithConfig(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		defer single.Close()
		f := newBalanceFixture(t, ctx, root, single, paymentPool)
		bounded, stop := context.WithTimeout(ctx, 8*time.Second)
		defer stop()
		value, _, err := f.service.Collect(bounded, f.scope, "single-owner-balance-consent", f.id, Request{ExpectedRevision: 1, PaymentMethod: payment.MethodRazorpay})
		if err != nil || value.Payment == nil || value.State != "PAYMENT_PENDING" {
			t.Fatal("owner connection reborrow during consent", value.State, err)
		}
		f.event(t, bounded, *value.Payment, payment.StatusCaptured)
		f.restart(t)
		value, err = f.service.Get(bounded, f.scope, f.id)
		if err != nil || value.State != "SETTLED" || value.Balance.AmountMinor != 40000 {
			t.Fatal("owner connection reborrow during recovery", value.State, err)
		}
		if calls, _ := f.provider.counts(); calls != 2 {
			t.Fatal("recovery initialized duplicate external payment", calls)
		}
	})
	t.Run("consent-scope-concurrency-and-full-settlement", func(t *testing.T) {
		f := newFixture(t)
		view, err := f.service.Get(ctx, f.scope, f.id)
		if err != nil || view.State != "AVAILABLE" || view.Balance.AmountMinor != 40000 {
			t.Fatalf("balance %#v %v", view, err)
		}
		wrong := f.scope
		wrong.CustomerID = uuid.NewString()
		if _, err = f.service.Get(ctx, wrong, f.id); !errors.Is(err, ErrNotFound) {
			t.Fatal("customer leakage", err)
		}
		wrong = f.scope
		wrong.Country = "NG"
		if _, err = f.service.Get(ctx, wrong, f.id); !errors.Is(err, ErrNotFound) {
			t.Fatal("country leakage", err)
		}
		if _, _, err = f.service.Collect(ctx, f.scope, "stale-customer-authorization", f.id, Request{ExpectedRevision: 2, PaymentMethod: payment.MethodRazorpay}); !errors.Is(err, ErrConflict) {
			t.Fatal("stale consent", err)
		}
		var wg sync.WaitGroup
		errs := make(chan error, 12)
		for range 12 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _, e := f.service.Collect(ctx, f.scope, "same-customer-balance-key", f.id, Request{ExpectedRevision: 1, PaymentMethod: payment.MethodRazorpay})
				errs <- e
			}()
		}
		wg.Wait()
		close(errs)
		for e := range errs {
			if e != nil && !errors.Is(e, ErrPending) {
				t.Fatal(e)
			}
		}
		view, err = f.service.Get(ctx, f.scope, f.id)
		if err != nil || view.Payment == nil || view.State != "PAYMENT_PENDING" {
			t.Fatalf("pending %#v %v", view, err)
		}
		if calls, _ := f.provider.counts(); calls != 2 {
			t.Fatal("duplicate external initialization", calls)
		}
		immutability, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = immutability.Exec(ctx, `UPDATE booking.final_balance_intents SET amount_minor=1 WHERE booking_id=$1`, f.id); err == nil {
			t.Fatal("runtime rewrote customer-authorized price")
		}
		_ = immutability.Rollback(ctx)
		if _, _, err = f.service.Collect(ctx, f.scope, "a-second-authorization-key", f.id, Request{ExpectedRevision: 1, PaymentMethod: payment.MethodRazorpay}); !errors.Is(err, ErrConflict) {
			t.Fatal("duplicate balance", err)
		}
		paid := f.event(t, ctx, *view.Payment, payment.StatusCaptured)
		f.restart(t)
		if err = f.service.ApplyProviderOutcome(ctx, paid); err != nil {
			t.Fatal(err)
		}
		view, err = f.service.Get(ctx, f.scope, f.id)
		if err != nil || view.State != "SETTLED" {
			t.Fatalf("settled %#v %v", view, err)
		}
		var amount int64
		if err = f.root.QueryRow(ctx, `SELECT amount_minor FROM booking.franchise_final_balance_receipts WHERE booking_id=$1`, f.id).Scan(&amount); err != nil || amount != 40000 {
			t.Fatal("franchise balance receipt", amount, err)
		}
		if _, err = f.root.Exec(ctx, `UPDATE booking.bookings SET revision=2,status='COMPLETED' WHERE id=$1`, f.id); err != nil {
			t.Fatal(err)
		}
		if _, replay, e := f.service.Collect(ctx, f.scope, "same-customer-balance-key", f.id, Request{ExpectedRevision: 1, PaymentMethod: payment.MethodRazorpay}); e != nil || !replay {
			t.Fatal("purchased terms did not survive progress", e)
		}
		if _, err = f.root.Exec(ctx, `UPDATE booking.bookings SET revision=3,status='CANCELLED' WHERE id=$1`, f.id); err != nil {
			t.Fatal(err)
		}
		view, err = f.service.Get(ctx, f.scope, f.id)
		if err != nil || view.State != "REFUND_PENDING" {
			t.Fatal("no durable compensation", view.State, err)
		}
		if _, refunds := f.provider.counts(); refunds != 0 {
			t.Fatal("read submitted a refund")
		}
		f.clock.advance(31 * time.Second)
		if _, err = f.service.Recover(ctx, 100); err != nil {
			t.Fatal(err)
		}
		view, err = f.service.Get(ctx, f.scope, f.id)
		if err != nil || view.State != "REFUND_PENDING" || view.Payment.Status != payment.StatusRefundSubmitted {
			t.Fatal("submission incorrectly settled", view.State, err)
		}
		refunded := f.event(t, ctx, *view.Payment, payment.StatusRefunded)
		if err = f.service.ApplyProviderOutcome(ctx, refunded); err != nil {
			t.Fatal(err)
		}
		view, err = f.service.Get(ctx, f.scope, f.id)
		if err != nil || view.State != "REFUNDED" {
			t.Fatal("verified refund missing", view.State, err)
		}
		if calls, refunds := f.provider.counts(); calls != 2 || refunds != 1 {
			t.Fatal("duplicate money", calls, refunds)
		}
	})
	t.Run("purchased-terms-block-corruption-before-first-and-renewed-consent", func(t *testing.T) {
		changes := []struct{ name, sql string }{
			{"price", `price_minor=60000`},
			{"deposit", `amount_due_minor=11000`},
			{"currency", `currency='NGN'`},
			{"missing-snapshot", `offering_snapshot='{}'`},
			{"payment-mode", `offering_snapshot=jsonb_set(offering_snapshot,'{payment_mode}','"FULL"')`},
			{"fractional-deposit", `offering_snapshot=jsonb_set(offering_snapshot,'{advance,amount_minor}','10000.5')`},
			{"malformed-deposit", `offering_snapshot=jsonb_set(offering_snapshot,'{advance,amount_minor}','"untrusted"')`},
		}
		for _, renewed := range []bool{false, true} {
			for _, change := range changes {
				t.Run(fmt.Sprintf("%s-renewed-%t", change.name, renewed), func(t *testing.T) {
					f := newFixture(t)
					if renewed {
						f.service.SetPayerResolver(func(context.Context, Scope) (payment.Payer, error) {
							return payment.Payer{}, errors.New("payer unavailable")
						})
						if _, _, err := f.service.Collect(ctx, f.scope, "original-expiring-consent", f.id, Request{ExpectedRevision: 1, PaymentMethod: payment.MethodRazorpay}); !errors.Is(err, ErrPending) {
							t.Fatal(err)
						}
						f.clock.advance(16 * time.Minute)
						if _, err := f.service.Recover(ctx, 100); err != nil {
							t.Fatal(err)
						}
						f.restart(t)
					}
					if _, err := f.root.Exec(ctx, `UPDATE booking.bookings SET revision=2,`+change.sql+` WHERE id=$1`, f.id); err != nil {
						t.Fatal(err)
					}
					if _, err := f.service.Get(ctx, f.scope, f.id); !errors.Is(err, ErrIncomplete) {
						t.Fatal("corrupt quote accepted", err)
					}
					if _, _, err := f.service.Collect(ctx, f.scope, "new-customer-balance-consent", f.id, Request{ExpectedRevision: 2, PaymentMethod: payment.MethodRazorpay}); !errors.Is(err, ErrIncomplete) {
						t.Fatal("corrupt purchased terms authorized", err)
					}
					if calls, _ := f.provider.counts(); calls != 1 {
						t.Fatal("corruption initialized new money", calls)
					}
				})
			}
		}
	})
	t.Run("original-intent-binds-coordinated-snapshot-and-row-changes", func(t *testing.T) {
		f := newFixture(t)
		hold := uuid.NewString()
		if _, err := f.root.Exec(ctx, `INSERT INTO booking.slot_holds(id,tenant_id,country,customer_identity_id,slot_id,status,expires_at,created_at)
 SELECT $2,tenant_id,country,customer_identity_id,slot_id,'CONSUMED',payment_expires_at,created_at FROM booking.bookings WHERE id=$1`, f.id, hold); err != nil {
			t.Fatal(err)
		}
		if _, err := f.root.Exec(ctx, `INSERT INTO booking.creation_intents(id,tenant_id,country,customer_identity_id,idempotency_key,request_fingerprint,hold_id,slot_id,authorized_terms,progress,state,created_at,updated_at)
 SELECT id,tenant_id,country,customer_identity_id,'original-purchased-terms',$3,$2,slot_id,
 jsonb_build_object('ID',id::text,'Scope',jsonb_build_object('TenantID',tenant_id::text,'Country',country,'CustomerID',customer_identity_id::text),'Offering',offering_snapshot,'Amount',jsonb_build_object('amount_minor',amount_due_minor,'currency',currency),'Request',jsonb_build_object('payment_method',payment_snapshot->>'method')),
 jsonb_build_object('PaymentID',payment_id::text),'COMPLETED',created_at,updated_at FROM booking.bookings WHERE id=$1`, f.id, hold, strings.Repeat("c", 64)); err != nil {
			t.Fatal(err)
		}
		if view, err := f.service.Get(ctx, f.scope, f.id); err != nil || view.State != "AVAILABLE" {
			t.Fatal("valid original purchased terms rejected", view.State, err)
		}
		if _, err := f.root.Exec(ctx, `UPDATE booking.bookings SET revision=2,price_minor=60000,offering_snapshot=jsonb_set(offering_snapshot,'{price,amount_minor}','60000') WHERE id=$1`, f.id); err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.service.Collect(ctx, f.scope, "coordinated-corruption-consent", f.id, Request{ExpectedRevision: 2, PaymentMethod: payment.MethodRazorpay}); !errors.Is(err, ErrIncomplete) {
			t.Fatal("immutable intent ignored", err)
		}
		if calls, _ := f.provider.counts(); calls != 1 {
			t.Fatal("changed purchase initialized money", calls)
		}
	})
	t.Run("lost-payment-reference-recovers-same-money", func(t *testing.T) {
		f := newFixture(t)
		drop := f.failUpdate(t, ctx, `NEW.payment_id IS NOT NULL`)
		_, _, err := f.service.Collect(ctx, f.scope, "lost-payment-reference-key", f.id, Request{ExpectedRevision: 1, PaymentMethod: payment.MethodRazorpay})
		if err == nil {
			t.Fatal("fault not reached")
		}
		drop()
		f.restart(t)
		if _, err = f.service.Recover(ctx, 100); err != nil {
			t.Fatal(err)
		}
		view, err := f.service.Get(ctx, f.scope, f.id)
		if err != nil || view.Payment == nil {
			t.Fatal("lost payment not recovered", err)
		}
		if calls, _ := f.provider.counts(); calls != 2 {
			t.Fatal("duplicate initialization", calls)
		}
		if _, err = f.root.Exec(ctx, `UPDATE booking.bookings SET status='CANCELLED' WHERE id=$1`, f.id); err != nil {
			t.Fatal(err)
		}
		if err = f.service.ApplyProviderOutcome(ctx, *view.Payment); err != nil {
			t.Fatal(err)
		}
		late := f.event(t, ctx, *view.Payment, payment.StatusCaptured)
		if err = f.service.ApplyProviderOutcome(ctx, late); err != nil {
			t.Fatal(err)
		}
		view, err = f.service.Get(ctx, f.scope, f.id)
		if err != nil || view.State != "LATE_REFUND_PENDING" {
			t.Fatal("late capture uncompensated", view.State, err)
		}
	})
	t.Run("authorization-expires-without-fresh-charge", func(t *testing.T) {
		f := newFixture(t)
		f.service.SetPayerResolver(func(context.Context, Scope) (payment.Payer, error) {
			return payment.Payer{}, errors.New("temporarily unavailable")
		})
		if _, _, err := f.service.Collect(ctx, f.scope, "expiring-balance-consent", f.id, Request{ExpectedRevision: 1, PaymentMethod: payment.MethodRazorpay}); !errors.Is(err, ErrPending) {
			t.Fatal(err)
		}
		f.clock.advance(16 * time.Minute)
		f.restart(t)
		if _, err := f.service.Recover(ctx, 100); err != nil {
			t.Fatal(err)
		}
		view, err := f.service.Get(ctx, f.scope, f.id)
		if err != nil || view.State != "EXPIRED" {
			t.Fatal("expired authorization", view.State, err)
		}
		if calls, _ := f.provider.counts(); calls != 1 {
			t.Fatal("fresh charge after expiry", calls)
		}
		f.clock.advance(-16 * time.Minute)
		if _, _, err = f.service.Collect(ctx, f.scope, "expiring-balance-consent", f.id, Request{ExpectedRevision: 1, PaymentMethod: payment.MethodRazorpay}); err != nil {
			t.Fatal(err)
		}
		if calls, _ := f.provider.counts(); calls != 1 {
			t.Fatal("clock rollback reactivated expired consent", calls)
		}
	})
	t.Run("superseded-late-capture-cannot-block-new-consent", func(t *testing.T) {
		f := newFixture(t)
		old, _, err := f.service.Collect(ctx, f.scope, "first-balance-authorization", f.id, Request{ExpectedRevision: 1, PaymentMethod: payment.MethodRazorpay})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.payments.CancelUncaptured(payScope(f.scope), old.Payment.ID); err != nil {
			t.Fatal(err)
		}
		if _, err = f.service.Get(ctx, f.scope, f.id); err != nil {
			t.Fatal(err)
		}
		current, _, err := f.service.Collect(ctx, f.scope, "second-balance-authorization", f.id, Request{ExpectedRevision: 1, PaymentMethod: payment.MethodRazorpay})
		if err != nil {
			t.Fatal(err)
		}
		if current.Payment.ID == old.Payment.ID {
			t.Fatal("fresh consent reused cancelled tender")
		}
		late := f.event(t, ctx, *old.Payment, payment.StatusCaptured)
		if err = f.service.ApplyProviderOutcome(ctx, late); err != nil {
			t.Fatal("late outcome blocked current consent", err)
		}
		view, err := f.service.Get(ctx, f.scope, f.id)
		if err != nil || view.IntentID != current.IntentID || view.Payment.ID != current.Payment.ID {
			t.Fatal("late receipt replaced current authorization", view, err)
		}
		var oldState string
		if err = f.root.QueryRow(ctx, `SELECT state FROM booking.final_balance_intents WHERE id=$1`, old.IntentID).Scan(&oldState); err != nil || oldState != "LATE_REFUND_PENDING" {
			t.Fatal(oldState, err)
		}
		if calls, refunds := f.provider.counts(); calls != 3 || refunds != 1 {
			t.Fatal("late capture money duplicated", calls, refunds)
		}
	})
	t.Run("partial-refund-is-not-full-balance-repayment", func(t *testing.T) {
		f := newFixture(t)
		view, _, err := f.service.Collect(ctx, f.scope, "partial-refund-authorization", f.id, Request{ExpectedRevision: 1, PaymentMethod: payment.MethodRazorpay})
		if err != nil {
			t.Fatal(err)
		}
		paid := f.event(t, ctx, *view.Payment, payment.StatusCaptured)
		if err = f.service.ApplyProviderOutcome(ctx, paid); err != nil {
			t.Fatal(err)
		}
		partial := payment.Money{AmountMinor: 1000, Currency: "INR"}
		refunding, err := f.payments.RequestRefundOnce(ctx, payScope(f.scope), paid.ID, partial, "Synthetic partial refund")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(payment.ProviderEvent{EventID: "partial-refund-" + uuid.NewString(), PaymentID: paid.ID, ProviderReference: paid.ProviderReference, ProviderTransactionReference: paid.ProviderTransactionReference, ProviderRefundReference: refunding.ProviderRefundReference, Status: payment.StatusRefunded, AmountMinor: 1000, Currency: "INR"})
		mac := hmac.New(sha256.New, f.secret)
		_, _ = mac.Write(body)
		refunded, _, err := f.payments.HandleWebhook(payment.MethodRazorpay, hex.EncodeToString(mac.Sum(nil)), body)
		if err != nil {
			t.Fatal(err)
		}
		if err = f.service.ApplyProviderOutcome(ctx, refunded); err != nil {
			t.Fatal(err)
		}
		view, err = f.service.Get(ctx, f.scope, f.id)
		if err != nil || view.State != "REVIEW_REQUIRED" {
			t.Fatal("partial refund closed whole balance", view.State, err)
		}
	})
	t.Run("disputed-paid-booking-is-held-for-review", func(t *testing.T) {
		f := newFixture(t)
		view, _, err := f.service.Collect(ctx, f.scope, "disputed-balance-consent", f.id, Request{ExpectedRevision: 1, PaymentMethod: payment.MethodRazorpay})
		if err != nil {
			t.Fatal(err)
		}
		paid := f.event(t, ctx, *view.Payment, payment.StatusCaptured)
		if err = f.service.ApplyProviderOutcome(ctx, paid); err != nil {
			t.Fatal(err)
		}
		if _, err = f.root.Exec(ctx, `UPDATE booking.bookings SET status='DISPUTED' WHERE id=$1`, f.id); err != nil {
			t.Fatal(err)
		}
		view, err = f.service.Get(ctx, f.scope, f.id)
		if err != nil || view.State != "REVIEW_REQUIRED" {
			t.Fatal("dispute ignored", view.State, err)
		}
		if _, refunds := f.provider.counts(); refunds != 0 {
			t.Fatal("dispute auto-adjudicated")
		}
		var count int
		if err = f.root.QueryRow(ctx, `SELECT count(*) FROM booking.franchise_final_balance_receipts WHERE booking_id=$1`, f.id).Scan(&count); err != nil || count != 0 {
			t.Fatal("disputed revenue eligible", count, err)
		}
	})
	t.Run("wallet-advance-uses-original-unreversed-exact-debit", func(t *testing.T) {
		f := newFixture(t)
		points, err := wallet.NewPostgresService(walletPool, f.clock.Now, wallet.RewardPolicy{}, wallet.Program{})
		if err != nil {
			t.Fatal(err)
		}
		walletScope := wallet.Scope{TenantID: f.scope.TenantID, Country: f.scope.Country, CustomerID: f.scope.CustomerID}
		if _, _, err = points.Credit(walletScope, "wallet-advance-credit-"+f.id, "TEST", "credit-"+f.id, 1000, f.clock.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		debit, _, err := points.Redeem(walletScope, "wallet-advance-debit-"+f.id, f.id, 100)
		if err != nil {
			t.Fatal(err)
		}
		// A different domain may legitimately use the same source UUID. Exact
		// debit identity, not a globally unique source reference, is authority.
		if _, _, err = points.Redeem(walletScope, "wallet-other-domain-"+f.id, f.id, 100); err != nil {
			t.Fatal(err)
		}
		paid, _, err := f.payments.CreateWithPayer(ctx, payScope(f.scope), "wallet-original-payment-"+f.id, f.id, payment.MethodWallet, payment.Money{AmountMinor: 10000, Currency: "INR"}, payment.Payer{})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(paid)
		if _, err = f.root.Exec(ctx, `UPDATE booking.bookings SET payment_id=$2,payment_snapshot=$3,wallet_debit_entry_id=$4 WHERE id=$1`, f.id, paid.ID, raw, debit.ID); err != nil {
			t.Fatal(err)
		}
		var slot string
		if err = f.root.QueryRow(ctx, `SELECT slot_id::text FROM booking.bookings WHERE id=$1`, f.id).Scan(&slot); err != nil {
			t.Fatal(err)
		}
		hold := uuid.NewString()
		if _, err = f.root.Exec(ctx, `INSERT INTO booking.slot_holds(id,tenant_id,country,customer_identity_id,slot_id,status,expires_at,created_at) VALUES($1,$2,'IN',$3,$4,'CONSUMED',$5,$6)`, hold, f.scope.TenantID, f.scope.CustomerID, slot, f.clock.Now().Add(time.Hour), f.clock.Now()); err != nil {
			t.Fatal(err)
		}
		terms, _ := json.Marshal(map[string]any{"ID": f.id, "Scope": f.scope, "Policy": map[string]int64{"WalletPointValueMinor": 100}, "Amount": payment.Money{AmountMinor: 10000, Currency: "INR"}, "Offering": map[string]any{"price": payment.Money{AmountMinor: 50000, Currency: "INR"}, "advance": payment.Money{AmountMinor: 10000, Currency: "INR"}, "payment_mode": "ADVANCE"}, "Request": map[string]string{"payment_method": "WALLET"}})
		progress, _ := json.Marshal(map[string]string{"WalletDebitID": debit.ID, "PaymentID": paid.ID})
		if _, err = f.root.Exec(ctx, `INSERT INTO booking.creation_intents(id,tenant_id,country,customer_identity_id,idempotency_key,request_fingerprint,hold_id,slot_id,authorized_terms,progress,state,created_at,updated_at) VALUES($1,$2,'IN',$3,$4,$5,$6,$7,$8,$9,'COMPLETED',$10,$10)`, f.id, f.scope.TenantID, f.scope.CustomerID, "wallet-creation-"+f.id, strings.Repeat("a", 64), hold, slot, terms, progress, f.clock.Now()); err != nil {
			t.Fatal(err)
		}
		view, err := f.service.Get(ctx, f.scope, f.id)
		if err != nil || view.State != "AVAILABLE" {
			t.Fatal("original wallet proof not accepted", view.State, err)
		}
		view, _, err = f.service.Collect(ctx, f.scope, "wallet-deposit-final-consent", f.id, Request{ExpectedRevision: 1, PaymentMethod: payment.MethodRazorpay})
		if err != nil || view.State != "PAYMENT_PENDING" {
			t.Fatal(view.State, err)
		}
		if _, _, err = points.ReverseDebit(walletScope, "reverse-original-wallet-"+f.id, debit.ID, f.id); err != nil {
			t.Fatal(err)
		}
		view, err = f.service.Get(ctx, f.scope, f.id)
		if err != nil || view.State != "REVIEW_REQUIRED" {
			t.Fatal("reversed advance funded remainder", view.State, err)
		}
	})
	var reviewed *migrations.Migration
	for i := range all {
		if all[i].Service == "booking" && all[i].Version == 14 {
			reviewed = &all[i]
		}
	}
	for _, migration := range all {
		if migration.Service != "booking" || (migration.Version != 8 && migration.Version != 9) {
			continue
		}
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if reviewed != nil {
			_, err = tx.Exec(ctx, reviewed.Down)
		}
		if err == nil {
			_, err = tx.Exec(ctx, migration.Down)
		}
		if err == nil {
			_, err = tx.Exec(ctx, migration.Up)
		}
		if err == nil && reviewed != nil {
			_, err = tx.Exec(ctx, reviewed.Up)
		}
		_ = tx.Rollback(ctx)
		if err != nil {
			t.Fatal("balance migration rollback/upgrade", err)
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
	c.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE "+role)
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	return pool
}
func newBalanceFixture(t *testing.T, ctx context.Context, root, pool, paymentPool *pgxpool.Pool) *balanceFixture {
	t.Helper()
	clock := &testClock{now: time.Now().UTC()}
	provider := &balanceProvider{}
	secret := []byte(strings.Repeat("booking-balance-provider", 2))
	payments, err := payment.NewPostgresService(paymentPool, clock.Now, map[payment.Method][]byte{payment.MethodRazorpay: secret}, map[payment.Method]payment.ProviderInitializer{payment.MethodRazorpay: provider})
	if err != nil {
		t.Fatal(err)
	}
	f := &balanceFixture{root: root, pool: pool, payments: payments, provider: provider, clock: clock, scope: Scope{TenantID: uuid.NewString(), Country: "IN", CustomerID: uuid.NewString()}, id: uuid.NewString(), secret: secret}
	original, _, err := payments.CreateWithPayer(ctx, payScope(f.scope), "original-advance-"+f.id, f.id, payment.MethodRazorpay, payment.Money{AmountMinor: 10000, Currency: "INR"}, payment.Payer{Name: "Synthetic Customer"})
	if err != nil {
		t.Fatal(err)
	}
	f.original = f.event(t, ctx, original, payment.StatusCaptured)
	offering, slot, providerID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	now := clock.Now()
	_, err = root.Exec(ctx, `INSERT INTO booking.offerings(id,tenant_id,country,provider_id,category_id,name,summary,duration_minutes,price_minor,advance_minor,currency,payment_mode,cancellation_policy_ref,reschedule_policy_ref,active,created_at,updated_at,provider_name) VALUES($1,$2,'IN',$3,$4,'Synthetic service','Verified synthetic service',60,50000,10000,'INR','ADVANCE','cancel-v1','reschedule-v1',true,$5,$5,'Synthetic provider')`, offering, f.scope.TenantID, providerID, uuid.NewString(), now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = root.Exec(ctx, `INSERT INTO booking.slots(id,offering_id,provider_id,starts_at,ends_at,timezone,capacity,buffer_minutes,policy_version,provider_revision) VALUES($1,$2,$3,$4,$5,'Asia/Kolkata',2,0,'policy-v1',1)`, slot, offering, providerID, now.Add(time.Hour), now.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(f.original)
	_, err = root.Exec(ctx, `INSERT INTO booking.bookings(id,tenant_id,country,customer_identity_id,provider_id,offering_id,slot_id,revision,status,offering_snapshot,slot_snapshot,price_minor,amount_due_minor,currency,payment_id,allowed_actions,created_at,updated_at,payment_snapshot,payment_expires_at) VALUES($1,$2,'IN',$3,$4,$5,$6,1,'ACCEPTED','{"price":{"amount_minor":50000,"currency":"INR"},"advance":{"amount_minor":10000,"currency":"INR"},"payment_mode":"ADVANCE"}','{}',50000,10000,'INR',$7,'{}',$8,$8,$9,$10)`, f.id, f.scope.TenantID, f.scope.CustomerID, providerID, offering, slot, f.original.ID, now, raw, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	f.restart(t)
	return f
}
func (f *balanceFixture) restart(t *testing.T) {
	t.Helper()
	s, err := NewService(f.pool, f.payments, f.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	s.SetPayerResolver(func(context.Context, Scope) (payment.Payer, error) {
		return payment.Payer{Name: "Synthetic Customer"}, nil
	})
	f.service = s
	if err = s.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
}
func (f *balanceFixture) event(t *testing.T, ctx context.Context, p payment.Payment, status payment.Status) payment.Payment {
	t.Helper()
	body, _ := json.Marshal(payment.ProviderEvent{EventID: "event_" + uuid.NewString(), PaymentID: p.ID, ProviderReference: p.ProviderReference, ProviderTransactionReference: "pay_" + strings.ReplaceAll(p.ID, "-", ""), ProviderRefundReference: p.ProviderRefundReference, Status: status, AmountMinor: p.Amount.AmountMinor, Currency: p.Amount.Currency})
	mac := hmac.New(sha256.New, f.secret)
	_, _ = mac.Write(body)
	value, _, err := f.payments.HandleWebhook(payment.MethodRazorpay, hex.EncodeToString(mac.Sum(nil)), body)
	if err != nil {
		t.Fatal(err)
	}
	return value
}
func (f *balanceFixture) failUpdate(t *testing.T, ctx context.Context, predicate string) func() {
	t.Helper()
	name := "fail_balance_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err := f.root.Exec(ctx, `CREATE FUNCTION booking.`+name+`() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN IF NEW.booking_id='`+f.id+`'::uuid AND (`+predicate+`) THEN RAISE EXCEPTION 'synthetic balance commit fault';END IF;RETURN NEW;END$$;CREATE TRIGGER `+name+` BEFORE UPDATE ON booking.final_balance_intents FOR EACH ROW EXECUTE FUNCTION booking.`+name+`()`)
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		_, e := f.root.Exec(ctx, `DROP TRIGGER `+name+` ON booking.final_balance_intents;DROP FUNCTION booking.`+name+`() `)
		if e != nil {
			t.Fatal(e)
		}
	}
}
