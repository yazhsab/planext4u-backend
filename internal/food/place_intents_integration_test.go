//go:build integration

package food

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	pay "github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

func TestPostgresFoodPlacementRecoversLostMoneyAndSourceCommit(t *testing.T) {
	dsn := os.Getenv("FOOD_PLACE_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("FOOD_PLACE_DATABASE_TEST_URL is not set")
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
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	catalogue, err := migrations.Discover(migrationRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	runner, err := migrations.NewRunner(conn.Conn())
	if err != nil {
		t.Fatal(err)
	}
	if err = runner.Up(ctx, catalogue, "all"); err != nil {
		t.Fatal(err)
	}
	conn.Release()
	seedPostgresFood(t, ctx, pool, time.Now().UTC())
	t.Run("intent-failure-before-money", func(t *testing.T) {
		f := newFoodPlaceFixture(t, pool)
		drop := failFoodWrite(t, pool, "place_intents", "")
		if _, _, err := f.service.CreateOrder(f.actor, f.key, f.request("WALLET")); err == nil {
			t.Fatal("failed authorization persisted")
		}
		drop()
		f.assertMoney(t, 0, 0, 1000)
	})
	for _, stage := range []string{"wallet", "payment", "source", "finish"} {
		t.Run(stage, func(t *testing.T) {
			f := newFoodPlaceFixture(t, pool)
			var drop func()
			switch stage {
			case "wallet":
				f.service.wallet = &lostFoodWallet{PostgresService: f.points}
			case "payment":
				f.service.payments = &lostFoodPayment{PostgresService: f.payments}
			case "source":
				drop = failFoodWrite(t, pool, "orders", "")
			case "finish":
				drop = failFoodWrite(t, pool, "place_intents", "NEW.state='COMPLETED'")
			}
			if _, _, err := f.service.CreateOrder(f.actor, f.key, f.request("WALLET")); !errors.Is(err, ErrPlacementPending) {
				t.Fatalf("missing crash window %v", err)
			}
			if drop != nil {
				drop()
			}
			if _, _, err := f.service.CreateOrder(f.actor, f.key+"-different", f.request("WALLET")); !errors.Is(err, ErrConflict) {
				t.Fatalf("same cart accepted a second money command: %v", err)
			}
			// Frozen points and totals must survive policy/catalog changes.
			if _, err := pool.Exec(ctx, `UPDATE food.policies SET wallet_point_value_minor=1000 WHERE tenant_id=$1`, f.actor.TenantID); err != nil {
				t.Fatal(err)
			}
			f.advance(3 * time.Minute)
			f.restart(t)
			if count, err := f.service.RecoverPlaceIntents(ctx, 10); err != nil || count != 1 {
				t.Fatalf("recovery %d %v", count, err)
			}
			result, replay, err := f.service.CreateOrder(f.actor, f.key, f.request("WALLET"))
			if err != nil || !replay || result.Total != f.cart.Total || result.Status != StatusPendingRestaurant {
				t.Fatalf("frozen source %+v %v %v", result, replay, err)
			}
			f.assertMoney(t, 1, 1, 728)
			if _, _, err = f.service.CreateOrder(f.actor, f.key, f.request("RAZORPAY")); !errors.Is(err, ErrIdempotencyConflict) {
				t.Fatalf("changed method reused %v", err)
			}
			other := f.actor
			other.Subject = uuid.NewString()
			if _, _, err = f.service.CreateOrder(other, f.key, f.request("WALLET")); !errors.Is(err, ErrForbidden) {
				t.Fatalf("cross-subject intent/cart reused %v", err)
			}
			transaction, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = transaction.Exec(ctx, `SET LOCAL ROLE planext4u_food_runtime`); err != nil {
				t.Fatal(err)
			}
			if _, err = transaction.Exec(ctx, `UPDATE food.place_intents SET authorized_terms='{}'::jsonb WHERE customer_identity_id=$1`, f.actor.Subject); err == nil {
				t.Fatal("runtime can rewrite authorized financial terms")
			}
			_ = transaction.Rollback(ctx)
		})
	}
	t.Run("expired-wallet-ack-loss-never-creates-payment", func(t *testing.T) {
		f := newFoodPlaceFixture(t, pool)
		f.service.wallet = &lostFoodWallet{PostgresService: f.points}
		if _, _, err := f.service.CreateOrder(f.actor, f.key, f.request("WALLET")); !errors.Is(err, ErrPlacementPending) {
			t.Fatal(err)
		}
		f.advance(30 * time.Minute)
		f.restart(t)
		if count, err := f.service.RecoverPlaceIntents(ctx, 10); err != nil || count != 1 {
			t.Fatalf("expiry %d %v", count, err)
		}
		f.assertMoney(t, 0, 1, 1000)
		if _, _, err = f.service.CreateOrder(f.actor, f.key, f.request("WALLET")); !errors.Is(err, ErrPlacementCancelled) {
			t.Fatalf("cancelled intent restarted %v", err)
		}
	})
	t.Run("payer-resolution-crosses-expiry", func(t *testing.T) {
		f := newFoodPlaceFixture(t, pool)
		f.service.SetPayerResolver(func(context.Context, Actor) (pay.Payer, error) {
			f.advance(30 * time.Minute)
			return pay.Payer{Email: "food-fixture@example.test"}, nil
		})
		if _, _, err := f.service.CreateOrder(f.actor, f.key, f.request("RAZORPAY")); !errors.Is(err, ErrPlacementPending) {
			t.Fatal(err)
		}
		if f.provider.inits.Load() != 0 {
			t.Fatal("expired payer resolution initialized provider")
		}
		f.restart(t)
		if _, err = f.service.RecoverPlaceIntents(ctx, 10); err != nil {
			t.Fatal(err)
		}
		f.assertMoney(t, 0, 0, 1000)
	})
	t.Run("gateway-capture-before-source-commit", func(t *testing.T) {
		f := newFoodPlaceFixture(t, pool)
		drop := failFoodWrite(t, pool, "orders", "")
		if _, _, err := f.service.CreateOrder(f.actor, f.key, f.request("RAZORPAY")); !errors.Is(err, ErrPlacementPending) {
			t.Fatal(err)
		}
		drop()
		actual := f.payment(t)
		captured := f.capture(t, actual)
		if err := f.service.ApplyProviderOutcome(ctx, captured); err != nil {
			t.Fatalf("unknown source event must defer to durable intent %v", err)
		}
		f.advance(time.Minute)
		f.restart(t)
		if count, err := f.service.RecoverPlaceIntents(ctx, 10); err != nil || count != 1 {
			t.Fatalf("captured orphan %d %v", count, err)
		}
		result, _, err := f.service.CreateOrder(f.actor, f.key, f.request("RAZORPAY"))
		if err != nil || result.Status != StatusPendingRestaurant || result.Payment.Status != string(pay.StatusCaptured) {
			t.Fatalf("captured source %+v %v", result, err)
		}
		if f.provider.inits.Load() != 1 {
			t.Fatal("provider initialized twice")
		}
		f.assertMoney(t, 1, 0, 1000)
	})
	t.Run("late-capture-after-cancel-reopens-refund-once", func(t *testing.T) {
		f := newFoodPlaceFixture(t, pool)
		drop := failFoodWrite(t, pool, "orders", "")
		if _, _, err := f.service.CreateOrder(f.actor, f.key, f.request("RAZORPAY")); !errors.Is(err, ErrPlacementPending) {
			t.Fatal(err)
		}
		drop()
		f.advance(30 * time.Minute)
		f.restart(t)
		if count, err := f.service.RecoverPlaceIntents(ctx, 10); err != nil || count != 1 {
			t.Fatalf("expired payment source %d %v", count, err)
		}
		if count, err := f.service.RecoverCompensations(ctx, 100); err != nil || count != 1 {
			t.Fatalf("cancel unpaid source %d %v", count, err)
		}
		actual := f.payment(t)
		if actual.Status != pay.StatusCancelled {
			t.Fatalf("uncaptured payment not cancelled %+v", actual)
		}
		captured := f.capture(t, actual)
		if err := f.service.ApplyProviderOutcome(ctx, captured); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := f.service.RecoverCompensations(ctx, 100); err != nil {
				t.Fatal(err)
			}
			f.advance(10 * time.Minute)
		}
		if f.provider.refunds.Load() != 1 {
			t.Fatalf("refund submissions %d", f.provider.refunds.Load())
		}
		current, err := loadFoodOrder(ctx, pool, captured.OrderReference, false)
		if err != nil || current.Status != StatusTimedOut || current.Payment.RefundState != "SUBMITTED" {
			t.Fatalf("late capture revived source or invented settlement %+v %v", current, err)
		}
		actual = f.payment(t)
		settled := f.settleRefund(t, actual)
		if err = f.service.ApplyProviderOutcome(ctx, settled); err != nil {
			t.Fatal(err)
		}
		if count, err := f.service.RecoverCompensations(ctx, 100); err != nil || count != 1 {
			t.Fatalf("refund settlement %d %v", count, err)
		}
		current, _ = loadFoodOrder(ctx, pool, current.ID, false)
		if current.Payment.RefundState != "REFUNDED" || current.Status != StatusTimedOut {
			t.Fatalf("actual refund state %+v", current)
		}
		if err = f.service.ApplyProviderOutcome(ctx, settled); err != nil {
			t.Fatal(err)
		}
		if count, err := f.service.RecoverCompensations(ctx, 100); err != nil || count != 0 {
			t.Fatalf("settled callback replay reopened compensation: %d %v", count, err)
		}
		f.assertMoney(t, 1, 0, 1000)
	})
	t.Run("concurrent-retries", func(t *testing.T) {
		f := newFoodPlaceFixture(t, pool)
		f.service.payments = &lostFoodPayment{PostgresService: f.payments}
		if _, _, err := f.service.CreateOrder(f.actor, f.key, f.request("RAZORPAY")); !errors.Is(err, ErrPlacementPending) {
			t.Fatal(err)
		}
		f.restart(t)
		var group sync.WaitGroup
		failures := make(chan error, 8)
		for range 8 {
			group.Add(1)
			go func() {
				defer group.Done()
				_, _, err := f.service.CreateOrder(f.actor, f.key, f.request("RAZORPAY"))
				if err != nil && !errors.Is(err, ErrPlacementPending) {
					failures <- err
				}
			}()
		}
		group.Wait()
		close(failures)
		for err := range failures {
			t.Fatal(err)
		}
		if f.provider.inits.Load() != 1 {
			t.Fatalf("provider initialized %d times", f.provider.inits.Load())
		}
		f.assertMoney(t, 1, 0, 1000)
	})
}

type foodPlaceFixture struct {
	pool     *pgxpool.Pool
	actor    Actor
	key      string
	cart     Cart
	service  *PostgresService
	payments *pay.PostgresService
	points   *wallet.PostgresService
	provider *foodPlaceProvider
	secret   []byte
	now      atomic.Int64
}

func newFoodPlaceFixture(t *testing.T, pool *pgxpool.Pool) *foodPlaceFixture {
	t.Helper()
	f := &foodPlaceFixture{pool: pool, actor: Actor{TenantID: foodTenantOne, Country: "IN", Subject: uuid.NewString(), Roles: []string{"CUSTOMER"}}, key: "food-place-fixture-" + uuid.NewString(), provider: &foodPlaceProvider{}, secret: []byte("food-placement-synthetic-provider-secret-32")}
	f.now.Store(time.Now().UTC().UnixNano())
	f.restart(t)
	if _, err := pool.Exec(context.Background(), `UPDATE food.policies SET wallet_point_value_minor=100 WHERE tenant_id=$1`, foodTenantOne); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.points.Credit(wallet.Scope{TenantID: foodTenantOne, Country: "IN", CustomerID: f.actor.Subject}, "food-intent-fixture-credit", "FIXTURE", "synthetic-food-points", 1000, f.clock().Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	var err error
	f.cart, _, err = f.service.SetCart(f.actor, "food-intent-fixture-cart", CartRequest{RestaurantID: foodRestaurantOne, PostalCode: "600001", Lines: []CartLineRequest{{MenuItemID: foodMenuOne, Quantity: 2, OptionIDs: []string{foodOptionOne}}}})
	if err != nil {
		t.Fatal(err)
	}
	return f
}
func (f *foodPlaceFixture) clock() time.Time        { return time.Unix(0, f.now.Load()).UTC() }
func (f *foodPlaceFixture) advance(d time.Duration) { f.now.Add(int64(d)) }
func (f *foodPlaceFixture) request(method string) CreateOrderRequest {
	return CreateOrderRequest{CartID: f.cart.ID, PaymentMethod: method}
}
func (f *foodPlaceFixture) restart(t *testing.T) {
	t.Helper()
	f.payments, _ = pay.NewPostgresService(f.pool, f.clock, map[pay.Method][]byte{pay.MethodRazorpay: f.secret}, map[pay.Method]pay.ProviderInitializer{pay.MethodRazorpay: f.provider})
	f.points, _ = wallet.NewPostgresService(f.pool, f.clock, wallet.RewardPolicy{}, wallet.Program{})
	if err := f.payments.SetWalletRefundAuthority(f.points); err != nil {
		t.Fatal(err)
	}
	f.service, _ = NewPostgresService(f.pool, f.payments, f.points, f.clock)
	f.service.SetPayerResolver(func(context.Context, Actor) (pay.Payer, error) {
		return pay.Payer{Email: "food-fixture@example.test"}, nil
	})
}
func (f *foodPlaceFixture) payment(t *testing.T) pay.Payment {
	t.Helper()
	id := foodUUID("order", f.actor.TenantID+":"+f.actor.Country+":"+f.actor.Subject+":"+f.key)
	v, found, err := f.payments.FindPaymentByCommand(context.Background(), pay.Scope{TenantID: f.actor.TenantID, Country: f.actor.Country, CustomerID: f.actor.Subject}, foodPlaceKey(foodPlaceTerms{ID: id}, "payment"))
	if err != nil || !found {
		t.Fatalf("payment missing %v %v", found, err)
	}
	return v
}
func (f *foodPlaceFixture) capture(t *testing.T, v pay.Payment) pay.Payment {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"event": "payment.captured", "payload": map[string]any{"payment": map[string]any{"entity": map[string]any{"id": "pay_food_" + v.ID, "order_id": v.ProviderReference, "amount": v.Amount.AmountMinor, "currency": v.Amount.Currency, "status": "captured", "notes": map[string]string{"planext4u_payment_id": v.ID}}}}})
	result, _, err := f.payments.HandleProviderWebhook(pay.MethodRazorpay, pay.Sign(f.secret, body), "food-capture-"+v.ID, body)
	if err != nil {
		t.Fatal(err)
	}
	return result
}
func (f *foodPlaceFixture) settleRefund(t *testing.T, v pay.Payment) pay.Payment {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"event": "refund.processed", "payload": map[string]any{"refund": map[string]any{"entity": map[string]any{"id": v.ProviderRefundReference, "payment_id": v.ProviderTransactionReference, "amount": v.Amount.AmountMinor, "currency": v.Amount.Currency, "status": "processed", "notes": map[string]string{"planext4u_payment_id": v.ID}}}}})
	result, _, err := f.payments.HandleProviderWebhook(pay.MethodRazorpay, pay.Sign(f.secret, body), "food-refund-"+v.ID, body)
	if err != nil {
		t.Fatal(err)
	}
	return result
}
func (f *foodPlaceFixture) assertMoney(t *testing.T, payments, debits int, balance int64) {
	t.Helper()
	var count int
	for table, want := range map[string]int{"payment.payments": payments, "food.orders": payments} {
		if err := f.pool.QueryRow(context.Background(), fmt.Sprintf("SELECT count(*) FROM %s WHERE customer_identity_id=$1", table), f.actor.Subject).Scan(&count); err != nil || count != want {
			t.Fatalf("%s count=%d expected=%d %v", table, count, want, err)
		}
	}
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM wallet.ledger_entries WHERE customer_identity_id=$1 AND entry_type='DEBIT'`, f.actor.Subject).Scan(&count); err != nil || count != debits {
		t.Fatalf("debits=%d %v", count, err)
	}
	account, err := f.points.Account(wallet.Scope{TenantID: f.actor.TenantID, Country: f.actor.Country, CustomerID: f.actor.Subject})
	if err != nil || account.Balance != balance || !wallet.Verify(account) {
		t.Fatalf("wallet %+v %v", account, err)
	}
}
func failFoodWrite(t *testing.T, pool *pgxpool.Pool, table, when string) func() {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `CREATE OR REPLACE FUNCTION food.fixture_fail_write() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'simulated food commit failure'; END $$`); err != nil {
		t.Fatal(err)
	}
	clause := ""
	event := "INSERT"
	if when != "" {
		clause = " WHEN (" + when + ")"
		event = "UPDATE"
	}
	if _, err := pool.Exec(context.Background(), "CREATE TRIGGER fixture_fail_write BEFORE "+event+" ON food."+table+" FOR EACH ROW"+clause+" EXECUTE FUNCTION food.fixture_fail_write()"); err != nil {
		t.Fatal(err)
	}
	drop := func() {
		_, _ = pool.Exec(context.Background(), "DROP TRIGGER IF EXISTS fixture_fail_write ON food."+table)
	}
	t.Cleanup(drop)
	return drop
}

type foodPlaceProvider struct{ inits, refunds atomic.Int64 }

func (p *foodPlaceProvider) Initialize(_ context.Context, v pay.ProviderInitialization) (pay.ProviderSession, error) {
	p.inits.Add(1)
	return pay.ProviderSession{ProviderReference: "order_food_" + v.PaymentID, ClientHandoff: pay.ClientHandoff{Type: "RAZORPAY_CHECKOUT", PublicKey: "rzp_test_food", ProviderOrderID: "order_food_" + v.PaymentID}}, nil
}
func (p *foodPlaceProvider) Refund(_ context.Context, v pay.ProviderRefundRequest) (pay.ProviderRefundSubmission, error) {
	p.refunds.Add(1)
	return pay.ProviderRefundSubmission{ProviderRefundReference: "rfnd_food_" + v.PaymentID, Status: pay.StatusRefundSubmitted}, nil
}

type lostFoodWallet struct {
	*wallet.PostgresService
	failed bool
}

func (w *lostFoodWallet) Redeem(s wallet.Scope, key, ref string, points int64) (wallet.LedgerEntry, bool, error) {
	v, replay, err := w.PostgresService.Redeem(s, key, ref, points)
	if !w.failed && err == nil {
		w.failed = true
		return wallet.LedgerEntry{}, false, errors.New("lost wallet ACK")
	}
	return v, replay, err
}

type lostFoodPayment struct {
	*pay.PostgresService
	failed bool
}

func (p *lostFoodPayment) Create(s pay.Scope, key, ref string, m pay.Method, amount pay.Money) (pay.Payment, bool, error) {
	v, r, e := p.PostgresService.Create(s, key, ref, m, amount)
	if !p.failed && e == nil {
		p.failed = true
		return pay.Payment{}, false, errors.New("lost payment ACK")
	}
	return v, r, e
}
func (p *lostFoodPayment) CreateWithPayer(ctx context.Context, s pay.Scope, key, ref string, m pay.Method, amount pay.Money, payer pay.Payer) (pay.Payment, bool, error) {
	v, r, e := p.PostgresService.CreateWithPayer(ctx, s, key, ref, m, amount, payer)
	if !p.failed && e == nil {
		p.failed = true
		return pay.Payment{}, false, errors.New("lost payment ACK")
	}
	return v, r, e
}

func (p *lostFoodPayment) CreateWithPayerBefore(ctx context.Context, s pay.Scope, key, ref string, m pay.Method, amount pay.Money, payer pay.Payer, expires time.Time) (pay.Payment, bool, error) {
	v, r, e := p.PostgresService.CreateWithPayerBefore(ctx, s, key, ref, m, amount, payer, expires)
	if !p.failed && e == nil {
		p.failed = true
		return pay.Payment{}, false, errors.New("lost payment ACK")
	}
	return v, r, e
}
