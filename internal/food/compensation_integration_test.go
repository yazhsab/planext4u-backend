//go:build integration

package food

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	pay "github.com/yazhsab/planext4u-backend/internal/payment"
)

type foodRecoveryPaymentFake struct {
	*foodPaymentFake
	refunds        int
	ambiguous      bool
	beforeRefund   func()
	pendingCreates bool
}

func (fake *foodRecoveryPaymentFake) Create(scope pay.Scope, key, reference string, method pay.Method, amount pay.Money) (pay.Payment, bool, error) {
	value, replay, err := fake.foodPaymentFake.Create(scope, key, reference, method, amount)
	if err != nil || !fake.pendingCreates || method == pay.MethodWallet {
		return value, replay, err
	}
	value.Status = pay.StatusAuthorisationPending
	value.ClientHandoff = &pay.ClientHandoff{Type: "RAZORPAY_CHECKOUT", PublicKey: "rzp_test_public", ProviderOrderID: "order_provider_test"}
	fake.mu.Lock()
	fake.values[value.ID] = value
	fake.mu.Unlock()
	return value, replay, nil
}

func (fake *foodRecoveryPaymentFake) CreateWithPayer(_ context.Context, scope pay.Scope, key, reference string, method pay.Method, amount pay.Money, payer pay.Payer) (pay.Payment, bool, error) {
	if payer.Email != "food-owned@example.test" {
		return pay.Payment{}, false, pay.ErrInvalidRequest
	}
	return fake.Create(scope, key, reference, method, amount)
}

