//go:build integration

package payment

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPostgresCashRefundsUseCollectedScopeWithoutWaitingForSibling(t *testing.T) {
	databaseURL := os.Getenv("CASH_REFUND_DATABASE_TEST_URL")
	if databaseURL == "" {
		t.Skip("CASH_REFUND_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `DROP SCHEMA IF EXISTS payment CASCADE`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = pool.Exec(cleanup, `DROP SCHEMA IF EXISTS payment CASCADE`)
	})
	for _, path := range []string{"../../migrations/platform/000001_service_roles.up.sql", "../../migrations/platform/000003_transaction_roles.up.sql", "../../migrations/payment/000001_payment.up.sql", "../../migrations/payment/000002_provider_handoff.up.sql", "../../migrations/payment/000003_durable_provider_operations.up.sql", "../../migrations/payment/000004_refund_allocations.up.sql", "../../migrations/payment/000005_cod_allocations.up.sql", "../../migrations/payment/000006_wallet_refund_receipts.up.sql", "../../migrations/payment/000007_outcome_delivery.up.sql"} {
		migration, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(migration)); err != nil {
			t.Fatalf("apply %s: %v", path, err)
		}
	}
	now := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	service, _ := NewPostgresService(pool, clock, nil, nil)
	scope := Scope{TenantID: uuid.NewString(), Country: "IN", CustomerID: uuid.NewString()}
	value, _, err := service.Create(scope, "cash-refund-mixed-create01", "checkout-cash-refund-001", MethodCOD, Money{AmountMinor: 1000, Currency: "INR"})
	if err != nil {
		t.Fatal(err)
	}
	first, second := uuid.NewString(), uuid.NewString()
	if err := service.RegisterCODAllocations(ctx, scope, value.ID, []CODAllocationSpec{{ID: first, Amount: Money{AmountMinor: 300, Currency: "INR"}}, {ID: second, Amount: Money{AmountMinor: 700, Currency: "INR"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.SettleCODAllocation(ctx, scope, value.ID, first, Money{AmountMinor: 300, Currency: "INR"}, true); err != nil {
		t.Fatal(err)
	}
	value, err = service.Get(scope, value.ID)
	if err != nil || value.Status != StatusAuthorisationPending || value.CODCollectedAmount.AmountMinor != 300 {
		t.Fatalf("uncollected sibling was captured: %+v %v", value, err)
	}
	if _, err := service.RefundAllocationOnce(ctx, scope, value.ID, "return-first-parcel", Money{AmountMinor: 300, Currency: "INR"}, "Actual collected parcel returned"); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("unconfigured cash payout was simulated: %v", err)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM payment.refund_allocations WHERE payment_id=$1`, value.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("missing bridge reserved an unattempted payout: %d %v", count, err)
	}
	provider := &recordingCashRefunder{}
	secret := []byte("postgres-cash-refund-callback-secret-001")
	if err := service.SetCashRefundProvider(provider, secret); err != nil {
		t.Fatal(err)
	}
	allocation, err := service.RefundAllocationOnce(ctx, scope, value.ID, "return-first-parcel", Money{AmountMinor: 300, Currency: "INR"}, "Actual collected parcel returned")
	if err != nil || allocation.Status != StatusRefundSubmitted || provider.calls != 1 || provider.last.TenantID != scope.TenantID || provider.last.Country != scope.Country || provider.last.CustomerID != scope.CustomerID || provider.last.PaymentID != value.ID || provider.last.AllocationID != "return-first-parcel" || provider.last.OrderReference != value.OrderReference {
		t.Fatalf("cash allocation scope: %+v %v", provider.last, err)
	}
	if _, err := service.RefundAllocationOnce(ctx, scope, value.ID, "return-uncollected-sibling", Money{AmountMinor: 700, Currency: "INR"}, "Cannot pay back uncollected cash"); err == nil || provider.calls != 1 {
		t.Fatalf("uncollected cash was disbursed: %v calls=%d", err, provider.calls)
	}
	event := ProviderEvent{EventID: "cash-partial-refund-confirm01", PaymentID: value.ID, TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID, AllocationID: allocation.AllocationID, ProviderReference: value.OrderReference, ProviderRefundReference: allocation.ProviderRefundReference, Status: StatusRefunded, AmountMinor: 300, Currency: "INR"}
	for _, variant := range []string{"tenant", "country", "customer", "allocation", "parent", "receipt", "amount", "collection"} {
		wrong := event
		wrong.EventID = "cash-wrong-" + variant + "-event01"
		switch variant {
		case "tenant":
			wrong.TenantID = uuid.NewString()
		case "country":
			wrong.Country = "NG"
		case "customer":
			wrong.CustomerID = uuid.NewString()
		case "allocation":
			wrong.AllocationID = "another-return-key"
		case "parent":
			wrong.ProviderReference = "another-checkout"
		case "receipt":
			wrong.ProviderRefundReference = "another-payout"
		case "amount":
			wrong.AmountMinor = 1000
		case "collection":
			wrong.Status = StatusCaptured
		}
		body, _ := json.Marshal(wrong)
		if _, _, err := service.HandleWebhook(MethodCOD, Sign(secret, body), body); err == nil {
			t.Fatalf("cash payout callback mismatch accepted: %s", variant)
		}
	}
	body, _ := json.Marshal(event)
	partial, _, err := service.HandleWebhook(MethodCOD, Sign(secret, body), body)
	if err != nil || partial.Status != StatusAuthorisationPending || partial.RefundAmount != nil || partial.CODCollectedAmount.AmountMinor != 300 {
		t.Fatalf("refund made an unrelated parcel terminal: %+v %v", partial, err)
	}
	settled, err := service.GetRefundAllocation(ctx, scope, value.ID, allocation.AllocationID)
	if err != nil || settled.Status != StatusRefunded {
		t.Fatalf("per-parcel refund not settled: %+v %v", settled, err)
	}
	// The remaining parcel is cancelled without collecting its cash. Closing
	// that decision recomputes only the actual cash refund, not original total.
	if _, err := service.SettleCODAllocation(ctx, scope, value.ID, second, Money{AmountMinor: 700, Currency: "INR"}, false); err != nil {
		t.Fatal(err)
	}
	final, err := service.Get(scope, value.ID)
	if err != nil || final.Status != StatusRefunded || final.Amount.AmountMinor != 1000 || final.CODCollectedAmount.AmountMinor != 300 || final.CODCancelledAmount.AmountMinor != 700 || final.RefundAmount == nil || final.RefundAmount.AmountMinor != 300 {
		t.Fatalf("refund included cancelled cash: %+v %v", final, err)
	}
	if replay, err := service.RefundAllocationOnce(ctx, scope, value.ID, allocation.AllocationID, allocation.Amount, "Actual collected parcel returned"); err != nil || replay.Status != StatusRefunded || provider.calls != 1 {
		t.Fatalf("settled cash POST repeated: %+v %v", replay, err)
	}

	legacy, _, err := service.Create(scope, "cash-refund-legacy-create01", "checkout-cash-legacy-001", MethodCOD, Money{AmountMinor: 500, Currency: "INR"})
	if err != nil {
		t.Fatal(err)
	}
	legacy, err = service.MarkCODCollected(scope, legacy.ID)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err = service.Get(scope, legacy.ID)
	if err != nil || legacy.CODCollectedAmount.AmountMinor != 500 {
		t.Fatalf("legacy collection receipt lost: %+v %v", legacy, err)
	}
	legacy, err = service.RequestRefundOnce(ctx, scope, legacy.ID, Money{AmountMinor: 200, Currency: "INR"}, "Inspected legacy goods returned")
	if err != nil || legacy.Status != StatusRefundSubmitted || provider.last.AllocationID != legacyRefundAllocationID(legacy.ID) {
		t.Fatalf("legacy cash bridge: %+v %v", legacy, err)
	}
	legacyEvent := ProviderEvent{EventID: "cash-legacy-refund-confirm01", PaymentID: legacy.ID, TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID, AllocationID: legacyRefundAllocationID(legacy.ID), ProviderReference: legacy.OrderReference, ProviderRefundReference: legacy.ProviderRefundReference, Status: StatusRefunded, AmountMinor: 200, Currency: "INR"}
	body, _ = json.Marshal(legacyEvent)
	legacy, _, err = service.HandleWebhook(MethodCOD, Sign(secret, body), body)
	if err != nil || legacy.Status != StatusRefunded || legacy.RefundAmount.AmountMinor != 200 {
		t.Fatalf("legacy receipt authority: %+v %v", legacy, err)
	}
	// Historical status alone cannot manufacture a collection receipt.
	unknown, _, err := service.Create(scope, "cash-refund-unknown-create1", "checkout-cash-unknown-001", MethodCOD, Money{AmountMinor: 500, Currency: "INR"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE payment.payments SET status='CAPTURED' WHERE id=$1`, unknown.ID); err != nil {
		t.Fatal(err)
	}
	before := provider.calls
	if _, err := service.RequestRefundOnce(ctx, scope, unknown.ID, Money{AmountMinor: 200, Currency: "INR"}, "Missing actual collection evidence"); err == nil || provider.calls != before {
		t.Fatalf("historical collection was guessed: %v", err)
	}
}
