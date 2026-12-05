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
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

func TestPostgresCatalogCashTenderConservationRecoveryAndPartialReturns(t *testing.T) {
	dsn := os.Getenv("CHECKOUT_CASH_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("CHECKOUT_CASH_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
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
	defer conn.Release()
	root := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if root == "" {
		root = "../../migrations"
	}
	all, err := migrations.Discover(root)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	if err = runner.Up(ctx, all, "all"); err != nil {
		t.Fatal(err)
	}
	conn.Release()
	config, _ := pgxpool.ParseConfig(dsn)
	config.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, `SET ROLE planext4u_wallet_runtime`)
		return err
	}
	cashPool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer cashPool.Close()
	newFixture := func(t *testing.T) (*pgPlaceFixture, *walletcash.Service) {
		f := newPGPlaceFixture(t, pool)
		cash, err := walletcash.NewService(cashPool, f.payments, f.clock)
		if err != nil {
			t.Fatal(err)
		}
		cash.SetPayerResolver(func(context.Context, walletcash.Scope) (payment.Payer, error) {
			return payment.Payer{Name: "Synthetic customer"}, nil
		})
		if err = cash.Ready(ctx); err != nil {
			t.Fatal(err)
		}
		f.service.deps.CashWallet = cash
		topup, _, err := cash.CreateTopup(ctx, cashScope(f.scope), "actual-cash-funding-"+uuid.NewString(), walletcash.TopupRequest{AmountMinor: 30000, Currency: "INR", PaymentMethod: payment.MethodRazorpay})
		if err != nil || topup.Payment == nil {
			t.Fatal(err)
		}
		f.capture(t, *topup.Payment)
		paid, err := f.payments.Get(paymentScope(f.scope), topup.Payment.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err = cash.ApplyProviderOutcome(ctx, paid); err != nil {
			t.Fatal(err)
		}
		return f, cash
	}
	quote := func(t *testing.T, f *pgPlaceFixture, points, cash int64) Quote {
		t.Helper()
		q, _, err := f.service.Quote(ctx, f.scope, "cash-quote-"+uuid.NewString(), QuoteRequest{CartRevision: f.quote.CartRevision, AddressID: f.quote.Address.ID, DeliverySlot: f.quote.Delivery.ID, WalletPoints: points, CashWalletMinor: cash})
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	assertMoney := func(t *testing.T, f *pgPlaceFixture, cash *walletcash.Service, money, points int64) {
		t.Helper()
		a, err := cash.Account(ctx, cashScope(f.scope))
		if err != nil || a.BalanceMinor != money || a.AvailableMinor != money {
			t.Fatal("wrong separate money balance", a, err)
		}
		p, err := f.points.Account(walletScope(f.scope))
		if err != nil || p.Balance != points {
			t.Fatal("money changed reward points", p, err)
		}
	}
	t.Run("mixed-tender-original-unit-partial-and-cumulative-returns", func(t *testing.T) {
		f, cash := newFixture(t)
		q := quote(t, f, 400, 8000)
		if q.Total.AmountMinor != 11600 || q.WalletApplied.AmountMinor != 400 || quoteCash(q) != 8000 {
			t.Fatal("tender did not conserve original price", q)
		}
		placed, _, err := f.service.Place(ctx, f.scope, f.key, q.ID, payment.MethodRazorpay)
		if err != nil || placed.CashWalletDebit == nil || placed.Order.Snapshot.CashTender == nil || placed.Order.Snapshot.CashTender.DebitID != placed.CashWalletDebit.ID {
			t.Fatal("cash receipt absent", placed, err)
		}
		assertMoney(t, f, cash, 22000, 600)
		f.capture(t, placed.Payment)
		paid, _ := f.payments.Get(paymentScope(f.scope), placed.Payment.ID)
		if err = f.service.ApplyProviderOutcome(ctx, "cash-catalog-captured", paid); err != nil {
			t.Fatal(err)
		}
		current, err := f.orders.Get(orderScope(f.scope), placed.Order.ID)
		if err != nil {
			t.Fatal(err)
		}
		current = completeCashOrder(t, f, current)
		for i := range 2 {
			requested, _, err := f.orders.RequestReturn(orderScope(f.scope), "cash-return-request-"+uuid.NewString(), current.ID, current.Revision, []order.ReturnLine{{VariantID: current.Snapshot.Lines[0].VariantID, Quantity: 1}}, "Purchased unit returned")
			if err != nil {
				t.Fatal(err)
			}
			result, _, err := f.service.ApproveReturn(ctx, f.scope, "cash-return-approve-"+uuid.NewString(), requested.ID, requested.Revision, "Verified returned original unit")
			if err != nil || !result.Pending || result.CashWalletRefund == nil || result.CashWalletRefund.DeltaMinor != 4000 {
				t.Fatal("unit cash/points/bank split", result, err)
			}
			allocation, err := f.payments.GetRefundAllocation(ctx, paymentScope(f.scope), placed.Payment.ID, "return-"+result.Order.Return.ID)
			if err != nil || allocation.Amount.AmountMinor != 5800 {
				t.Fatal("provider refund borrowed cash tender", allocation, err)
			}
			applyCashRefundEvent(t, f, paid, allocation.ProviderRefundReference, allocation.Amount.AmountMinor)
			current, _, err = f.service.FinalizeProviderRefund("cash-refund-final-"+uuid.NewString(), placed.Payment.ID)
			if err != nil || current.Return.Status != order.StatusRefunded {
				t.Fatal("verified bank/cash return incomplete", current, err)
			}
			assertMoney(t, f, cash, int64(26000+i*4000), int64(800+i*200))
		}
		if current.Status != order.StatusRefunded {
			t.Fatal("full cumulative goods return not terminal", current.Status)
		}
	})
	t.Run("full-money-zero-external-receipt-and-refund-commit-recovery", func(t *testing.T) {
		f, cash := newFixture(t)
		q := quote(t, f, 0, 20000)
		if q.Total.AmountMinor != 0 || len(q.PaymentMethods) != 1 || q.PaymentMethods[0] != payment.MethodWallet {
			t.Fatal("full money invented external payment", q)
		}
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _, err := f.service.Place(ctx, f.scope, f.key, q.ID, payment.MethodWallet)
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil && !errors.Is(err, ErrPlacementPending) {
				t.Fatal(err)
			}
		}
		placed, _, err := f.service.Place(ctx, f.scope, f.key, q.ID, payment.MethodWallet)
		if err != nil || placed.Payment.Amount.AmountMinor != 0 || placed.Order.Status != order.StatusPlaced {
			t.Fatal("zero receipt did not require actual cash", placed, err)
		}
		assertMoney(t, f, cash, 10000, 1000)
		if f.provider.initializations.Load() != 1 {
			t.Fatal("full money created an unnecessary provider session")
		}
		current := completeCashOrder(t, f, placed.Order)
		requested, _, err := f.orders.RequestReturn(orderScope(f.scope), "full-cash-return-request", current.ID, current.Revision, []order.ReturnLine{{VariantID: current.Snapshot.Lines[0].VariantID, Quantity: 2}}, "All original goods received back")
		if err != nil {
			t.Fatal(err)
		}
		f.service.deps.Orders = &cashRefundWriteFault{OrderService: f.orders}
		result, _, err := f.service.ApproveReturn(ctx, f.scope, "full-cash-return-approval", requested.ID, requested.Revision, "Verified returned full order")
		if err == nil {
			t.Fatal("refund write fault not reached", result)
		}
		pending, readErr := f.orders.Get(orderScope(f.scope), requested.ID)
		if readErr != nil || pending.Status != order.StatusReturned {
			t.Fatal("cash refund was not committed before completion write", pending, readErr)
		}
		assertMoney(t, f, cash, 30000, 1000)
		f.service.deps.Orders = f.orders
		f.advance(5 * time.Second)
		if _, err = f.service.RecoverReturns(ctx, 100); err != nil {
			t.Fatal("zero-external refund could not recover", err)
		}
		actual, err := f.orders.Get(orderScope(f.scope), current.ID)
		if err != nil || actual.Status != order.StatusRefunded {
			t.Fatal("money return not recovered", actual, err)
		}
		assertMoney(t, f, cash, 30000, 1000)
		if f.provider.refunds.Load() != 0 {
			t.Fatal("money wallet return invented a provider refund")
		}
	})
	for _, stage := range []string{"reserve-ack", "debit-ack", "expired-after-debit"} {
		t.Run(stage, func(t *testing.T) {
			f, cash := newFixture(t)
			q := quote(t, f, 400, 8000)
			f.service.deps.CashWallet = &cashPurchaseFault{Service: cash, stage: stage}
			if _, _, err := f.service.Place(ctx, f.scope, f.key, q.ID, payment.MethodRazorpay); !errors.Is(err, ErrPlacementPending) {
				t.Fatal("cash fault not reached", err)
			}
			if stage == "expired-after-debit" {
				f.advance(11 * time.Minute)
			}
			f.restart(t)
			f.service.deps.CashWallet = cash
			if _, err = f.service.RecoverPlaceIntents(ctx, 100); err != nil {
				t.Fatal(err)
			}
			if stage == "expired-after-debit" {
				assertMoney(t, f, cash, 30000, 1000)
				if f.provider.initializations.Load() != 1 {
					t.Fatal("expired debit recovery initialized external bank payment")
				}
			} else {
				result, _, err := f.service.Place(ctx, f.scope, f.key, q.ID, payment.MethodRazorpay)
				if err != nil || result.CashWalletDebit == nil {
					t.Fatal("cash acknowledgement not recovered", result, err)
				}
				assertMoney(t, f, cash, 22000, 600)
				current, _ := f.orders.Get(orderScope(f.scope), result.Order.ID)
				current, _, err = f.orders.Transition(orderScope(f.scope), "cancel-recovered-money-order", current.ID, current.Revision, order.StatusCancelRequested, "CUSTOMER", "Cancel pending bank checkout")
				if err != nil {
					t.Fatal(err)
				}
				if _, err = f.service.RecoverCancellations(ctx, 100); err != nil {
					t.Fatal(err)
				}
				assertMoney(t, f, cash, 30000, 1000)
			}
		})
	}
}

