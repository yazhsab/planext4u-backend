//go:build integration

package food

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/franchise"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	pay "github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/purchasetender"
	"github.com/yazhsab/planext4u-backend/internal/settlementsource"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

func TestPostgresFoodReviewedMixedTenderRecoversAndReturnsExactOriginalMoney(t *testing.T) {
	ctx, pool := integrationfixture.Database(t, "FOOD_CASH_TENDER_DATABASE_TEST_URL")
	seedPostgresFood(t, ctx, pool, time.Now().UTC())
	base := newFoodPlaceFixture(t, pool)
	authority, auth, policy := integrationfixture.SupplierAuthority(t, ctx, pool, base.clock, base.actor.TenantID, base.actor.Subject, foodOwnerOne, "FOOD")
	rate := int64(4000)
	policy.ExpectedRevision, policy.Version, policy.TierRates[0].WalletRedemptionBasisPoints = 1, "supplier-food-rewards-v2", &rate
	auth.ChangeID = uuid.NewString()
	integrationfixture.PublishSupplier(t, ctx, authority, auth, policy)
	// A held owner transaction must reuse its connection for Food readiness and
	// receipt reads. Dependency authorities deliberately have separate pools.
	foodConfig := integrationfixture.RuntimePool(t, ctx, pool, "planext4u_food_runtime").Config()
	foodConfig.MaxConns = 1
	foodPool, err := pgxpool.NewWithConfig(ctx, foodConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(foodPool.Close)
	paymentPool := integrationfixture.RuntimePool(t, ctx, pool, "planext4u_payment_runtime")
	pointsPool := integrationfixture.RuntimePool(t, ctx, pool, "planext4u_wallet_runtime")
	setup := func() (*foodPlaceFixture, *walletcash.Service, walletcash.Scope) {
		t.Helper()
		f := newFoodPlaceFixture(t, pool)
		for _, sql := range []string{`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,$3)`, `INSERT INTO identity.identity_roles(identity_id,role,granted_at) SELECT $1,'CUSTOMER',$3 WHERE $2::uuid IS NOT NULL`} {
			if _, err := pool.Exec(ctx, sql, f.actor.Subject, f.actor.TenantID, f.clock()); err != nil {
				t.Fatal(err)
			}
		}
		f.payments, _ = pay.NewPostgresService(paymentPool, f.clock, map[pay.Method][]byte{pay.MethodRazorpay: f.secret}, map[pay.Method]pay.ProviderInitializer{pay.MethodRazorpay: f.provider})
		f.points, _ = wallet.NewPostgresService(pointsPool, f.clock, wallet.RewardPolicy{}, wallet.Program{})
		f.service, _ = NewPostgresService(foodPool, f.payments, f.points, f.clock)
		f.service.SetPayerResolver(func(context.Context, Actor) (pay.Payer, error) {
			return pay.Payer{Email: "food-cash@example.test"}, nil
		})
		f.service.SetSupplierTermsAuthorizer(authority)
		cash := integrationfixture.CashWallet(t, ctx, pool, f.payments, f.clock)
		scope := walletcash.Scope{TenantID: f.actor.TenantID, Country: "IN", CustomerID: f.actor.Subject}
		integrationfixture.FundCash(t, ctx, cash, scope, 40000, func(v pay.Payment) pay.Payment { return f.capture(t, v) })
		f.service.SetMonetaryWallet(cash)
		return f, cash, scope
	}
	request := func(f *foodPlaceFixture, points, cash int64) CreateOrderRequest {
		t.Helper()
		q, err := f.service.TenderQuote(f.actor, f.cart.ID, purchasetender.QuoteRequest{WalletPoints: points, CashWalletMinor: cash})
		if err != nil {
			t.Fatal("review tender", err)
		}
		return CreateOrderRequest{CartID: f.cart.ID, PaymentMethod: string(q.PaymentMethod), CartRevision: q.SourceRevision, WalletPoints: q.WalletPoints, CashWalletMinor: q.CashWalletApplied.AmountMinor, TenderFingerprint: q.Fingerprint}
	}
	t.Run("review-cap-scope-and-stale-conversion-before-effects", func(t *testing.T) {
		f, _, _ := setup()
		if _, _, err := f.service.CreateOrder(f.actor, f.key, f.request("WALLET")); !errors.Is(err, purchasetender.ErrPointsCap) {
			t.Fatal("omitted fields bypassed point cap", err)
		}
		if _, err := f.service.TenderQuote(f.actor, f.cart.ID, purchasetender.QuoteRequest{WalletPoints: 97}); !errors.Is(err, purchasetender.ErrPointsCap) {
			t.Fatal("point cap rounded up", err)
		}
		other := f.actor
		other.Subject = uuid.NewString()
		if _, err := f.service.TenderQuote(other, f.cart.ID, purchasetender.QuoteRequest{}); !errors.Is(err, ErrForbidden) {
			t.Fatal("another customer quoted owned cart", err)
		}
		r := request(f, 80, 10000)
		if _, err := pool.Exec(ctx, `UPDATE food.policies SET wallet_point_value_minor=101 WHERE tenant_id=$1`, f.actor.TenantID); err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.service.CreateOrder(f.actor, f.key, r); !errors.Is(err, ErrTenderChanged) {
			t.Fatal("changed conversion was charged without review", err)
		}
		var count int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM food.place_intents WHERE customer_identity_id=$1`, f.actor.Subject).Scan(&count); err != nil || count != 0 {
			t.Fatal("review caused durable money authorization", count, err)
		}
		if _, err := pool.Exec(ctx, `UPDATE food.policies SET wallet_point_value_minor=100 WHERE tenant_id=$1`, f.actor.TenantID); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("unpaired-capability-is-bank-only-before-any-points-effects", func(t *testing.T) {
		f, _, _ := setup()
		f.service.SetMonetaryWallet(nil)
		if _, _, err := f.service.CreateOrder(f.actor, f.key, f.request("WALLET")); !errors.Is(err, purchasetender.ErrPointsUnavailable) {
			t.Fatal("disabled reviewed capability accepted uncapped new points", err)
		}
		var count int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM food.place_intents WHERE customer_identity_id=$1`, f.actor.Subject).Scan(&count); err != nil || count != 0 {
			t.Fatal("disabled points capability created authorization", count, err)
		}
		if _, _, err := f.service.CreateOrder(f.actor, f.key, f.request("RAZORPAY")); err != nil {
			t.Fatal("bank-only compatibility was lost", err)
		}
	})
	t.Run("first-points-debit-cannot-cross-held-consent-deadline", func(t *testing.T) {
		f, cash, scope := setup()
		r := request(f, 80, 10000)
		held, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer held.Rollback(ctx)
		var balance int64
		if err = held.QueryRow(ctx, `SELECT balance_points FROM wallet.accounts WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 FOR UPDATE`, scope.TenantID, scope.Country, scope.CustomerID).Scan(&balance); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { _, _, err := f.service.CreateOrder(f.actor, f.key, r); done <- err }()
		deadline := time.Now().Add(5 * time.Second)
		blocked := false
		for time.Now().Before(deadline) {
			if err = pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid() AND wait_event_type='Lock' AND query LIKE '%SELECT balance_points FROM wallet.accounts%')`).Scan(&blocked); err != nil {
				t.Fatal(err)
			}
			if blocked {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if !blocked {
			t.Fatal("reviewed points request never reached held wallet lock")
		}
		f.advance(21 * time.Minute)
		if err = held.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if err = <-done; !errors.Is(err, ErrPlacementPending) {
			t.Fatal("expired first debit was not held", err)
		}
		f.advance(3 * time.Second)
		if n, err := f.service.RecoverPlaceIntents(ctx, 10); err != nil || n != 1 {
			t.Fatal("expired unspent intent did not cancel", n, err)
		}
		var count int
		if err = pool.QueryRow(ctx, `SELECT count(*) FROM wallet.ledger_entries WHERE customer_identity_id=$1 AND entry_type='DEBIT'`, scope.CustomerID).Scan(&count); err != nil || count != 0 {
			t.Fatal("points were first debited after consent", count, err)
		}
		a, err := cash.Account(ctx, scope)
		if err != nil || a.BalanceMinor != 40000 || a.ReservedMinor != 0 {
			t.Fatal("expired points touched monetary funds", a, err)
		}
	})

	t.Run("committed-points-lost-ack-replays-after-expiry-before-cancel", func(t *testing.T) {
		f, cash, scope := setup()
		r := request(f, 80, 10000)
		f.service.wallet = &foodPointsLostACK{PostgresService: f.points}
		if _, _, err := f.service.CreateOrder(f.actor, f.key, r); !errors.Is(err, ErrPlacementPending) {
			t.Fatal("points acknowledgement was not recoverable", err)
		}
		f.advance(21 * time.Minute)
		f.service.wallet = f.points
		if n, err := f.service.RecoverPlaceIntents(ctx, 10); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		points, err := f.points.Account(wallet.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID})
		if err != nil || points.Balance != 1000 {
			t.Fatal("original committed points were not returned", points, err)
		}
		a, err := cash.Account(ctx, scope)
		if err != nil || a.AvailableMinor != 40000 {
			t.Fatal(a, err)
		}
		if _, _, err = f.service.CreateOrder(f.actor, f.key, r); !errors.Is(err, ErrPlacementCancelled) {
			t.Fatal("expired original intent recreated purchase", err)
		}
	})
	for _, stage := range []string{"reserve", "commit", "refund"} {
		t.Run("lost-"+stage+"-acknowledgement", func(t *testing.T) {
			f, cash, scope := setup()
			r := request(f, 80, 10000)
			fault := &foodCashLostACK{MonetaryWallet: cash, stage: stage}
			f.service.SetMonetaryWallet(fault)
			current, _, err := f.service.CreateOrder(f.actor, f.key, r)
			if stage != "refund" {
				if !errors.Is(err, ErrPlacementPending) {
					t.Fatal("lost cash effect not pending", err)
				}
				f.advance(3 * time.Second)
				// New orchestration instance: all progress comes from PostgreSQL.
				f.service, _ = NewPostgresService(foodPool, f.payments, f.points, f.clock)
				f.service.SetSupplierTermsAuthorizer(authority)
				f.service.SetMonetaryWallet(cash)
				f.service.SetPayerResolver(func(context.Context, Actor) (pay.Payer, error) {
					return pay.Payer{Email: "food-cash@example.test"}, nil
				})
				if n, er := f.service.RecoverPlaceIntents(ctx, 100); er != nil || n != 1 {
					t.Fatal("cash restart recovery", n, er)
				}
				current, _, err = f.service.CreateOrder(f.actor, f.key, r)
			}
			if err != nil || current.Tender == nil || current.Tender.ExternalDue.AmountMinor != 9200 || current.Tender.WalletApplied.AmountMinor != 8000 || current.Tender.CashWalletApplied.AmountMinor != 10000 {
				t.Fatal("tender conservation", current, err)
			}
			payment := f.payment(t)
			if payment.Amount.AmountMinor != 9200 {
				t.Fatal("provider was charged gross", payment)
			}
			captured := f.capture(t, payment)
			if err = f.service.ApplyProviderOutcome(ctx, captured); err != nil {
				t.Fatal(err)
			}
			current, err = f.service.Order(f.actor, current.ID)
			if err != nil || current.Status != StatusPendingRestaurant {
				t.Fatal(current, err)
			}
			encoded, _ := json.Marshal(current)
			var public map[string]any
			json.Unmarshal(encoded, &public)
			if _, leaked := public["Supplier"]; leaked {
				t.Fatal("private original supplier authority leaked")
			}
			// An earlier acknowledged partial return must reduce, not increase,
			// the final cancellation's original cash liability.
			if stage == "refund" {
				loaded, er := loadFoodOrder(ctx, pool, current.ID, false)
				if er != nil {
					t.Fatal(er)
				}
				if _, _, er = cash.Refund(ctx, scope, "food-actual-partial-return", loaded.cashProgress.DebitID, walletcash.Source{Kind: "FOOD", ID: current.ID}, pay.Money{AmountMinor: 2500, Currency: "INR"}); er != nil {
					t.Fatal(er)
				}
			}
			vendor := Actor{TenantID: f.actor.TenantID, Country: "IN", Subject: foodOwnerOne, Roles: []string{"RESTAURANT_VENDOR"}}
			current, _, err = f.service.RestaurantTransition(vendor, "cash-food-reject-"+uuid.NewString(), current.ID, current.Revision, RestaurantTransitionRequest{Status: StatusRejected, Reason: "Synthetic restaurant cancellation"})
			if err != nil {
				t.Fatal(err)
			}
			f.service.SetMonetaryWallet(fault)
			for range 3 {
				_, _ = f.service.RecoverCompensations(ctx, 100)
				f.advance(10 * time.Second)
			}
			payment = f.payment(t)
			if payment.Status != pay.StatusRefundSubmitted || payment.RefundAmount == nil || payment.RefundAmount.AmountMinor != 9200 {
				t.Fatal("external refund changed original remainder", payment)
			}
			refunded := f.settleRefund(t, payment)
			if err = f.service.ApplyProviderOutcome(ctx, refunded); err != nil {
				t.Fatal(err)
			}
			if _, err = f.service.RecoverCompensations(ctx, 100); err != nil {
				t.Fatal(err)
			}
			a, er := cash.Account(ctx, scope)
			if er != nil || a.BalanceMinor != 40000 || a.ReservedMinor != 0 {
				t.Fatal("cash returned more/less than original debit", a, er)
			}
			points, er := f.points.Account(wallet.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID})
			if er != nil || points.Balance != 1000 {
				t.Fatal("points not restored", points, er)
			}
			if f.provider.refunds.Load() != 1 {
				t.Fatal("ambiguous refund repeated", f.provider.refunds.Load())
			}
		})
	}
	t.Run("cash-only-zero-external-is-not-a-provider-refund", func(t *testing.T) {
		f, cash, scope := setup()
		r := request(f, 0, 27200)
		// A zero external receipt is not a request to spend reward points.
		f.service.wallet = nil
		current, _, err := f.service.CreateOrder(f.actor, f.key, r)
		if err != nil || current.Status != StatusPendingRestaurant || f.payment(t).Amount.AmountMinor != 0 {
			t.Fatal(current, err)
		}
		vendor := Actor{TenantID: f.actor.TenantID, Country: "IN", Subject: foodOwnerOne, Roles: []string{"RESTAURANT_VENDOR"}}
		current, _, err = f.service.RestaurantTransition(vendor, "cash-only-reject-"+uuid.NewString(), current.ID, current.Revision, RestaurantTransitionRequest{Status: StatusRejected, Reason: "Synthetic cancellation"})
		if err != nil {
			t.Fatal(err)
		}
		if n, er := f.service.RecoverCompensations(ctx, 100); er != nil || n != 1 {
			t.Fatal("cash-only compensation", n, er)
		}
		current, err = f.service.Order(f.actor, current.ID)
		if err != nil || current.Payment.RefundState != "INTERNAL_TENDER_RETURNED" || f.provider.refunds.Load() != 0 {
			t.Fatal("invented external refund", current, err)
		}
		a, er := cash.Account(ctx, scope)
		if er != nil || a.AvailableMinor != 40000 {
			t.Fatal(a, er)
		}
	})
	for _, cashOnly := range []bool{false, true} {
		name := "mixed-completed-source"
		if cashOnly {
			name = "cash-only-completed-source"
		}
		t.Run(name, func(t *testing.T) {
			f, cash, scope := setup()
			points, cashMinor := int64(80), int64(10000)
			if cashOnly {
				points, cashMinor = 0, 27200
			}
			r := request(f, points, cashMinor)
			current, _, err := f.service.CreateOrder(f.actor, f.key, r)
			if err != nil {
				t.Fatal(err)
			}
			if !cashOnly {
				if err = f.service.ApplyProviderOutcome(ctx, f.capture(t, f.payment(t))); err != nil {
					t.Fatal(err)
				}
				current, err = f.service.Order(f.actor, current.ID)
				if err != nil {
					t.Fatal(err)
				}
			}
			vendor := Actor{TenantID: f.actor.TenantID, Country: "IN", Subject: foodOwnerOne, Roles: []string{"RESTAURANT_VENDOR"}}
			for _, status := range []OrderStatus{StatusAccepted, StatusPreparing, StatusReady} {
				current, _, err = f.service.RestaurantTransition(vendor, "reviewed-food-source-"+string(status), current.ID, current.Revision, RestaurantTransitionRequest{Status: status})
				if err != nil {
					t.Fatal(err)
				}
			}
			dispatch := Actor{TenantID: f.actor.TenantID, Country: "IN", Subject: uuid.NewString(), Roles: []string{"DISPATCH"}}
			for _, status := range []OrderStatus{StatusRiderAssigned, StatusPickedUp, StatusDelivered} {
				current, _, err = f.service.DispatchTransition(dispatch, "reviewed-food-delivery-"+string(status), current.ID, current.Revision, status)
				if err != nil {
					t.Fatal(err)
				}
			}
			validate := func(want bool) {
				t.Helper()
				for _, role := range []string{"planext4u_admin_runtime", "planext4u_fulfillment_runtime"} {
					tx, er := pool.Begin(ctx)
					if er != nil {
						t.Fatal(er)
					}
					if _, er = tx.Exec(ctx, "SET LOCAL ROLE "+role); er != nil {
						t.Fatal(er)
					}
					fact, er := franchise.ValidateEarnedSource(ctx, tx, scope.TenantID, scope.Country, "FOOD", current.ID)
					tx.Rollback(ctx)
					if want && (er != nil || fact.RevenueMinor != 27200) {
						t.Fatal("earned purchase did not conserve original revenue", role, fact, er)
					}
					if !want && !errors.Is(er, franchise.ErrIncomplete) {
						t.Fatal("invalid completed source was hidden or raised a database exception", role, er)
					}
				}
			}
			validate(true)
			entry, proof := integrationfixture.CreditSupplier(t, ctx, pool, settlementsource.Scope{TenantID: scope.TenantID, Country: scope.Country, AccountID: foodOwnerOne, ApplicationRole: "VENDOR"}, "FOOD", current.ID, f.clock())
			if proof.AmountMinor != 21600 || entry.GrossMinor != 24000 || entry.CommissionMinor != 2400 {
				t.Fatal("funding deposit/fee/tax became supplier earnings", entry, proof)
			}
			if _, err = pool.Exec(ctx, `UPDATE food.orders SET total_minor=total_minor+1 WHERE id=$1`, current.ID); err != nil {
				t.Fatal(err)
			}
			validate(false)
			if _, err = pool.Exec(ctx, `UPDATE food.orders SET total_minor=total_minor-1 WHERE id=$1`, current.ID); err != nil {
				t.Fatal(err)
			}
			var original []byte
			if err = pool.QueryRow(ctx, `SELECT authorized_terms FROM food.place_intents WHERE id=$1`, current.ID).Scan(&original); err != nil {
				t.Fatal(err)
			}
			if _, err = pool.Exec(ctx, `UPDATE food.place_intents SET authorized_terms=jsonb_set(authorized_terms,'{Tender,wallet_points}','"malformed"'::jsonb) WHERE id=$1`, current.ID); err != nil {
				t.Fatal(err)
			}
			validate(false)
			if _, err = pool.Exec(ctx, `UPDATE food.place_intents SET authorized_terms=$2 WHERE id=$1`, current.ID, original); err != nil {
				t.Fatal(err)
			}
			validate(true)
			loaded, err := loadFoodOrder(ctx, pool, current.ID, false)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err = cash.Refund(ctx, scope, "source-partial-cash-return", loaded.cashProgress.DebitID, walletcash.Source{Kind: "FOOD", ID: current.ID}, pay.Money{AmountMinor: 1, Currency: "INR"}); err != nil {
				t.Fatal(err)
			}
			validate(false)
			var count int
			if err = pool.QueryRow(ctx, `SELECT count(*) FROM fulfillment.ledger_entries WHERE id=$1 AND net_minor=21600`, entry.ID).Scan(&count); err != nil || count != 1 {
				t.Fatal("source return erased historical payable", count, err)
			}
		})
	}

	t.Run("reviewed-point-rate-revocation-requires-new-consent-without-effects", func(t *testing.T) {
		f, cash, scope := setup()
		r := request(f, 80, 10000)
		policy.ExpectedRevision, policy.Version = 2, "supplier-food-no-points-v3"
		policy.TierRates[0].WalletRedemptionBasisPoints = nil
		auth.ChangeID = uuid.NewString()
		integrationfixture.PublishSupplier(t, ctx, authority, auth, policy)
		if _, _, err := f.service.CreateOrder(f.actor, f.key, r); !errors.Is(err, ErrTenderChanged) || !errors.Is(err, purchasetender.ErrPointsUnavailable) {
			t.Fatal("definitively rejected original review was misclassified as recovery", err)
		}
		var intents, debits int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM food.place_intents WHERE customer_identity_id=$1`, scope.CustomerID).Scan(&intents); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM wallet.ledger_entries WHERE customer_identity_id=$1 AND entry_type='DEBIT'`, scope.CustomerID).Scan(&debits); err != nil {
			t.Fatal(err)
		}
		if intents != 0 || debits != 0 {
			t.Fatal("changed review created durable money authority", intents, debits)
		}
		a, err := cash.Account(ctx, scope)
		if err != nil || a.AvailableMinor != 40000 || a.ReservedMinor != 0 {
			t.Fatal("changed review touched monetary funds", a, err)
		}
	})

}

type foodCashLostACK struct {
	purchasetender.MonetaryWallet
	stage  string
	failed atomic.Bool
}

func (w *foodCashLostACK) ReserveBefore(ctx context.Context, s walletcash.Scope, k string, src walletcash.Source, a pay.Money, e time.Time) (walletcash.Reservation, bool, error) {
	v, r, err := w.MonetaryWallet.ReserveBefore(ctx, s, k, src, a, e)
	if err == nil && w.stage == "reserve" && w.failed.CompareAndSwap(false, true) {
		return walletcash.Reservation{}, false, errors.New("lost cash reserve acknowledgement")
	}
	return v, r, err
}
func (w *foodCashLostACK) CommitBefore(ctx context.Context, s walletcash.Scope, k, id string, e time.Time) (walletcash.Entry, bool, error) {
	v, r, err := w.MonetaryWallet.CommitBefore(ctx, s, k, id, e)
	if err == nil && w.stage == "commit" && w.failed.CompareAndSwap(false, true) {
		return walletcash.Entry{}, false, errors.New("lost cash debit acknowledgement")
	}
	return v, r, err
}
func (w *foodCashLostACK) Refund(ctx context.Context, s walletcash.Scope, k, id string, src walletcash.Source, a pay.Money) (walletcash.Entry, bool, error) {
	v, r, err := w.MonetaryWallet.Refund(ctx, s, k, id, src, a)
	if err == nil && w.stage == "refund" && w.failed.CompareAndSwap(false, true) {
		return walletcash.Entry{}, false, errors.New("lost cash refund acknowledgement")
	}
	return v, r, err
}

type foodPointsLostACK struct {
	*wallet.PostgresService
	failed atomic.Bool
}

func (w *foodPointsLostACK) RedeemBefore(ctx context.Context, s wallet.Scope, key, ref string, points int64, expiry time.Time) (wallet.LedgerEntry, bool, error) {
	v, replayed, err := w.PostgresService.RedeemBefore(ctx, s, key, ref, points, expiry)
	if err == nil && w.failed.CompareAndSwap(false, true) {
		return wallet.LedgerEntry{}, false, errors.New("lost reviewed points acknowledgement")
	}
	return v, replayed, err
}
