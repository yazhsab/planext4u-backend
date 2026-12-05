//go:build integration

package checkout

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
	"github.com/yazhsab/planext4u-backend/internal/commerce"
	"github.com/yazhsab/planext4u-backend/internal/inventory"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

func TestPostgresPlaceIntentRecoversRealDomainCrashWindows(t *testing.T) {
	dsn := os.Getenv("CHECKOUT_INTENT_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("CHECKOUT_INTENT_DATABASE_TEST_URL is not set")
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
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	catalogue, err := migrations.Discover(migrationRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Release()
	runner, err := migrations.NewRunner(connection.Conn())
	if err != nil {
		t.Fatal(err)
	}
	if err = runner.Up(ctx, catalogue, "all"); err != nil {
		t.Fatal(err)
	}
	connection.Release()
	for _, stage := range []string{"stock", "wallet", "payment", "order", "link", "commit", "publish", "receipt", "receipt-ack"} {
		t.Run(stage, func(t *testing.T) {
			f := newPGPlaceFixture(t, pool)
			fault := &pgPlaceFaultStore{PostgresStore: f.store, stage: stage}
			f.service.store = fault
			if stage == "commit" {
				f.service.deps.Inventory = &pgPlaceFaultInventory{PostgresService: f.stock}
			}
			if stage == "publish" {
				f.service.deps.Orders = &pgPlaceFaultOrder{PostgresService: f.orders}
			}
			_, _, err := f.service.Place(ctx, f.scope, f.key, f.quote.ID, payment.MethodCOD)
			if !errors.Is(err, ErrPlacementPending) {
				t.Fatalf("missing simulated failure: %v", err)
			}
			intent, found, err := f.store.loadPlaceIntent(ctx, f.scope, f.key, f.quote.ID+"\x00COD")
			if err != nil || !found {
				t.Fatalf("accepted intent missing: %v %v", found, err)
			}
			// A staged order must remain invisible until the process link exists.
			current, created, err := f.orders.FindByCreationCommand(orderScope(f.scope), placeStep(intent, "order"))
			if err != nil {
				t.Fatal(err)
			}
			if created && current.Status != order.StatusPendingPayment {
				process, linked, err := f.store.Process(current.Snapshot.PaymentID)
				if err != nil || !linked || process.orderID != current.ID {
					t.Fatalf("published without durable link: %+v %v %v", process, linked, err)
				}
				reservation, err := f.stock.Get(inventory.Scope{TenantID: f.scope.TenantID, Country: "IN"}, current.Snapshot.ReservationID)
				if err != nil || reservation.State != inventory.StateCommitted {
					t.Fatalf("published without committed stock: %+v %v", reservation, err)
				}
			}
			// Recreate durable services and make the live cart invalid; recovery
			// must use the authorized quote rather than today's catalog/cart.
			f.cart.setPrice(900000)
			f.service.config.Policies[0].WalletPointValueMinor = 1000
			f.service.config.Policies[0].ProductTaxTreatment = ProductTaxExclusive
			f.restart(t)
			f.advance(3 * time.Second)
			if count, err := f.service.RecoverPlaceIntents(ctx, 10); err != nil || count != 1 {
				t.Fatalf("restart recovery count=%d err=%v", count, err)
			}
			result, replay, err := f.service.Place(ctx, f.scope, f.key, f.quote.ID, payment.MethodCOD)
			if err != nil || !replay || result.Order.Status != order.StatusPlaced || result.Order.Snapshot.Total.AmountMinor != f.quote.Total.AmountMinor {
				t.Fatalf("receipt %+v %v %v", result, replay, err)
			}
			f.assertExactlyOnce(t, ctx, 1, 1, 1, 1, 600, 8)
			if _, _, err = f.service.Place(ctx, f.scope, f.key, f.quote.ID, payment.MethodRazorpay); !errors.Is(err, ErrIdempotencyConflict) {
				t.Fatalf("method replay changed: %v", err)
			}
			other := f.scope
			other.CustomerID = uuid.NewString()
			if _, found, err = f.store.loadPlaceIntent(ctx, other, f.key, intent.Fingerprint); err != nil || found {
				t.Fatalf("cross-subject intent leak %v %v", found, err)
			}
			if count, err := f.service.RecoverPlaceIntents(ctx, 10); err != nil || count != 0 {
				t.Fatalf("completed intent repeated %d %v", count, err)
			}
		})
	}

	t.Run("captured-before-order-recovered-after-quote-expiry", func(t *testing.T) {
		f := newPGPlaceFixture(t, pool)
		f.service.store = &pgPlaceFaultStore{PostgresStore: f.store, stage: "payment"}
		if _, _, err = f.service.Place(ctx, f.scope, f.key, f.quote.ID, payment.MethodRazorpay); !errors.Is(err, ErrPlacementPending) {
			t.Fatal(err)
		}
		intent, _, _ := f.store.loadPlaceIntent(ctx, f.scope, f.key, f.quote.ID+"\x00RAZORPAY")
		pay, found, err := f.payments.FindPaymentByCommand(ctx, paymentScope(f.scope), placeStep(intent, "payment"))
		if err != nil || !found {
			t.Fatalf("durable payment missing %v %v", found, err)
		}
		f.capture(t, pay)
		f.advance(11 * time.Minute) // Quote ended; the original stock hold remains valid.
		f.cart.setPrice(900000)
		f.restart(t)
		if count, err := f.service.RecoverPlaceIntents(ctx, 10); err != nil || count != 1 {
			t.Fatalf("orphan capture recovery %d %v", count, err)
		}
		result, _, err := f.service.Place(ctx, f.scope, f.key, f.quote.ID, payment.MethodRazorpay)
		if err != nil || result.Order.Status != order.StatusPlaced || result.Payment.Status != payment.StatusCaptured {
			t.Fatalf("paid order recovered %+v %v", result, err)
		}
		if f.provider.initializations.Load() != 1 {
			t.Fatal("provider initialized twice")
		}
		f.assertExactlyOnce(t, ctx, 1, 1, 1, 1, 600, 8)
	})
	t.Run("uncaptured-ack-loss-expires-without-provider-call", func(t *testing.T) {
		f := newPGPlaceFixture(t, pool)
		f.service.store = &pgPlaceFaultStore{PostgresStore: f.store, stage: "wallet"}
		if _, _, err = f.service.Place(ctx, f.scope, f.key, f.quote.ID, payment.MethodRazorpay); !errors.Is(err, ErrPlacementPending) {
			t.Fatal(err)
		}
		f.advance(20 * time.Minute)
		f.restart(t)
		if count, err := f.service.RecoverPlaceIntents(ctx, 10); err != nil || count != 1 {
			t.Fatalf("expired uncharged %d %v", count, err)
		}
		if f.provider.initializations.Load() != 0 {
			t.Fatal("provider called after authorization ended")
		}
		f.assertExactlyOnce(t, ctx, 1, 1, 0, 0, 1000, 10)
		if _, _, err = f.service.Place(ctx, f.scope, f.key, f.quote.ID, payment.MethodRazorpay); !errors.Is(err, ErrPlacementCancelled) {
			t.Fatalf("cancelled command restarted %v", err)
		}
	})
	t.Run("capture-with-released-stock-refunds-once", func(t *testing.T) {
		f := newPGPlaceFixture(t, pool)
		f.service.store = &pgPlaceFaultStore{PostgresStore: f.store, stage: "payment"}
		if _, _, err = f.service.Place(ctx, f.scope, f.key, f.quote.ID, payment.MethodRazorpay); !errors.Is(err, ErrPlacementPending) {
			t.Fatal(err)
		}
		intent, _, _ := f.store.loadPlaceIntent(ctx, f.scope, f.key, f.quote.ID+"\x00RAZORPAY")
		pay, _, _ := f.payments.FindPaymentByCommand(ctx, paymentScope(f.scope), placeStep(intent, "payment"))
		f.capture(t, pay)
		reservation, _, _ := f.stock.FindReservationByCommand(ctx, inventory.Scope{TenantID: f.scope.TenantID, Country: "IN"}, placeStep(intent, "stock"))
		if _, err = f.stock.Release(inventory.Scope{TenantID: f.scope.TenantID, Country: "IN"}, reservation.ID); err != nil {
			t.Fatal(err)
		}
		f.advance(20 * time.Minute)
		f.restart(t)
		for range 2 {
			if _, err = f.service.RecoverPlaceIntents(ctx, 10); !errors.Is(err, ErrPlacementPending) {
				t.Fatalf("refund must await actual provider settlement: %v", err)
			}
			f.advance(10 * time.Minute)
		}
		if f.provider.refunds.Load() != 1 {
			t.Fatalf("duplicate refund: %d", f.provider.refunds.Load())
		}
		actual, err := f.payments.Get(paymentScope(f.scope), pay.ID)
		if err != nil || actual.Status != payment.StatusRefundSubmitted {
			t.Fatalf("refund outcome invented %+v %v", actual, err)
		}
		current, found, err := f.orders.FindByCreationCommand(orderScope(f.scope), placeStep(intent, "order"))
		if err != nil || !found || current.Status != order.StatusCancelled {
			t.Fatalf("released stock published %+v %v", current, err)
		}
		if p, found, err := f.store.Process(pay.ID); err != nil || !found || p.orderID != current.ID {
			t.Fatalf("refund process orphaned %+v %v %v", p, found, err)
		}
		f.assertExactlyOnce(t, ctx, 1, 1, 1, 1, 1000, 10)
		body, _ := json.Marshal(map[string]any{"event": "refund.processed", "payload": map[string]any{"refund": map[string]any{"entity": map[string]any{"id": actual.ProviderRefundReference, "payment_id": actual.ProviderTransactionReference, "amount": actual.Amount.AmountMinor, "currency": actual.Amount.Currency, "status": "processed", "notes": map[string]string{"planext4u_payment_id": actual.ID}}}}})
		if _, _, err = f.payments.HandleProviderWebhook(payment.MethodRazorpay, payment.Sign(f.secret, body), "intent-refund-"+actual.ID, body); err != nil {
			t.Fatal(err)
		}
		f.advance(10 * time.Minute)
		if count, err := f.service.RecoverPlaceIntents(ctx, 10); count != 1 || err != nil {
			t.Fatalf("actual settled refund did not close intent: %d %v", count, err)
		}
		if f.provider.refunds.Load() != 1 {
			t.Fatal("settled refund submitted twice")
		}
	})
	t.Run("concurrent-retry-worker-lease", func(t *testing.T) {
		f := newPGPlaceFixture(t, pool)
		f.service.store = &pgPlaceFaultStore{PostgresStore: f.store, stage: "wallet"}
		if _, _, err = f.service.Place(ctx, f.scope, f.key, f.quote.ID, payment.MethodRazorpay); !errors.Is(err, ErrPlacementPending) {
			t.Fatal(err)
		}
		f.restart(t)
		f.advance(3 * time.Second)
		var group sync.WaitGroup
		failures := make(chan error, 8)
		for range 8 {
			group.Add(1)
			go func() {
				defer group.Done()
				_, _, err := f.service.Place(ctx, f.scope, f.key, f.quote.ID, payment.MethodRazorpay)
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
		result, _, err := f.service.Place(ctx, f.scope, f.key, f.quote.ID, payment.MethodRazorpay)
		if err != nil || result.Order.Status != order.StatusPendingPayment {
			t.Fatalf("concurrent receipt %+v %v", result, err)
		}
		if f.provider.initializations.Load() != 1 {
			t.Fatalf("concurrent initialization count=%d", f.provider.initializations.Load())
		}
		f.assertExactlyOnce(t, ctx, 1, 1, 1, 1, 600, 8)
	})
}

type pgPlaceFixture struct {
	scope    Scope
	key      string
	quote    Quote
	store    *PostgresStore
	service  *Service
	stock    *inventory.PostgresService
	payments *payment.PostgresService
	points   *wallet.PostgresService
	orders   *order.PostgresService
	pool     *pgxpool.Pool
	cart     *pgIntentCart
	provider *pgIntentProvider
	secret   []byte
	now      atomic.Int64
}

func newPGPlaceFixture(t *testing.T, pool *pgxpool.Pool) *pgPlaceFixture {
	return newPGPlaceFixtureAt(t, pool, pool, time.Now().UTC(), 400, 10*time.Minute)
}

func newPGPlaceFixtureAt(t *testing.T, owner, pool *pgxpool.Pool, now time.Time, points int64, quoteTTL time.Duration) *pgPlaceFixture {
	t.Helper()
	f := &pgPlaceFixture{scope: Scope{TenantID: uuid.NewString(), Country: "IN", CustomerID: uuid.NewString()}, key: "intent-pg-place-" + uuid.NewString(), pool: pool, provider: &pgIntentProvider{}, secret: []byte("synthetic-checkout-intent-provider-secret-32")}
	f.now.Store(now.UnixNano())
	f.stock, _ = inventory.NewPostgresService(pool, f.clock)
	f.payments, _ = payment.NewPostgresService(pool, f.clock, map[payment.Method][]byte{payment.MethodRazorpay: f.secret}, map[payment.Method]payment.ProviderInitializer{payment.MethodRazorpay: f.provider})
	f.orders, _ = order.NewPostgresService(pool, f.clock)
	f.points, _ = wallet.NewPostgresService(pool, f.clock, wallet.RewardPolicy{}, wallet.Program{})
	f.store, _ = NewPostgresStore(pool, f.clock)
	variant := uuid.NewString()
	line := commerce.CartLine{VariantID: variant, ItemID: uuid.NewString(), VendorID: uuid.NewString(), ItemName: "Crash-recovery fixture", VariantName: "Standard", Quantity: 2, UnitPrice: commerce.Money{AmountMinor: 10000, Currency: "INR"}, LineTotal: commerce.Money{AmountMinor: 20000, Currency: "INR"}, Available: true}
	f.cart = &pgIntentCart{value: commerce.Cart{ID: uuid.NewString(), Revision: 1, Items: []commerce.CartLine{line}, Subtotal: line.LineTotal, Total: line.LineTotal, PricingStatus: "CURRENT"}}
	if _, err := owner.Exec(context.Background(), `INSERT INTO inventory.stock(tenant_id,country,variant_id,available_quantity,revision,updated_at) VALUES($1,'IN',$2,10,1,$3)`, f.scope.TenantID, variant, f.clock()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.points.Credit(walletScope(f.scope), "intent-pg-fixture-credit-01", "FIXTURE", "synthetic-balance", max(1000, points), f.clock().Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	address, _, err := f.store.CreateAddress(f.scope, "intent-pg-fixture-address-01", "address", Address{Label: "Home", Line1: "12 Fixture Road", PostalCode: "600001", Locality: "Chennai", Serviceable: true, Default: true})
	if err != nil {
		t.Fatal(err)
	}
	terms, _ := NewStaticCommercialTermsResolver([]CommercialTermsPolicy{{TenantID: f.scope.TenantID, Country: "IN", Version: "terms-v1", DefaultVendorTier: "STANDARD", DefaultCommissionBasisPoints: 1000, DefaultWalletBasisPoints: 10000}})
	config := Configuration{Slots: []DeliverySlot{{ID: uuid.NewString(), Country: "IN", WindowStart: f.clock().Add(24 * time.Hour), WindowEnd: f.clock().Add(26 * time.Hour), Fee: Money{Currency: "INR"}, Capacity: 10}}, Policies: []PricingPolicy{{Version: "policy-v1", Country: "IN", ProductTaxTreatment: ProductTaxInclusive, WalletMode: WalletHybrid, WalletPointValueMinor: 1, QuoteTTL: quoteTTL, ReservationTTL: 15 * time.Minute}}}
	f.service, err = NewPersistentService(Dependencies{Cart: f.cart, Inventory: f.stock, Orders: f.orders, Wallet: f.points, Payment: f.payments, CommercialTerms: terms}, config, f.store, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	f.quote, _, err = f.service.Quote(context.Background(), f.scope, "intent-pg-quote-fixture-01", QuoteRequest{CartRevision: 1, AddressID: address.ID, DeliverySlot: config.Slots[0].ID, WalletPoints: points})
	if err != nil {
		t.Fatal(err)
	}
	return f
}
func (f *pgPlaceFixture) clock() time.Time        { return time.Unix(0, f.now.Load()).UTC() }
func (f *pgPlaceFixture) advance(d time.Duration) { f.now.Add(int64(d)) }
func (f *pgPlaceFixture) restart(t *testing.T) {
	t.Helper()
	f.stock, _ = inventory.NewPostgresService(f.pool, f.clock)
	f.orders, _ = order.NewPostgresService(f.pool, f.clock)
	f.payments, _ = payment.NewPostgresService(f.pool, f.clock, map[payment.Method][]byte{payment.MethodRazorpay: f.secret}, map[payment.Method]payment.ProviderInitializer{payment.MethodRazorpay: f.provider})
	f.points, _ = wallet.NewPostgresService(f.pool, f.clock, wallet.RewardPolicy{}, wallet.Program{})
	f.store, _ = NewPostgresStore(f.pool, f.clock)
	f.service.deps.Inventory = f.stock
	f.service.deps.Orders = f.orders
	f.service.deps.Payment = f.payments
	f.service.deps.Wallet = f.points
	f.service.store = f.store
}
func (f *pgPlaceFixture) capture(t *testing.T, pay payment.Payment) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"event": "payment.captured", "payload": map[string]any{"payment": map[string]any{"entity": map[string]any{"id": "pay_intent_" + pay.ID, "order_id": pay.ProviderReference, "amount": pay.Amount.AmountMinor, "currency": pay.Amount.Currency, "status": "captured", "notes": map[string]any{"planext4u_payment_id": pay.ID}}}}})
	if _, _, err := f.payments.HandleProviderWebhook(payment.MethodRazorpay, payment.Sign(f.secret, body), "intent-capture-"+pay.ID, body); err != nil {
		t.Fatal(err)
	}
}
func (f *pgPlaceFixture) assertExactlyOnce(t *testing.T, ctx context.Context, reservations, debits, payments, orders int, balance int64, stock int) {
	t.Helper()
	for table, want := range map[string]int{"inventory.reservations": reservations, "payment.payments": payments, "ordering.orders": orders} {
		var count int
		if err := f.pool.QueryRow(ctx, fmt.Sprintf("SELECT count(*) FROM %s WHERE tenant_id=$1", table), f.scope.TenantID).Scan(&count); err != nil || count != want {
			t.Fatalf("%s rows=%d expected=%d err=%v", table, count, want, err)
		}
	}
	var count int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM wallet.ledger_entries WHERE tenant_id=$1 AND entry_type='DEBIT'`, f.scope.TenantID).Scan(&count); err != nil || count != debits {
		t.Fatalf("debits=%d %v", count, err)
	}
	account, err := f.points.Account(walletScope(f.scope))
	if err != nil || account.Balance != balance || !wallet.Verify(account) {
		t.Fatalf("wallet %+v %v", account, err)
	}
	available, err := f.stock.Available(inventory.Scope{TenantID: f.scope.TenantID, Country: "IN"}, f.quote.Items[0].VariantID)
	if err != nil || available != stock {
		t.Fatalf("available=%d %v", available, err)
	}
}
func paymentScope(scope Scope) payment.Scope {
	return payment.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}
}

type pgIntentCart struct {
	mu    sync.Mutex
	value commerce.Cart
}

func (c *pgIntentCart) Get(commerce.Scope) (commerce.Cart, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v := c.value
	v.Items = append([]commerce.CartLine(nil), v.Items...)
	return v, nil
}
func (c *pgIntentCart) Price(_ context.Context, s commerce.Scope, revision int64) (commerce.Cart, error) {
	v, _ := c.Get(s)
	if v.Revision != revision {
		return commerce.Cart{}, commerce.ErrRevisionConflict
	}
	return v, nil
}
func (c *pgIntentCart) Change(context.Context, commerce.Scope, string, int64, string, int) (commerce.Cart, bool, error) {
	return commerce.Cart{}, false, commerce.ErrInvalidRequest
}
func (c *pgIntentCart) setPrice(amount int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.value.Items[0].UnitPrice.AmountMinor = amount
	c.value.Items[0].LineTotal.AmountMinor = amount * 2
	c.value.Subtotal.AmountMinor = amount * 2
}

type pgIntentProvider struct{ initializations, refunds atomic.Int64 }

func (p *pgIntentProvider) Initialize(ctx context.Context, v payment.ProviderInitialization) (payment.ProviderSession, error) {
	p.initializations.Add(1)
	return checkoutPaymentProvider{}.Initialize(ctx, v)
}
func (p *pgIntentProvider) Refund(ctx context.Context, v payment.ProviderRefundRequest) (payment.ProviderRefundSubmission, error) {
	p.refunds.Add(1)
	reference := v.AllocationID
	if reference == "" {
		reference = v.PaymentID
	}
	return payment.ProviderRefundSubmission{ProviderRefundReference: "refund-provider-" + reference, Status: payment.StatusRefundSubmitted}, nil
}

type pgPlaceFaultStore struct {
	*PostgresStore
	stage  string
	failed bool
}

func (s *pgPlaceFaultStore) savePlaceProgress(ctx context.Context, v placeIntent) error {
	stage := ""
	switch {
	case v.Progress.OrderID != "":
		stage = "order"
	case v.Progress.PaymentID != "":
		stage = "payment"
	case v.Progress.WalletDebitID != "":
		stage = "wallet"
	case v.Progress.ReservationID != "":
		stage = "stock"
	}
	if !s.failed && stage == s.stage {
		s.failed = true
		return errors.New("simulated process crash before progress ACK")
	}
	return s.PostgresStore.savePlaceProgress(ctx, v)
}
func (s *pgPlaceFaultStore) linkPlaceProcess(ctx context.Context, v placeIntent, p process) error {
	if !s.failed && s.stage == "link" {
		s.failed = true
		return errors.New("simulated process crash before link")
	}
	return s.PostgresStore.linkPlaceProcess(ctx, v, p)
}
func (s *pgPlaceFaultStore) SavePlace(scope Scope, key, fp string, v PlaceResult, p process) (PlaceResult, bool, error) {
	if !s.failed && s.stage == "receipt" {
		s.failed = true
		return PlaceResult{}, false, errors.New("simulated process crash before receipt")
	}
	result, replay, err := s.PostgresStore.SavePlace(scope, key, fp, v, p)
	if !s.failed && s.stage == "receipt-ack" && err == nil {
		s.failed = true
		return PlaceResult{}, false, errors.New("simulated lost committed receipt ACK")
	}
	return result, replay, err
}

type pgPlaceFaultInventory struct {
	*inventory.PostgresService
	failed bool
}

func (s *pgPlaceFaultInventory) Commit(scope inventory.Scope, id string) (inventory.Reservation, error) {
	v, err := s.PostgresService.Commit(scope, id)
	if !s.failed && err == nil {
		s.failed = true
		return inventory.Reservation{}, errors.New("lost stock commit ACK")
	}
	return v, err
}

type pgPlaceFaultOrder struct {
	*order.PostgresService
	failed bool
}

func (s *pgPlaceFaultOrder) Transition(scope order.Scope, key, id string, revision int64, status order.Status, actor, note string) (order.Order, bool, error) {
	v, replay, err := s.PostgresService.Transition(scope, key, id, revision, status, actor, note)
	if !s.failed && status == order.StatusPlaced && err == nil {
		s.failed = true
		return order.Order{}, false, errors.New("lost order publication ACK")
	}
	return v, replay, err
}