type cashPurchaseFault struct {
	*walletcash.Service
	stage string
	fired bool
}

func (f *cashPurchaseFault) Reserve(ctx context.Context, s walletcash.Scope, key string, source walletcash.Source, amount payment.Money) (walletcash.Reservation, bool, error) {
	v, r, e := f.Service.Reserve(ctx, s, key, source, amount)
	if e == nil && !f.fired && f.stage == "reserve-ack" {
		f.fired = true
		return walletcash.Reservation{}, false, errors.New("lost cash reservation acknowledgement")
	}
	return v, r, e
}
func (f *cashPurchaseFault) ReserveBefore(ctx context.Context, s walletcash.Scope, key string, source walletcash.Source, amount payment.Money, expiry time.Time) (walletcash.Reservation, bool, error) {
	v, r, e := f.Service.ReserveBefore(ctx, s, key, source, amount, expiry)
	if e == nil && !f.fired && f.stage == "reserve-ack" {
		f.fired = true
		return walletcash.Reservation{}, false, errors.New("lost cash reservation acknowledgement")
	}
	return v, r, e
}
func (f *cashPurchaseFault) Commit(ctx context.Context, s walletcash.Scope, key, id string) (walletcash.Entry, bool, error) {
	v, r, e := f.Service.Commit(ctx, s, key, id)
	if e == nil && !f.fired && (f.stage == "debit-ack" || f.stage == "expired-after-debit") {
		f.fired = true
		return walletcash.Entry{}, false, errors.New("lost cash debit acknowledgement")
	}
	return v, r, e
}
func (f *cashPurchaseFault) CommitBefore(ctx context.Context, s walletcash.Scope, key, id string, expiry time.Time) (walletcash.Entry, bool, error) {
	v, r, e := f.Service.CommitBefore(ctx, s, key, id, expiry)
	if e == nil && !f.fired && (f.stage == "debit-ack" || f.stage == "expired-after-debit") {
		f.fired = true
		return walletcash.Entry{}, false, errors.New("lost cash debit acknowledgement")
	}
	return v, r, e
}

