//go:build integration

package checkout

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/inventory"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

// This suite requires a dedicated disposable database and applies all migrations.
func TestPostgresVendorRejectionCompensatesDurableCheckoutAfterRestart(t *testing.T) {
	databaseURL := os.Getenv("VENDOR_REJECTION_DATABASE_TEST_URL")
	if databaseURL == "" {
		t.Skip("VENDOR_REJECTION_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, databaseURL)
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
	runner, err := migrations.NewRunner(connection.Conn())
	if err != nil {
		t.Fatal(err)
	}
	if err = runner.Up(ctx, catalogue, "all"); err != nil {
		t.Fatal(err)
	}
	connection.Release()
	now := time.Now().UTC().Truncate(time.Microsecond)
	clock := func() time.Time { return now }
	scope := Scope{TenantID: uuid.NewString(), Country: "IN", CustomerID: uuid.NewString()}
	stock, _ := inventory.NewPostgresService(pool, clock)
	orders, _ := order.NewPostgresService(pool, clock)
	payments, _ := payment.NewPostgresService(pool, clock, nil, nil)
	points, _ := wallet.NewPostgresService(pool, clock, wallet.RewardPolicy{}, wallet.Program{})
	stockScope := inventory.Scope{TenantID: scope.TenantID, Country: scope.Country}
	walletScope := wallet.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}
	payScope := payment.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}
	variant := uuid.NewString()
	if _, err = pool.Exec(ctx, `INSERT INTO inventory.stock (tenant_id,country,variant_id,available_quantity,revision,updated_at) VALUES ($1,'IN',$2,10,1,$3)`, scope.TenantID, variant, now); err != nil {
		t.Fatal(err)
	}
	reserved, _, err := stock.Reserve(stockScope, "vendor-reject-stock-test1", "checkout-test", []inventory.Line{{VariantID: variant, Quantity: 1}}, now.Add(15*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = stock.Commit(stockScope, reserved.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err = points.Credit(walletScope, "vendor-reject-wallet-credit", "FIXTURE", "fixture-balance", 1000, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	debit, _, err := points.Redeem(walletScope, "vendor-reject-wallet-debit", "checkout-test", 100)
	if err != nil {
		t.Fatal(err)
	}
	pay, _, err := payments.CreateWithPayer(ctx, payScope, "vendor-reject-payment-test1", "checkout-test", payment.MethodCOD, payment.Money{AmountMinor: 900, Currency: "INR"}, payment.Payer{})
	if err != nil {
		t.Fatal(err)
	}
	zero := order.Money{Currency: "INR"}
	full := order.Money{Currency: "INR", AmountMinor: 1000}
	snapshot := order.CheckoutSnapshot{CartRevision: 1, Lines: []order.LineSnapshot{{VariantID: variant, ItemID: uuid.NewString(), ItemName: "Fixture product", VariantName: "Standard", Quantity: 1, UnitPrice: full, LineTotal: full, VendorID: uuid.NewString(), VendorTier: "STANDARD", CommercialRuleSource: "PLAN_DEFAULT"}}, Address: order.AddressSnapshot{AddressID: uuid.NewString(), Label: "Home", PostalCode: "600001", Locality: "Chennai"}, Delivery: order.DeliverySnapshot{SlotID: uuid.NewString(), WindowStart: now, WindowEnd: now.Add(time.Hour), Fee: zero}, Subtotal: full, Discount: zero, Tax: zero, Fees: zero, ProductTax: zero, ProductTaxTreatment: "INCLUSIVE", PlatformFee: zero, PlatformFeeTax: zero, DeliveryFee: zero, MarketplaceCommission: zero, WalletRedemptionLimit: full, WalletApplied: order.Money{Currency: "INR", AmountMinor: 100}, Total: order.Money{Currency: "INR", AmountMinor: 900}, PricingPolicyVersion: "pricing-v1", CommercialPolicyVersion: "commercial-v1", ReservationID: reserved.ID, PaymentID: pay.ID, PaymentMethod: "COD"}
	source, _, err := orders.Create(orderScope(scope), "vendor-reject-order-test1", snapshot, false)
	if err != nil {
		t.Fatal(err)
	}
	store, _ := NewPostgresStore(pool, clock)
	if _, _, err = store.SavePlace(scope, "vendor-reject-place-test1", "test-fingerprint", PlaceResult{Order: source, Payment: pay, Reservation: reserved, WalletDebit: &debit}, process{scope: scope, reservationID: reserved.ID, orderID: source.ID, walletDebitID: debit.ID}); err != nil {
		t.Fatal(err)
	}
	fixture := newCheckoutFixture(t, WalletHybrid)
	service := fixture.service
	service.deps.Inventory = stock
	service.deps.Orders = orders
	service.deps.Payment = payments
	service.deps.Wallet = points
	service.store = store
	service.clock = clock
	if _, _, err = service.RejectVendorOrder(ctx, scope, "vendor-reject-command-test1", source.ID, source.Revision, "Vendor cannot fulfill"); err != nil {
		t.Fatal(err)
	}
	// Recreate every durable service before processing the persisted intent.
	service.deps.Inventory, _ = inventory.NewPostgresService(pool, clock)
	service.deps.Orders, _ = order.NewPostgresService(pool, clock)
	service.deps.Payment, _ = payment.NewPostgresService(pool, clock, nil, nil)
	service.deps.Wallet, _ = wallet.NewPostgresService(pool, clock, wallet.RewardPolicy{}, wallet.Program{})
	service.store, _ = NewPostgresStore(pool, clock)
	if count, err := service.ProcessVendorRejections(ctx, 10); err != nil || count != 1 {
		t.Fatalf("durable compensation: count=%d err=%v", count, err)
	}
	if count, err := service.ProcessVendorRejections(ctx, 10); err != nil || count != 0 {
		t.Fatalf("completed compensation repeated: %d %v", count, err)
	}
	available, err := stock.Available(stockScope, variant)
	if err != nil || available != 10 {
		t.Fatalf("stock compensation: %d %v", available, err)
	}
	account, err := points.Account(walletScope)
	if err != nil || account.Balance != 1000 || !wallet.Verify(account) {
		t.Fatalf("wallet compensation: %+v %v", account, err)
	}
	cancelled, err := payments.Get(payScope, pay.ID)
	if err != nil || cancelled.Status != payment.StatusCancelled {
		t.Fatalf("uncaptured payment remained payable: %+v %v", cancelled, err)
	}
}
