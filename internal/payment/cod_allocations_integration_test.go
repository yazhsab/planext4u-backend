//go:build integration

package payment

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPostgresCODAllocationAuthorityScopeConcurrencyAndRestart(t *testing.T) {
	databaseURL := os.Getenv("COD_ALLOCATIONS_DATABASE_TEST_URL")
	if databaseURL == "" {
		t.Skip("COD_ALLOCATIONS_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `DROP SCHEMA IF EXISTS payment CASCADE`); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"../../migrations/platform/000001_service_roles.up.sql", "../../migrations/platform/000003_transaction_roles.up.sql", "../../migrations/payment/000001_payment.up.sql", "../../migrations/payment/000002_provider_handoff.up.sql", "../../migrations/payment/000003_durable_provider_operations.up.sql", "../../migrations/payment/000004_refund_allocations.up.sql", "../../migrations/payment/000005_cod_allocations.up.sql", "../../migrations/payment/000006_wallet_refund_receipts.up.sql", "../../migrations/payment/000007_outcome_delivery.up.sql"} {
		sql, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("apply %s: %v", path, err)
		}
	}
	now := time.Date(2026, 11, 4, 14, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	service, _ := NewPostgresService(pool, clock, nil, nil)
	scope := Scope{TenantID: uuid.NewString(), Country: "IN", CustomerID: uuid.NewString()}
	payment, _, err := service.Create(scope, "cod-allocation-create-key01", uuid.NewString(), MethodCOD, Money{AmountMinor: 10000, Currency: "INR"})
	if err != nil {
		t.Fatal(err)
	}
	a, b := uuid.NewString(), uuid.NewString()
	specs := []CODAllocationSpec{{ID: a, Amount: Money{AmountMinor: 4000, Currency: "INR"}}, {ID: b, Amount: Money{AmountMinor: 6000, Currency: "INR"}}}
	invalid := append([]CODAllocationSpec(nil), specs...)
	invalid[0].Amount.AmountMinor = 3000
	if err := service.RegisterCODAllocations(ctx, scope, payment.ID, invalid); !errors.Is(err, ErrReconciliation) {
		t.Fatalf("accepted incomplete split: %v", err)
	}
	if err := service.RegisterCODAllocations(ctx, scope, payment.ID, []CODAllocationSpec{specs[0], specs[0]}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("accepted duplicate: %v", err)
	}
	if err := service.RegisterCODAllocations(ctx, scope, payment.ID, specs); err != nil {
		t.Fatal(err)
	}
	if _, err := service.MarkCODCollected(scope, payment.ID); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("legacy whole collection bypassed shipment cash receipts: %v", err)
	}
	if _, err := service.CancelUncaptured(scope, payment.ID); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("legacy whole cancellation bypassed shipment allocation decisions: %v", err)
	}
	if err := service.RegisterCODAllocations(ctx, scope, payment.ID, []CODAllocationSpec{specs[1], specs[0]}); err != nil {
		t.Fatalf("order-independent replay: %v", err)
	}
	changed := append([]CODAllocationSpec(nil), specs...)
	changed[0].Amount.AmountMinor = 5000
	changed[1].Amount.AmountMinor = 5000
	if err := service.RegisterCODAllocations(ctx, scope, payment.ID, changed); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("changed split: %v", err)
	}
	for _, isolated := range []Scope{{TenantID: uuid.NewString(), Country: "IN", CustomerID: scope.CustomerID}, {TenantID: scope.TenantID, Country: "NG", CustomerID: scope.CustomerID}, {TenantID: scope.TenantID, Country: "IN", CustomerID: uuid.NewString()}} {
		if _, err := service.SettleCODAllocation(ctx, isolated, payment.ID, a, specs[0].Amount, true); !errors.Is(err, ErrPaymentNotFound) {
			t.Fatalf("scope escaped: %v", err)
		}
	}
	var wait sync.WaitGroup
	results := make(chan error, 2)
	for range 2 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			_, err := service.SettleCODAllocation(ctx, scope, payment.ID, a, specs[0].Amount, true)
			results <- err
		}()
	}
	wait.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatalf("duplicate collection: %v", err)
		}
	}
	current, err := service.Get(scope, payment.ID)
	if err != nil || current.Status != StatusAuthorisationPending {
		t.Fatalf("one shipment paid whole order: %+v %v", current, err)
	}
	assertCODTotals(t, ctx, pool, payment.ID, 4000, 0)
	if _, err := service.SettleCODAllocation(ctx, scope, payment.ID, a, specs[0].Amount, false); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("collection rewritten cancelled: %v", err)
	}
	if _, err := service.SettleCODAllocation(ctx, scope, payment.ID, b, Money{AmountMinor: 5999, Currency: "INR"}, false); !errors.Is(err, ErrReconciliation) {
		t.Fatalf("wrong immutable amount: %v", err)
	}
	restarted, _ := NewPostgresService(pool, clock, nil, nil)
	if _, err := restarted.SettleCODAllocation(ctx, scope, payment.ID, b, specs[1].Amount, false); err != nil {
		t.Fatal(err)
	}
	final, err := restarted.Get(scope, payment.ID)
	if err != nil || final.Status != StatusCaptured || final.Amount.AmountMinor != 10000 {
		t.Fatalf("final cash authority: %+v %v", final, err)
	}
	assertCODTotals(t, ctx, pool, payment.ID, 4000, 6000)
	if err := restarted.RegisterCODAllocations(ctx, scope, payment.ID, specs); err != nil {
		t.Fatalf("restart registration replay: %v", err)
	}
	if _, err := restarted.SettleCODAllocation(ctx, scope, payment.ID, b, specs[1].Amount, false); err != nil {
		t.Fatalf("restart settle replay: %v", err)
	}
	assertCODTotals(t, ctx, pool, payment.ID, 4000, 6000)

	cancelled, _, err := service.Create(scope, "cod-allocation-cancel-key01", uuid.NewString(), MethodCOD, Money{AmountMinor: 7000, Currency: "INR"})
	if err != nil {
		t.Fatal(err)
	}
	c, d := uuid.NewString(), uuid.NewString()
	cancellation := []CODAllocationSpec{{ID: c, Amount: Money{AmountMinor: 3000, Currency: "INR"}}, {ID: d, Amount: Money{AmountMinor: 4000, Currency: "INR"}}}
	if err := service.RegisterCODAllocations(ctx, scope, cancelled.ID, cancellation); err != nil {
		t.Fatal(err)
	}
	for _, spec := range cancellation {
		if _, err := service.SettleCODAllocation(ctx, scope, cancelled.ID, spec.ID, spec.Amount, false); err != nil {
			t.Fatal(err)
		}
	}
	current, err = service.Get(scope, cancelled.ID)
	if err != nil || current.Status != StatusCancelled {
		t.Fatalf("no cash cancelled order marked paid: %+v %v", current, err)
	}
	assertCODTotals(t, ctx, pool, cancelled.ID, 0, 7000)

	racing, _, err := service.Create(scope, "cod-allocation-race-key001", uuid.NewString(), MethodCOD, Money{AmountMinor: 1500, Currency: "INR"})
	if err != nil {
		t.Fatal(err)
	}
	raceID := uuid.NewString()
	raceAmount := Money{AmountMinor: 1500, Currency: "INR"}
	if err := service.RegisterCODAllocations(ctx, scope, racing.ID, []CODAllocationSpec{{ID: raceID, Amount: raceAmount}}); err != nil {
		t.Fatal(err)
	}
	raceResults := make(chan error, 2)
	for _, collected := range []bool{true, false} {
		wait.Add(1)
		go func(collected bool) {
			defer wait.Done()
			_, err := service.SettleCODAllocation(ctx, scope, racing.ID, raceID, raceAmount, collected)
			raceResults <- err
		}(collected)
	}
	wait.Wait()
	close(raceResults)
	succeeded, conflicted := 0, 0
	for err := range raceResults {
		if err == nil {
			succeeded++
		} else if errors.Is(err, ErrIdempotencyConflict) {
			conflicted++
		} else {
			t.Fatal(err)
		}
	}
	if succeeded != 1 || conflicted != 1 {
		t.Fatalf("collect/cancel race success=%d conflict=%d", succeeded, conflicted)
	}
	rollback, err := os.ReadFile("../../migrations/payment/000005_cod_allocations.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(rollback)); err == nil {
		t.Fatal("rollback discarded COD history")
	}
	_, _ = pool.Exec(ctx, `RESET ROLE`)
}

func assertCODTotals(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id string, wantCollected, wantCancelled int64) {
	t.Helper()
	var collected, cancelled int64
	if err := pool.QueryRow(ctx, `SELECT cod_collected_minor,cod_cancelled_minor FROM payment.payments WHERE id=$1`, id).Scan(&collected, &cancelled); err != nil {
		t.Fatal(err)
	}
	if collected != wantCollected || cancelled != wantCancelled {
		t.Fatalf("COD totals collected=%d cancelled=%d, want %d/%d", collected, cancelled, wantCollected, wantCancelled)
	}
}