func (fake *foodRecoveryPaymentFake) RequestRefundOnce(_ context.Context, _ pay.Scope, id string, amount pay.Money, _ string) (pay.Payment, error) {
	if fake.beforeRefund != nil {
		fake.beforeRefund()
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	value := fake.values[id]
	if value.RefundAmount != nil {
		return value, nil
	}
	fake.refunds++
	value.RefundAmount = &amount
	value.Status = pay.StatusRefundSubmitted
	if fake.ambiguous {
		value.Status = pay.StatusRefundFailed
	}
	fake.values[id] = value
	if fake.ambiguous {
		return value, pay.ErrProviderUnavailable
	}
	return value, nil
}

func TestPostgresFoodCompensationCommitsBeforeProviderAndRecoversAfterRestart(t *testing.T) {
	databaseURL := os.Getenv("FOOD_DATABASE_TEST_URL")
	if databaseURL == "" {
		t.Skip("FOOD_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `DROP SCHEMA IF EXISTS food CASCADE`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_, _ = pool.Exec(cleanup, `DROP SCHEMA IF EXISTS food CASCADE`)
	})
	for _, path := range []string{"../../migrations/platform/000001_service_roles.up.sql", "../../migrations/platform/000005_phase4_roles.up.sql", "../../migrations/food/000001_food.up.sql", "../../migrations/food/000002_durable_order_runtime.up.sql", "../../migrations/food/000004_compensation_intents.up.sql", "../../migrations/food/000005_pending_payment.up.sql", "../../migrations/food/000006_place_intents.up.sql"} {
		migration, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(migration)); err != nil {
			t.Fatalf("apply %s: %v", path, err)
		}
	}
	now := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	seedPostgresFood(t, ctx, pool, now)
	payments := &foodRecoveryPaymentFake{foodPaymentFake: &foodPaymentFake{values: map[string]pay.Payment{}, now: now}, ambiguous: true}
	wallets := &compensationWalletFake{WalletService: &foodWalletFake{}}
	service, _ := NewPostgresService(pool, payments, wallets, func() time.Time { return now })
	service.SetPayerResolver(func(_ context.Context, actor Actor) (pay.Payer, error) {
		if actor.TenantID != foodTenantOne || actor.Country != "IN" || actor.Subject != foodCustomerOne {
			return pay.Payer{}, pay.ErrPaymentNotFound
		}
		return pay.Payer{Email: "food-owned@example.test"}, nil
	})
	customer := Actor{TenantID: foodTenantOne, Country: "IN", Subject: foodCustomerOne, Roles: []string{"CUSTOMER"}}
	vendor := Actor{TenantID: foodTenantOne, Country: "IN", Subject: foodOwnerOne, Roles: []string{"RESTAURANT_VENDOR"}}
	create := func(suffix, method string) Order {
		t.Helper()
		cart, _, err := service.SetCart(customer, "compensation-cart-"+suffix, CartRequest{RestaurantID: foodRestaurantOne, PostalCode: "600001", Lines: []CartLineRequest{{MenuItemID: foodMenuOne, Quantity: 1, OptionIDs: []string{foodOptionOne}}}})
		if err != nil {
			t.Fatal(err)
		}
		value, _, err := service.CreateOrder(customer, "compensation-order-"+suffix, CreateOrderRequest{CartID: cart.ID, PaymentMethod: method})
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	value := create("captured", "RAZORPAY")
	key := "food-reject-durable-0001"
	rejected, replay, err := service.RestaurantTransition(vendor, key, value.ID, value.Revision, RestaurantTransitionRequest{Status: StatusRejected, Reason: "Kitchen capacity exhausted"})
	if err != nil || replay || rejected.Status != StatusRejected || rejected.Payment.RefundState != "PENDING" || payments.refunds != 0 {
		t.Fatalf("decision did not commit independently: %+v replay=%t refunds=%d err=%v", rejected, replay, payments.refunds, err)
	}
	down, err := os.ReadFile("../../migrations/food/000004_compensation_intents.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(down)); err == nil {
		t.Fatal("rollback discarded a pending financial intent")
	}
	payments.beforeRefund = func() {
		t.Helper()
		var status string
		var pending int
		if err := pool.QueryRow(ctx, `SELECT status FROM food.orders WHERE id=$1`, value.ID).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM food.compensation_intents WHERE order_id=$1 AND completed_at IS NULL`, value.ID).Scan(&pending); err != nil || status != "REJECTED" || pending != 1 {
			t.Fatalf("provider called before durable decision: status=%s pending=%d err=%v", status, pending, err)
		}
	}
	// A crashed claimant excludes concurrent workers until its lease expires.
	if _, found, err := service.claimCompensation(ctx); err != nil || !found {
		t.Fatalf("initial claim found=%t err=%v", found, err)
	}
	restarted, _ := NewPostgresService(pool, payments, wallets, func() time.Time { return now })
	if count, err := restarted.RecoverCompensations(ctx, 100); err != nil || count != 0 || payments.refunds != 0 {
		t.Fatalf("live lease was stolen: count=%d err=%v", count, err)
	}
	now = now.Add(61 * time.Second)
	if count, err := restarted.RecoverCompensations(ctx, 100); err == nil || count != 0 || payments.refunds != 1 {
		t.Fatalf("ambiguous provider attempt: count=%d refunds=%d err=%v", count, payments.refunds, err)
	}
	loaded, err := restarted.Order(customer, value.ID)
	if err != nil || loaded.Payment.Status != string(pay.StatusRefundFailed) || loaded.Payment.RefundState != "RECONCILIATION_REQUIRED" {
		t.Fatalf("ambiguous outcome was hidden: %+v err=%v", loaded.Payment, err)
	}
	now = now.Add(5 * time.Minute)
	if count, err := restarted.RecoverCompensations(ctx, 100); err != nil || count != 0 || payments.refunds != 1 {
		t.Fatalf("ambiguous refund resubmitted: count=%d refunds=%d err=%v", count, payments.refunds, err)
	}
	payments.mu.Lock()
	authoritative := payments.values[value.Payment.Reference]
	authoritative.Status = pay.StatusRefunded
	payments.values[authoritative.ID] = authoritative
	payments.mu.Unlock()
	now = now.Add(5 * time.Minute)
	if count, err := restarted.RecoverCompensations(ctx, 100); err != nil || count != 1 || payments.refunds != 1 {
		t.Fatalf("callback settlement not recovered: count=%d refunds=%d err=%v", count, payments.refunds, err)
	}
	loaded, err = restarted.Order(customer, value.ID)
	if err != nil || loaded.Payment.RefundState != "REFUNDED" {
		t.Fatalf("settled source: %+v err=%v", loaded.Payment, err)
	}
	if _, replay, err = restarted.RestaurantTransition(vendor, key, value.ID, value.Revision, RestaurantTransitionRequest{Status: StatusRejected, Reason: "Kitchen capacity exhausted"}); err != nil || !replay || payments.refunds != 1 {
		t.Fatalf("lost-response replay: replay=%t refunds=%d err=%v", replay, payments.refunds, err)
	}
	wrongTenant := customer
	wrongTenant.TenantID = foodTenantTwo
	if _, err := restarted.Order(wrongTenant, value.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("compensated source crossed tenant: %v", err)
	}
	// Expiration records another durable decision and cancels the uncaptured
	// payment only when the worker resumes, without changing it to refunded.
	timed := create("uncaptured", "RAZORPAY")
	payments.mu.Lock()
	uncaptured := payments.values[timed.Payment.Reference]
	uncaptured.Status = pay.StatusAuthorised
	payments.values[uncaptured.ID] = uncaptured
	payments.mu.Unlock()
	now = now.Add(4 * time.Minute)
	if count, err := restarted.Expire(ctx, 100); err != nil || count != 1 {
		t.Fatalf("timeout decision: count=%d err=%v", count, err)
	}
	loaded, err = restarted.Order(customer, timed.ID)
	if err != nil || loaded.Status != StatusTimedOut || loaded.Payment.RefundState != "PENDING" {
		t.Fatalf("timeout source: %+v err=%v", loaded, err)
	}
	if count, err := restarted.RecoverCompensations(ctx, 100); err != nil || count != 1 {
		t.Fatalf("timeout recovery: count=%d err=%v", count, err)
	}
	loaded, err = restarted.Order(customer, timed.ID)
	if err != nil || loaded.Payment.Status != string(pay.StatusCancelled) || loaded.Payment.RefundState != "CANCELLED" || payments.refunds != 1 {
		t.Fatalf("timeout compensation: %+v refunds=%d err=%v", loaded.Payment, payments.refunds, err)
	}
	// Crash after the wallet authority committed but before the food receipt.
	// The restarted worker repeats the same ledger key and preserves the actual
	// captured payment history instead of inventing provider settlement.
	walletOrder := create("wallet", "WALLET")
	if _, _, err := restarted.RestaurantTransition(vendor, "food-wallet-reject-0001", walletOrder.ID, walletOrder.Revision, RestaurantTransitionRequest{Status: StatusRejected, Reason: "Kitchen capacity exhausted"}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := restarted.claimCompensation(ctx); err != nil || !found {
		t.Fatalf("wallet claim found=%t err=%v", found, err)
	}
	walletPending, err := loadFoodOrder(ctx, pool, walletOrder.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if done, err := compensateFood(ctx, payments, wallets, &walletPending); err != nil || !done {
		t.Fatalf("wallet authority: done=%t err=%v", done, err)
	}
	now = now.Add(61 * time.Second)
	secondRestart, _ := NewPostgresService(pool, payments, wallets, func() time.Time { return now })
	if count, err := secondRestart.RecoverCompensations(ctx, 100); err != nil || count != 1 || len(wallets.keys) != 2 || wallets.keys[0] != wallets.keys[1] || payments.refunds != 1 {
		t.Fatalf("wallet restart: count=%d keys=%+v refunds=%d err=%v", count, wallets.keys, payments.refunds, err)
	}
	loaded, err = secondRestart.Order(customer, walletOrder.ID)
	if err != nil || loaded.Payment.RefundState != "WALLET_REVERSED" || loaded.Payment.Status != string(pay.StatusCaptured) {
		t.Fatalf("wallet source history: %+v err=%v", loaded.Payment, err)
	}
	payments.pendingCreates = true
	pending := create("awaiting-payment", "RAZORPAY")
	if pending.Status != StatusPendingPayment || len(pending.AllowedActions) != 0 || pending.Payment.ClientHandoff == nil {
		t.Fatalf("unpaid order released: %+v", pending)
	}
	if _, _, err := secondRestart.RestaurantTransition(vendor, "unpaid-food-accept-deny1", pending.ID, pending.Revision, RestaurantTransitionRequest{Status: StatusAccepted}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("restaurant accepted unpaid order: %v", err)
	}
	vendorView, err := secondRestart.Order(vendor, pending.ID)
	if err != nil || vendorView.Payment.ClientHandoff != nil {
		t.Fatalf("provider handoff disclosed to vendor: %+v err=%v", vendorView.Payment, err)
	}
	customerView, err := secondRestart.Order(customer, pending.ID)
	if err != nil || customerView.Payment.ClientHandoff == nil || customerView.Status != StatusPendingPayment {
		t.Fatalf("customer cannot resume payment after restart: %+v err=%v", customerView.Payment, err)
	}
	if count, err := secondRestart.ReconcilePayments(ctx, 100); err != nil || count != 0 {
		t.Fatalf("checkout return invented capture: count=%d err=%v", count, err)
	}
	now = now.Add(4 * time.Minute)
	payments.mu.Lock()
	captured := payments.values[pending.Payment.Reference]
	captured.Status, captured.UpdatedAt = pay.StatusCaptured, now
	payments.values[captured.ID] = captured
	payments.mu.Unlock()
	if count, err := secondRestart.ReconcilePayments(ctx, 100); err != nil || count != 1 {
		t.Fatalf("durable capture recovery: count=%d err=%v", count, err)
	}
	customerView, err = secondRestart.Order(customer, pending.ID)
	if err != nil || customerView.Status != StatusPendingRestaurant || !customerView.AcceptBy.Equal(now.Add(3*time.Minute)) || customerView.Payment.ClientHandoff != nil {
		t.Fatalf("acceptance window did not start at capture observation: %+v err=%v", customerView, err)
	}
	if _, _, err := secondRestart.RestaurantTransition(vendor, "paid-food-accept-00001", pending.ID, customerView.Revision, RestaurantTransitionRequest{Status: StatusAccepted}); err != nil {
		t.Fatalf("paid order unavailable: %v", err)
	}
	unpaidExpired := create("payment-expired", "RAZORPAY")
	now = now.Add(21 * time.Minute)
	if count, err := secondRestart.ReconcilePayments(ctx, 100); err != nil || count != 1 {
		t.Fatalf("payment expiry not durable: count=%d err=%v", count, err)
	}
	if count, err := secondRestart.RecoverCompensations(ctx, 100); err != nil || count != 1 {
		t.Fatalf("expired payment not cancelled: count=%d err=%v", count, err)
	}
	customerView, err = secondRestart.Order(customer, unpaidExpired.ID)
	if err != nil || customerView.Status != StatusTimedOut || customerView.Payment.RefundState != "CANCELLED" {
		t.Fatalf("unpaid expiry outcome: %+v err=%v", customerView, err)
	}
}