type cashRefundWriteFault struct {
	order.OrderService
	fired bool
}

func (f *cashRefundWriteFault) RecordRefund(scope order.Scope, key, id string, revision int64, reference string, amount order.Money) (order.Order, bool, error) {
	if !f.fired {
		f.fired = true
		return order.Order{}, false, errors.New("lost return completion write")
	}
	return f.OrderService.RecordRefund(scope, key, id, revision, reference, amount)
}
func completeCashOrder(t *testing.T, f *pgPlaceFixture, current order.Order) order.Order {
	t.Helper()
	var err error
	for _, step := range []struct {
		status order.Status
		actor  string
	}{{order.StatusAccepted, "VENDOR"}, {order.StatusPacking, "VENDOR"}, {order.StatusReadyForHandover, "VENDOR"}, {order.StatusAssigned, "PLATFORM"}, {order.StatusPickedUp, "RIDER"}, {order.StatusOutForDelivery, "RIDER"}} {
		current, _, err = f.orders.Transition(orderScope(f.scope), "cash-delivery-step-"+uuid.NewString(), current.ID, current.Revision, step.status, step.actor, "")
		if err != nil {
			t.Fatal(err)
		}
	}
	current, _, err = f.orders.RecordPOD(orderScope(f.scope), "cash-delivery-proof-"+uuid.NewString(), current.ID, current.Revision, order.Proof{PolicyVersion: "synthetic-proof-v1", OTPVerified: true})
	if err != nil {
		t.Fatal(err)
	}
	current, _, err = f.orders.Transition(orderScope(f.scope), "cash-delivery-confirm-"+uuid.NewString(), current.ID, current.Revision, order.StatusCompleted, "CUSTOMER", "")
	if err != nil {
		t.Fatal(err)
	}
	return current
}
func applyCashRefundEvent(t *testing.T, f *pgPlaceFixture, p payment.Payment, reference string, minor int64) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"event": "refund.processed", "payload": map[string]any{"refund": map[string]any{"entity": map[string]any{"id": reference, "payment_id": p.ProviderTransactionReference, "status": "processed", "amount": minor, "currency": p.Amount.Currency, "notes": map[string]string{"planext4u_payment_id": p.ID}}}}})
	if _, _, err := f.payments.HandleProviderWebhook(payment.MethodRazorpay, payment.Sign(f.secret, body), "cash-return-provider-"+uuid.NewString(), body); err != nil {
		t.Fatal(err)
	}
}
