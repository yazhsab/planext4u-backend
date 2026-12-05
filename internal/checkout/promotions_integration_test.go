//go:build integration

package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/franchise"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/inventory"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/promotions"
	"github.com/yazhsab/planext4u-backend/internal/qcommerce"
	"github.com/yazhsab/planext4u-backend/internal/settlementsource"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

type promotionPGFixture struct {
	*pgPlaceFixture
	admin    *promotions.Service
	reader   *promotions.Service
	commerce *pgxpool.Pool
	cash     *walletcash.Service
	campaign string
	terms    promotions.Terms
}

func TestPostgresGovernedPromotionCheckoutFreezesFundingAndRefusesNewCommandsSafely(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "CHECKOUT_PROMOTIONS_DATABASE_TEST_URL")
	rolePool := func(t *testing.T, role string) *pgxpool.Pool {
		t.Helper()
		cfg := root.Config()
		cfg.MaxConns, cfg.MinConns = 1, 0
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
			_, e := c.Exec(ctx, "SET ROLE "+pgx.Identifier{role}.Sanitize())
			return e
		}
		p, e := pgxpool.NewWithConfig(ctx, cfg)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(p.Close)
		return p
	}
	newFixture := func(t *testing.T) *promotionPGFixture {
		t.Helper()
		f := newPGPlaceFixture(t, root)
		installQcommerceFixture(t, ctx, f)
		commerce := rolePool(t, "planext4u_commerce_runtime")
		f.stock, _ = inventory.NewPostgresService(rolePool(t, "planext4u_inventory_runtime"), f.clock)
		f.orders, _ = order.NewPostgresService(rolePool(t, "planext4u_ordering_runtime"), f.clock)
		f.payments, _ = payment.NewPostgresService(rolePool(t, "planext4u_payment_runtime"), f.clock, map[payment.Method][]byte{payment.MethodRazorpay: f.secret}, map[payment.Method]payment.ProviderInitializer{payment.MethodRazorpay: f.provider})
		useRestrictedCatalogPoints(t, ctx, root, f)
		f.store, _ = NewPostgresStore(commerce, f.clock)
		geo, _ := commercialgeo.NewService(commerce, f.clock)
		qcom, _ := qcommerce.NewService(commerce, f.clock)
		f.service.deps.Inventory = f.stock
		f.service.deps.Orders = f.orders
		f.service.deps.Payment = f.payments
		f.service.deps.Geography = geo
		f.service.deps.QCommerce = qcom
		f.service.deps.RequirePointConsent = true
		f.service.store = f.store
		configureGeography(f.store, geo)
		configureQCommerce(f.store, qcom)
		cash, e := walletcash.NewService(rolePool(t, "planext4u_wallet_runtime"), f.payments, f.clock)
		if e != nil {
			t.Fatal(e)
		}
		cash.SetPayerResolver(func(context.Context, walletcash.Scope) (payment.Payer, error) {
			return payment.Payer{Name: "Synthetic promotion customer"}, nil
		})
		f.service.deps.CashWallet = cash
		integrationfixture.FundCash(t, ctx, cash, cashScope(f.scope), 3000, func(p payment.Payment) payment.Payment {
			f.capture(t, p)
			v, e := f.payments.Get(paymentScope(f.scope), p.ID)
			if e != nil {
				t.Fatal(e)
			}
			return v
		})
		admin, _ := promotions.NewService(rolePool(t, "planext4u_admin_runtime"), f.clock)
		reader, _ := promotions.NewService(commerce, f.clock)
		var databaseNow time.Time
		if e = root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&databaseNow); e != nil {
			t.Fatal(e)
		}
		return &promotionPGFixture{pgPlaceFixture: f, admin: admin, reader: reader, commerce: commerce, cash: cash, campaign: uuid.NewString(), terms: promotions.Terms{Code: "GOVERNED10", Title: "Explicit synthetic original discount", Currency: "INR", DiscountBasisPoints: 1000, MaximumDiscountMinor: 3000, StartsAt: databaseNow.Add(-time.Hour), EndsAt: databaseNow.Add(time.Hour)}}
	}
	apply := func(t *testing.T, f *promotionPGFixture, action string, payload any) {
		t.Helper()
		raw, _ := json.Marshal(payload)
		e := f.admin.Apply(ctx, promotions.Authorization{Scope: promotions.Scope{TenantID: f.scope.TenantID, Country: f.scope.Country}, ChangeID: uuid.NewString(), RequestedBy: "synthetic-requester", ApprovedBy: "synthetic-reviewer", Reason: "Explicit independently approved disposable promotion source"}, action, f.campaign, raw, func(ctx context.Context, tx pgx.Tx) error { var n int; return tx.QueryRow(ctx, `SELECT 1`).Scan(&n) })
		if e != nil {
			t.Fatal(action, e)
		}
	}
	row := func(t *testing.T, f *promotionPGFixture) promotions.Campaign {
		t.Helper()
		p, e := f.admin.List(ctx, promotions.Scope{TenantID: f.scope.TenantID, Country: f.scope.Country}, "", 10)
		if e != nil || len(p.Items) != 1 {
			t.Fatal(p, e)
		}
		return p.Items[0]
	}
	publish := func(t *testing.T, f *promotionPGFixture) {
		t.Helper()
		revision := int64(0)
		p, e := f.admin.List(ctx, promotions.Scope{TenantID: f.scope.TenantID, Country: f.scope.Country}, "", 10)
		if e != nil {
			t.Fatal(e)
		}
		if len(p.Items) > 0 {
			revision = p.Items[0].Revision
		}
		apply(t, f, promotions.Upsert, promotions.DraftInput{ExpectedRevision: revision, Terms: f.terms})
		v := row(t, f)
		apply(t, f, promotions.Activate, promotions.PublishInput{ExpectedRevision: v.Revision, ExpectedDraftRevision: v.DraftRevision, DraftFingerprint: v.DraftFingerprint})
		f.service.deps.Promotions = f.reader
		if e := configurePromotions(f.store, f.reader); e != nil {
			t.Fatal(e)
		}
	}
	quote := func(t *testing.T, f *promotionPGFixture) Quote {
		t.Helper()
		q, _, e := f.service.Quote(ctx, f.scope, "promotion-quote-"+uuid.NewString(), QuoteRequest{CartRevision: 1, AddressID: f.quote.Address.ID, DeliverySlot: f.quote.Delivery.ID, PromotionCode: f.terms.Code, WalletPoints: 400, CashWalletMinor: 3000})
		if e != nil {
			t.Fatal(e)
		}
		return q
	}
	restart := func(t *testing.T, f *promotionPGFixture) {
		t.Helper()
		f.store, _ = NewPostgresStore(f.commerce, f.clock)
		s, e := NewPersistentService(f.service.deps, f.service.config, f.store, f.clock)
		if e != nil {
			t.Fatal(e)
		}
		f.service = s
	}
	assertNoCheckoutEffects := func(t *testing.T, f *promotionPGFixture) {
		t.Helper()
		f.assertExactlyOnce(t, ctx, 0, 0, 1, 0, 1000, 10)
		a, e := f.cash.Account(ctx, cashScope(f.scope))
		if e != nil || a.AvailableMinor != 3000 || f.provider.initializations.Load() != 1 {
			t.Fatal("refusal had monetary effects", a, e, f.provider.initializations.Load())
		}
	}
	waitBlocked := func(t *testing.T, blocker int32) {
		t.Helper()
		until := time.Now().Add(5 * time.Second)
		for time.Now().Before(until) {
			var yes bool
			if e := root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity a WHERE a.datname=current_database() AND $1=ANY(pg_blocking_pids(a.pid)))`, blocker).Scan(&yes); e != nil {
				t.Fatal(e)
			}
			if yes {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("actual checkout did not wait on held database authority")
	}
	waitDeadline := func(t *testing.T, deadline time.Time) {
		t.Helper()
		until := time.Now().Add(5 * time.Second)
		for time.Now().Before(until) {
			var n time.Time
			if e := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&n); e != nil {
				t.Fatal(e)
			}
			if !n.Before(deadline.Add(40 * time.Millisecond)) {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("database did not cross original promotion expiry")
	}

	t.Run("legacy off retains original quote and purchased intent without adopting a campaign", func(t *testing.T) {
		f := newFixture(t)
		f.service.config.Promotions = []Promotion{{Code: f.terms.Code, Country: "IN", DiscountBasisPts: 500, StartsAt: f.terms.StartsAt, EndsAt: f.terms.EndsAt}}
		q := quote(t, f)
		if q.PromotionAuthority != nil || q.Discount.AmountMinor != 1000 {
			t.Fatal(q)
		}
		f.service.store = &pgPlaceFaultStore{PostgresStore: f.store, stage: "payment"}
		if _, _, e := f.service.Place(ctx, f.scope, f.key, q.ID, payment.MethodRazorpay); !errors.Is(e, ErrPlacementPending) {
			t.Fatal(e)
		}
		intent, found, e := f.store.loadPlaceIntent(ctx, f.scope, f.key, q.ID+"\x00RAZORPAY")
		if e != nil || !found {
			t.Fatal(found, e)
		}
		pay, found, e := f.payments.FindPaymentByCommand(ctx, paymentScope(f.scope), placeStep(intent, "payment"))
		if e != nil || !found {
			t.Fatal(found, e)
		}
		f.capture(t, pay)
		publish(t, f)
		restart(t, f)
		got, _, e := f.service.Place(ctx, f.scope, f.key, q.ID, payment.MethodRazorpay)
		if e != nil || got.Order.Snapshot.Discount.AmountMinor != 1000 {
			t.Fatal("original legacy purchase repriced by governance", got, e)
		}
		f.service.deps.Promotions = nil
		f.store.promotions = nil
		_, _, e = f.service.Place(ctx, f.scope, "never-adopt-legacy-code-"+uuid.NewString(), q.ID, payment.MethodRazorpay)
		if !errors.Is(e, ErrPlacementCancelled) {
			t.Fatal("feature off reopened legacy discount after publication", e)
		}
	})

	t.Run("mixed actual funding survives pause lost acknowledgement and original unit returns", func(t *testing.T) {
		f := newFixture(t)
		publish(t, f)
		q := quote(t, f)
		if q.Discount.AmountMinor != 2000 || q.Total.AmountMinor != 14600 || q.WalletApplied.AmountMinor != 400 || quoteCash(q) != 3000 || q.PromotionAuthority == nil {
			t.Fatal(q)
		}
		f.service.store = &pgPlaceFaultStore{PostgresStore: f.store, stage: "payment"}
		if _, _, e := f.service.Place(ctx, f.scope, f.key, q.ID, payment.MethodRazorpay); !errors.Is(e, ErrPlacementPending) {
			t.Fatal(e)
		}
		intent, found, e := f.store.loadPlaceIntent(ctx, f.scope, f.key, q.ID+"\x00RAZORPAY")
		if e != nil || !found {
			t.Fatal(found, e)
		}
		pay, found, e := f.payments.FindPaymentByCommand(ctx, paymentScope(f.scope), placeStep(intent, "payment"))
		if e != nil || !found {
			t.Fatal(found, e)
		}
		f.capture(t, pay)
		apply(t, f, promotions.Pause, promotions.PauseInput{ExpectedRevision: row(t, f).Revision})
		restart(t, f)
		placed, _, e := f.service.Place(ctx, f.scope, f.key, q.ID, payment.MethodRazorpay)
		if e != nil || placed.Payment.ID != pay.ID || placed.Order.Snapshot.Discount.AmountMinor != 2000 {
			t.Fatal("accepted purchase changed after pause", placed, e)
		}
		current := completeCashOrder(t, f.pgPlaceFixture, placed.Order)
		adminPool := rolePool(t, "planext4u_admin_runtime")
		readSource := func() error {
			tx, e := adminPool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
			if e != nil {
				return e
			}
			defer tx.Rollback(ctx)
			earned, e := franchise.ValidateEarnedSource(ctx, tx, f.scope.TenantID, "IN", franchise.SourceCatalog, current.ID)
			if e == nil && earned.RevenueMinor != 18000 {
				t.Fatal("deposit or undiscounted gross recognized", earned)
			}
			return e
		}
		if e = readSource(); e != nil {
			t.Fatal("actual discounted source incomplete", e)
		}
		tx, e := adminPool.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		payable, e := settlementsource.LoadSupplierPayable(ctx, tx, settlementsource.Scope{TenantID: f.scope.TenantID, Country: "IN", AccountID: current.Snapshot.Lines[0].VendorID, ApplicationRole: "VENDOR"}, "CATALOG", current.ID)
		tx.Rollback(ctx)
		if e != nil || payable.GrossMinor != 18000 || payable.CommissionMinor != 2000 || payable.NetMinor != 16000 {
			t.Fatal("discounted supplier source", payable, e)
		}
		for i := 0; i < 2; i++ {
			requested, _, e := f.orders.RequestReturn(orderScope(f.scope), "promotion-unit-return-"+uuid.NewString(), current.ID, current.Revision, []order.ReturnLine{{VariantID: current.Snapshot.Lines[0].VariantID, Quantity: 1}}, "Actual original discounted unit received back")
			if e != nil {
				t.Fatal(e)
			}
			result, _, e := f.service.ApproveReturn(ctx, f.scope, "promotion-unit-refund-"+uuid.NewString(), requested.ID, requested.Revision, "Verified exact original unit and tender")
			if e != nil || !result.Pending || result.CashWalletRefund == nil || result.CashWalletRefund.DeltaMinor != 1500 {
				t.Fatal(result, e)
			}
			allocation, e := f.payments.GetRefundAllocation(ctx, paymentScope(f.scope), pay.ID, "return-"+result.Order.Return.ID)
			if e != nil || allocation.Amount.AmountMinor != 7300 {
				t.Fatal("discounted refund repriced", allocation, e)
			}
			paid, _ := f.payments.Get(paymentScope(f.scope), pay.ID)
			applyCashRefundEvent(t, f.pgPlaceFixture, paid, allocation.ProviderRefundReference, allocation.Amount.AmountMinor)
			current, _, e = f.service.FinalizeProviderRefund("promotion-refund-final-"+uuid.NewString(), pay.ID)
			if e != nil {
				t.Fatal(e)
			}
			money, e := f.cash.Account(ctx, cashScope(f.scope))
			points, pe := f.points.Account(walletScope(f.scope))
			if e != nil || pe != nil || money.AvailableMinor != int64((i+1)*1500) || points.Balance != int64(800+i*200) {
				t.Fatal("original tender not conserved", money, points, e, pe)
			}
			if e = readSource(); !errors.Is(e, franchise.ErrIncomplete) {
				t.Fatal("returned source counted without approved retained costs", e)
			}
		}
		if current.Status != order.StatusRefunded || f.provider.initializations.Load() != 2 {
			t.Fatal(current.Status, f.provider.initializations.Load())
		}
	})

	for _, waitKind := range []string{"geography", "final insert"} {
		t.Run("expiry while waiting for "+waitKind+" records an immutable zero effect refusal", func(t *testing.T) {
			f := newFixture(t)
			if e := root.QueryRow(ctx, `SELECT clock_timestamp()+interval '2 seconds'`).Scan(&f.terms.EndsAt); e != nil {
				t.Fatal(e)
			}
			publish(t, f)
			q := quote(t, f)
			held, e := root.Begin(ctx)
			if e != nil {
				t.Fatal(e)
			}
			defer held.Rollback(ctx)
			if waitKind == "geography" {
				_, e = held.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "commercialgeo:"+f.scope.TenantID)
			} else {
				_, e = held.Exec(ctx, `LOCK TABLE commerce.checkout_place_intents IN SHARE MODE`)
			}
			if e != nil {
				t.Fatal(e)
			}
			var blocker int32
			if e = held.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blocker); e != nil {
				t.Fatal(e)
			}
			done := make(chan error, 1)
			go func() { _, _, e := f.service.Place(ctx, f.scope, f.key, q.ID, payment.MethodRazorpay); done <- e }()
			waitBlocked(t, blocker)
			waitDeadline(t, f.terms.EndsAt)
			if e = held.Commit(ctx); e != nil {
				t.Fatal(e)
			}
			if e = <-done; !errors.Is(e, ErrPlacementCancelled) {
				t.Fatal("expired first authorization was not durably refused", e)
			}
			assertNoCheckoutEffects(t, f)
			var wg sync.WaitGroup
			fail := make(chan error, 8)
			for range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, _, e := f.service.Place(ctx, f.scope, f.key, q.ID, payment.MethodRazorpay)
					fail <- e
				}()
			}
			wg.Wait()
			close(fail)
			for e := range fail {
				if !errors.Is(e, ErrPlacementCancelled) {
					t.Fatal(e)
				}
			}
			intent, found, e := f.store.loadPlaceIntent(ctx, f.scope, f.key, q.ID+"\x00RAZORPAY")
			if e != nil || !found || intent.State != "CANCELLED" || intent.Progress != (placeProgress{}) {
				t.Fatal(intent, found, e)
			}
			var count int
			if e = root.QueryRow(ctx, `SELECT count(*) FROM commerce.checkout_place_intents WHERE tenant_id=$1 AND idempotency_key=$2`, f.scope.TenantID, f.key).Scan(&count); e != nil || count != 1 {
				t.Fatal(count, e)
			}
			foreign := f.scope
			foreign.CustomerID = uuid.NewString()
			if _, found, e = f.store.loadPlaceIntent(ctx, foreign, f.key, ""); e != nil || found {
				t.Fatal("foreign refusal leaked", found, e)
			}
			if e = root.QueryRow(ctx, `SELECT clock_timestamp()+interval '1 hour'`).Scan(&f.terms.EndsAt); e != nil {
				t.Fatal(e)
			}
			publish(t, f)
			restart(t, f)
			if _, _, e = f.service.Place(ctx, f.scope, f.key, q.ID, payment.MethodRazorpay); !errors.Is(e, ErrPlacementCancelled) {
				t.Fatal("late original request revived after republish", e)
			}
			if _, _, e = f.service.Place(ctx, f.scope, f.key, q.ID, payment.MethodCOD); !errors.Is(e, ErrIdempotencyConflict) {
				t.Fatal("terminal command terms changed", e)
			}
			assertNoCheckoutEffects(t, f)
		})
	}

	t.Run("pause and revision changes refuse only new exact commands", func(t *testing.T) {
		for _, action := range []string{"pause", "revision"} {
			t.Run(action, func(t *testing.T) {
				f := newFixture(t)
				publish(t, f)
				q := quote(t, f)
				if action == "pause" {
					apply(t, f, promotions.Pause, promotions.PauseInput{ExpectedRevision: row(t, f).Revision})
				} else {
					f.terms.DiscountBasisPoints = 2000
					publish(t, f)
				}
				if _, _, e := f.service.Place(ctx, f.scope, f.key, q.ID, payment.MethodRazorpay); !errors.Is(e, ErrPlacementCancelled) {
					t.Fatal(e)
				}
				restart(t, f)
				if _, replay, e := f.service.Place(ctx, f.scope, f.key, q.ID, payment.MethodRazorpay); !errors.Is(e, ErrPlacementCancelled) || !replay {
					t.Fatal("lost refusal ACK changed outcome", replay, e)
				}
				assertNoCheckoutEffects(t, f)
			})
		}
	})

	t.Run("a delayed original request cannot cross a definite same key refusal", func(t *testing.T) {
		f := newFixture(t)
		publish(t, f)
		q := quote(t, f)
		original, e := f.service.authorizePlaceIntent(ctx, f.scope, f.key, q.ID+"\x00RAZORPAY", q.ID, payment.MethodRazorpay)
		if e != nil {
			t.Fatal(e)
		}
		apply(t, f, promotions.Pause, promotions.PauseInput{ExpectedRevision: row(t, f).Revision})
		if _, _, e = f.service.Place(ctx, f.scope, f.key, q.ID, payment.MethodRazorpay); !errors.Is(e, ErrPlacementCancelled) {
			t.Fatal(e)
		}
		late, replay, e := f.store.createPlaceIntent(ctx, original)
		if e != nil || !replay || late.State != "CANCELLED" {
			t.Fatal("late first request overwrote tombstone", late, replay, e)
		}
		assertNoCheckoutEffects(t, f)
	})
	t.Run("already accepted original authority wins a competing later refusal", func(t *testing.T) {
		f := newFixture(t)
		publish(t, f)
		q := quote(t, f)
		original, e := f.service.authorizePlaceIntent(ctx, f.scope, f.key, q.ID+"\x00RAZORPAY", q.ID, payment.MethodRazorpay)
		if e != nil {
			t.Fatal(e)
		}
		accepted, _, e := f.store.createPlaceIntent(ctx, original)
		if e != nil || accepted.State != "ACTIVE" {
			t.Fatal(accepted, e)
		}
		apply(t, f, promotions.Pause, promotions.PauseInput{ExpectedRevision: row(t, f).Revision})
		retained, replay, e := f.store.rejectPromotionCommand(ctx, original)
		if e != nil || !replay || retained.State != "ACTIVE" || retained.ID != accepted.ID {
			t.Fatal("refusal erased accepted money authority", retained, replay, e)
		}
		placed, _, e := f.service.Place(ctx, f.scope, f.key, q.ID, payment.MethodRazorpay)
		if e != nil || placed.Order.Snapshot.Discount.AmountMinor != 2000 {
			t.Fatal(placed, e)
		}
	})
	t.Run("source grant outage never becomes a terminal no effect receipt", func(t *testing.T) {
		f := newFixture(t)
		publish(t, f)
		q := quote(t, f)
		if _, e := root.Exec(ctx, `REVOKE SELECT ON commerce.promotion_discount_authority FROM planext4u_commerce_runtime`); e != nil {
			t.Fatal(e)
		}
		_, _, e := f.service.Place(ctx, f.scope, f.key, q.ID, payment.MethodRazorpay)
		if _, restore := root.Exec(ctx, `GRANT SELECT ON commerce.promotion_discount_authority TO planext4u_commerce_runtime`); restore != nil {
			t.Fatal(restore)
		}
		if e == nil || errors.Is(e, ErrPlacementCancelled) {
			t.Fatal("outage claimed definite refusal", e)
		}
		if _, found, e := f.store.loadPlaceIntent(ctx, f.scope, f.key, ""); e != nil || found {
			t.Fatal("outage wrote an unverified tombstone", found, e)
		}
		assertNoCheckoutEffects(t, f)
		if _, _, e = f.service.Place(ctx, f.scope, f.key, q.ID, payment.MethodRazorpay); e != nil {
			t.Fatal("same command did not recover after authority restored", e)
		}
	})
	t.Run("unsafe original supplier payable fails before quote or authorization", func(t *testing.T) {
		f := newFixture(t)
		f.terms.DiscountBasisPoints = 9500
		f.terms.MaximumDiscountMinor = 0
		publish(t, f)
		if _, _, e := f.service.Quote(ctx, f.scope, "negative-supplier-promotion-quote", QuoteRequest{CartRevision: 1, AddressID: f.quote.Address.ID, DeliverySlot: f.quote.Delivery.ID, PromotionCode: f.terms.Code}); !errors.Is(e, ErrPromotionInvalid) {
			t.Fatal("discount created unsupported supplier debt", e)
		}
		assertNoCheckoutEffects(t, f)
	})
}
