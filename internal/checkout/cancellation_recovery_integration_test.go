//go:build integration

package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/inventory"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

func TestPostgresCustomerCancellationRecoversCrashesAndSignedLateCapture(t *testing.T) {
	dsn := os.Getenv("CHECKOUT_CANCELLATION_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("CHECKOUT_CANCELLATION_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	connection, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	catalogue, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(connection.Conn())
	if err = runner.Up(ctx, catalogue, "all"); err != nil {
		t.Fatal(err)
	}
	connection.Release()
	for _, stage := range []string{"cod", "captured", "stock-ack", "wallet-ack", "source-ack", "late-capture"} {
		t.Run(stage, func(t *testing.T) {
			f := newPGPlaceFixture(t, pool)
			method := payment.MethodRazorpay
			if stage == "cod" {
				method = payment.MethodCOD
			}
			placed, _, err := f.service.Place(ctx, f.scope, f.key, f.quote.ID, method)
			if err != nil {
				t.Fatal(err)
			}
			if method == payment.MethodRazorpay && stage != "late-capture" {
				f.capture(t, placed.Payment)
				if err = f.service.ApplyProviderOutcome(ctx, "cancellation-capture-test", mustRefillPayment(t, f, placed.Payment.ID)); err != nil {
					t.Fatal(err)
				}
			}
			current, err := f.orders.Get(orderScope(f.scope), placed.Order.ID)
			if err != nil {
				t.Fatal(err)
			}
			requested, replay, err := f.orders.Transition(orderScope(f.scope), "customer-cancel-request-001", current.ID, current.Revision, order.StatusCancelRequested, "CUSTOMER", "Changed plans")
			if err != nil || replay {
				t.Fatalf("request %v %v", replay, err)
			}
			intent, found, err := f.orders.ClaimCancellation(ctx)
			if err != nil || !found {
				t.Fatalf("decision not durable %v", err)
			}
			if err = f.orders.FinishCancellation(ctx, intent, true); !errors.Is(err, order.ErrInvalidTransition) {
				t.Fatalf("unfulfilled decision acknowledged %v", err)
			}
			if err = f.orders.FinishCancellation(ctx, intent, false); err != nil {
				t.Fatal(err)
			}
			if stage == "stock-ack" {
				f.service.deps.Inventory = &cancelFaultStock{PostgresService: f.stock}
			}
			if stage == "wallet-ack" {
				f.service.deps.Wallet = &cancelFaultWallet{PostgresService: f.points}
			}
			if stage == "source-ack" {
				f.service.deps.Orders = &cancelFaultOrder{PostgresService: f.orders}
			}
			f.advance(3 * time.Second)
			count, err := f.service.RecoverCancellations(ctx, 10)
			if stage == "stock-ack" || stage == "wallet-ack" || stage == "source-ack" {
				if err == nil {
					t.Fatal("lost acknowledgement not injected")
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if stage == "cod" && count != 1 {
				t.Fatalf("uncollected cash not cancelled %d", count)
			}
			f.advance(10 * time.Minute)
			f.restart(t)
			if _, err = f.service.RecoverCancellations(ctx, 10); err != nil {
				t.Fatal(err)
			}
			actual, err := f.orders.Get(orderScope(f.scope), requested.ID)
			if err != nil || actual.Status != order.StatusCancelled {
				t.Fatalf("source not cancelled %+v %v", actual, err)
			}
			f.assertExactlyOnce(t, ctx, 1, 1, 1, 1, 1000, 10)
			if stage == "cod" {
				if f.provider.refunds.Load() != 0 {
					t.Fatal("cash refund fabricated")
				}
				return
			}
			if stage == "late-capture" {
				f.capture(t, placed.Payment)
				if err = f.service.ApplyProviderOutcome(ctx, "cancelled-late-capture-test", mustRefillPayment(t, f, placed.Payment.ID)); err != nil {
					t.Fatal(err)
				}
			}
			paid := mustRefillPayment(t, f, placed.Payment.ID)
			if paid.Status != payment.StatusRefundSubmitted || f.provider.refunds.Load() != 1 {
				t.Fatalf("unsafe refund %+v calls=%d", paid, f.provider.refunds.Load())
			}
			if err = f.service.ApplyProviderOutcome(ctx, "cancellation-replay-test", paid); err != nil {
				t.Fatal(err)
			}
			if f.provider.refunds.Load() != 1 {
				t.Fatal("refund repeated")
			}
			body, _ := json.Marshal(map[string]any{"event": "refund.processed", "payload": map[string]any{"refund": map[string]any{"entity": map[string]any{"id": paid.ProviderRefundReference, "payment_id": paid.ProviderTransactionReference, "amount": paid.Amount.AmountMinor, "currency": paid.Amount.Currency, "status": "processed"}}}})
			confirmed, _, err := f.payments.HandleProviderWebhook(payment.MethodRazorpay, payment.Sign(f.secret, body), "customer-cancel-refund-"+paid.ID, body)
			if err != nil {
				t.Fatal(err)
			}
			if err = f.service.ApplyProviderOutcome(ctx, "cancellation-settled-test", confirmed); err != nil {
				t.Fatal(err)
			}
			f.advance(10 * time.Minute)
			if _, err = f.service.RecoverCancellations(ctx, 10); err != nil {
				t.Fatal(err)
			}
			result, replayed, err := f.service.FinalizeCancellation(ctx, f.scope, "customer-cancel-final-replay", requested.ID, requested.Revision, "Retry approved cancellation")
			if err != nil || !replayed || result.RefundPending || result.Payment.Status != payment.StatusRefunded {
				t.Fatalf("actual refund not finalized %+v %v", result, err)
			}
			f.assertExactlyOnce(t, ctx, 1, 1, 1, 1, 1000, 10)
		})
	}
}

type cancelFaultStock struct {
	*inventory.PostgresService
	fired bool
}

func (s *cancelFaultStock) Restock(scope inventory.Scope, key, id string, lines []inventory.Line) (inventory.Reservation, bool, error) {
	v, r, e := s.PostgresService.Restock(scope, key, id, lines)
	if !s.fired {
		s.fired = true
		return inventory.Reservation{}, false, errors.New("synthetic stock acknowledgement lost")
	}
	return v, r, e
}

type cancelFaultWallet struct {
	*wallet.PostgresService
	fired bool
}

func (w *cancelFaultWallet) ReverseDebit(scope wallet.Scope, key, id, source string) (wallet.LedgerEntry, bool, error) {
	v, r, e := w.PostgresService.ReverseDebit(scope, key, id, source)
	if !w.fired {
		w.fired = true
		return wallet.LedgerEntry{}, false, errors.New("synthetic wallet acknowledgement lost")
	}
	return v, r, e
}

type cancelFaultOrder struct {
	*order.PostgresService
	fired bool
}

func (o *cancelFaultOrder) Transition(scope order.Scope, key, id string, revision int64, target order.Status, actor, reason string) (order.Order, bool, error) {
	v, r, e := o.PostgresService.Transition(scope, key, id, revision, target, actor, reason)
	if target == order.StatusCancelled && !o.fired {
		o.fired = true
		return order.Order{}, false, errors.New("synthetic source acknowledgement lost")
	}
	return v, r, e
}
