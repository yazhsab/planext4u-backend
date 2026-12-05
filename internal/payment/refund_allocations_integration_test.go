//go:build integration

package payment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

type allocationTestProvider struct {
	mu     sync.Mutex
	calls  int
	refund func(context.Context, ProviderRefundRequest, int) (ProviderRefundSubmission, error)
}

func (p *allocationTestProvider) Initialize(_ context.Context, input ProviderInitialization) (ProviderSession, error) {
	reference := "order_alloc_" + input.PaymentID
	return ProviderSession{ProviderReference: reference, ClientHandoff: ClientHandoff{Type: "RAZORPAY_CHECKOUT", PublicKey: "rzp_test_alloc", ProviderOrderID: reference}}, nil
}
func (p *allocationTestProvider) Refund(ctx context.Context, input ProviderRefundRequest) (ProviderRefundSubmission, error) {
	p.mu.Lock()
	p.calls++
	count := p.calls
	fn := p.refund
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, input, count)
	}
	return ProviderRefundSubmission{Status: StatusRefundSubmitted, ProviderRefundReference: fmt.Sprintf("refund_alloc_%d", count)}, nil
}
func (p *allocationTestProvider) count() int { p.mu.Lock(); defer p.mu.Unlock(); return p.calls }
func (p *allocationTestProvider) configure(fn func(context.Context, ProviderRefundRequest, int) (ProviderRefundSubmission, error)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refund = fn
}

func TestPostgresRefundAllocationsSerialAuthorityAndAmbiguousRecovery(t *testing.T) {
	databaseURL := os.Getenv("REFUND_ALLOCATIONS_DATABASE_TEST_URL")
	if databaseURL == "" {
		t.Skip("REFUND_ALLOCATIONS_DATABASE_TEST_URL is not set")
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
	for _, path := range []string{"../../migrations/platform/000001_service_roles.up.sql", "../../migrations/platform/000003_transaction_roles.up.sql", "../../migrations/payment/000001_payment.up.sql", "../../migrations/payment/000002_provider_handoff.up.sql", "../../migrations/payment/000003_durable_provider_operations.up.sql", "../../migrations/payment/000004_refund_allocations.up.sql", "../../migrations/payment/000005_cod_allocations.up.sql", "../../migrations/payment/000006_wallet_refund_receipts.up.sql", "../../migrations/payment/000007_outcome_delivery.up.sql", "../../migrations/payment/000016_hosted_capture_evidence.up.sql"} {
		migration, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(migration)); err != nil {
			t.Fatalf("apply %s: %v", path, err)
		}
	}
	now := time.Date(2026, 11, 4, 9, 0, 0, 0, time.UTC)
	secret := []byte("allocation-refund-synthetic-webhook-key-001")
	provider := &allocationTestProvider{}
	service, _ := NewPostgresService(pool, func() time.Time { return now }, map[Method][]byte{MethodRazorpay: secret}, map[Method]ProviderInitializer{MethodRazorpay: provider})
	scope := Scope{TenantID: uuid.NewString(), Country: "IN", CustomerID: uuid.NewString()}
	capture := func(label string, amount int64) Payment {
		t.Helper()
		value, _, err := service.CreateWithPayer(ctx, scope, "allocation-create-"+label, "checkout-"+label, MethodRazorpay, Money{AmountMinor: amount, Currency: "INR"}, Payer{Name: "Synthetic customer"})
		if err != nil {
			t.Fatal(err)
		}
		body := razorpayPaymentEvent(t, "payment.captured", value.ID, value.ProviderReference, "pay_alloc_"+value.ID, amount)
		value, _, err = service.HandleProviderWebhook(MethodRazorpay, signRazorpay(secret, body), "allocation-capture-event-"+label, body)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	refundBody := func(value Payment, reference string, amount int64, status Status) []byte {
		t.Helper()
		event := "refund.processed"
		providerStatus := "processed"
		if status == StatusRefundFailed {
			event = "refund.failed"
			providerStatus = "failed"
		}
		body, err := json.Marshal(map[string]any{"event": event, "payload": map[string]any{"refund": map[string]any{"entity": map[string]any{"id": reference, "payment_id": value.ProviderTransactionReference, "status": providerStatus, "amount": amount, "currency": value.Amount.Currency, "notes": map[string]string{"planext4u_payment_id": value.ID}}}}})
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	apply := func(value Payment, reference string, amount int64, status Status, eventID string) error {
		body := refundBody(value, reference, amount, status)
		_, _, err := service.HandleProviderWebhook(MethodRazorpay, signRazorpay(secret, body), eventID, body)
		return err
	}

	value := capture("serial", 1000)
	first, err := service.RefundAllocationOnce(ctx, scope, value.ID, "shipment-one", Money{AmountMinor: 400, Currency: "INR"}, "First merchant rejected")
	if err != nil || first.Status != StatusRefundSubmitted || provider.count() != 1 {
		t.Fatalf("first allocation: %+v %v", first, err)
	}
	if _, err := service.RefundAllocationOnce(ctx, scope, value.ID, "shipment-two", Money{AmountMinor: 600, Currency: "INR"}, "Second merchant rejected"); !errors.Is(err, ErrReconciliation) || provider.count() != 1 {
		t.Fatalf("unresolved intent allowed another POST: %v calls=%d", err, provider.count())
	}
	for _, changed := range []struct {
		amount Money
		reason string
	}{{Money{AmountMinor: 401, Currency: "INR"}, "First merchant rejected"}, {first.Amount, "Changed reason"}} {
		if _, err := service.RefundAllocationOnce(ctx, scope, value.ID, "shipment-one", changed.amount, changed.reason); !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("mutated allocation replay: %v", err)
		}
	}
	wrong := scope
	wrong.CustomerID = uuid.NewString()
	if _, err := service.RefundAllocationOnce(ctx, wrong, value.ID, "shipment-one", first.Amount, "First merchant rejected"); !errors.Is(err, ErrPaymentNotFound) {
		t.Fatalf("cross-customer allocation read: %v", err)
	}
	if _, err := service.RequestRefundOnce(ctx, scope, value.ID, value.Amount, "Legacy full refund"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("legacy refund bypassed allocation reservation: %v", err)
	}
	if err := apply(value, first.ProviderRefundReference, 400, StatusRefunded, "allocation-first-settled01"); err != nil {
		t.Fatal(err)
	}
	partial, err := service.Get(scope, value.ID)
	if err != nil || partial.Status != StatusCaptured || partial.RefundAmount != nil {
		t.Fatalf("partial refund was presented as full: %+v %v", partial, err)
	}
	read, err := service.GetRefundAllocation(ctx, scope, value.ID, "shipment-one")
	if err != nil || read.Status != StatusRefunded || read.Amount != first.Amount || provider.count() != 1 {
		t.Fatalf("read-only settlement lookup: %+v %v", read, err)
	}
	if _, err := service.GetRefundAllocation(ctx, wrong, value.ID, "shipment-one"); !errors.Is(err, ErrPaymentNotFound) {
		t.Fatalf("cross-scope settlement lookup: %v", err)
	}
	second, err := service.RefundAllocationOnce(ctx, scope, value.ID, "shipment-two", Money{AmountMinor: 600, Currency: "INR"}, "Second merchant rejected")
	if err != nil || provider.count() != 2 {
		t.Fatalf("second allocation: %+v %v", second, err)
	}
	if err := apply(value, "unrelated_refund_reference", 600, StatusRefunded, "allocation-wrong-refund01"); !errors.Is(err, ErrReconciliation) {
		t.Fatalf("wrong refund reference settled intent: %v", err)
	}
	if err := apply(value, second.ProviderRefundReference, 601, StatusRefunded, "allocation-wrong-amount01"); !errors.Is(err, ErrReconciliation) {
		t.Fatalf("wrong amount settled intent: %v", err)
	}
	wrongValue := value
	wrongValue.ProviderTransactionReference = "unrelated_provider_payment"
	if err := apply(wrongValue, second.ProviderRefundReference, 600, StatusRefunded, "allocation-wrong-parent01"); !errors.Is(err, ErrReconciliation) {
		t.Fatalf("wrong provider parent settled intent: %v", err)
	}
	if err := apply(value, second.ProviderRefundReference, 600, StatusRefunded, "allocation-second-settled1"); err != nil {
		t.Fatal(err)
	}
	full, err := service.Get(scope, value.ID)
	if err != nil || full.Status != StatusRefunded || full.RefundAmount == nil || *full.RefundAmount != value.Amount {
		t.Fatalf("full settlement: %+v %v", full, err)
	}
	if _, err := service.RefundAllocationOnce(ctx, scope, value.ID, "shipment-over-cap", Money{AmountMinor: 1, Currency: "INR"}, "Cannot exceed original payment"); err == nil || provider.count() != 2 {
		t.Fatalf("payment cap exceeded: %v calls=%d", err, provider.count())
	}
	changedBody := refundBody(value, second.ProviderRefundReference, 599, StatusRefunded)
	if _, _, err := service.HandleProviderWebhook(MethodRazorpay, signRazorpay(secret, changedBody), "allocation-second-settled1", changedBody); !errors.Is(err, ErrProviderEventReuse) {
		t.Fatalf("event digest reuse accepted: %v", err)
	}

	// A timeout leaves one durable unknown result; restarting/retrying never
	// submits it again. Signed authority can settle that exact obligation.
	ambiguous := capture("ambiguous", 1000)
	provider.configure(func(context.Context, ProviderRefundRequest, int) (ProviderRefundSubmission, error) {
		return ProviderRefundSubmission{}, errors.New("synthetic lost provider response")
	})
	pending, err := service.RefundAllocationOnce(ctx, scope, ambiguous.ID, "shipment-timeout", Money{AmountMinor: 400, Currency: "INR"}, "Ambiguous merchant rejection")
	if err == nil || pending.Status != StatusRefundFailed {
		t.Fatalf("ambiguous result not retained: %+v %v", pending, err)
	}
	calls := provider.count()
	restarted, _ := NewPostgresService(pool, func() time.Time { return now }, map[Method][]byte{MethodRazorpay: secret}, map[Method]ProviderInitializer{MethodRazorpay: provider})
	prior, err := restarted.RefundAllocationOnce(ctx, scope, ambiguous.ID, "shipment-timeout", pending.Amount, "Ambiguous merchant rejection")
	if err != nil || prior.ID != pending.ID || provider.count() != calls {
		t.Fatalf("ambiguous POST repeated after restart: %+v %v", prior, err)
	}
	// Payment ID notes alone are insufficient to claim an unrelated refund.
	missingParent := ambiguous
	missingParent.ProviderTransactionReference = ""
	if err := apply(missingParent, "refund_timeout_actual", 400, StatusRefunded, "allocation-missing-parent01"); !errors.Is(err, ErrReconciliation) {
		t.Fatalf("refund lacked parent binding: %v", err)
	}
	if err := apply(ambiguous, "refund_timeout_actual", 400, StatusRefunded, "allocation-timeout-settled1"); err != nil {
		t.Fatal(err)
	}
	settled, err := restarted.RefundAllocationOnce(ctx, scope, ambiguous.ID, "shipment-timeout", pending.Amount, "Ambiguous merchant rejection")
	if err != nil || settled.Status != StatusRefunded || provider.count() != calls {
		t.Fatalf("timeout resolution: %+v %v", settled, err)
	}

	// A signed callback can arrive while the original HTTP call is still in
	// flight. Its terminal outcome must survive the later submission response.
	race := capture("callback-race", 1000)
	provider.configure(func(_ context.Context, _ ProviderRefundRequest, count int) (ProviderRefundSubmission, error) {
		reference := fmt.Sprintf("refund_race_%d", count)
		if err := apply(race, reference, 400, StatusRefunded, "allocation-race-callback01"); err != nil {
			return ProviderRefundSubmission{}, err
		}
		return ProviderRefundSubmission{Status: StatusRefundSubmitted, ProviderRefundReference: reference}, nil
	})
	final, err := service.RefundAllocationOnce(ctx, scope, race.ID, "shipment-race", Money{AmountMinor: 400, Currency: "INR"}, "Callback arrived before HTTP")
	if err != nil || final.Status != StatusRefunded {
		t.Fatalf("HTTP downgraded confirmed refund: %+v %v", final, err)
	}
	failed := capture("failed-callback", 1000)
	provider.configure(func(_ context.Context, _ ProviderRefundRequest, count int) (ProviderRefundSubmission, error) {
		reference := fmt.Sprintf("refund_failed_%d", count)
		if err := apply(failed, reference, 400, StatusRefundFailed, "allocation-failed-callback1"); err != nil {
			return ProviderRefundSubmission{}, err
		}
		return ProviderRefundSubmission{Status: StatusRefundSubmitted, ProviderRefundReference: reference}, nil
	})
	terminal, err := service.RefundAllocationOnce(ctx, scope, failed.ID, "shipment-failed-callback", Money{AmountMinor: 400, Currency: "INR"}, "Failure callback preceded HTTP")
	if err != nil || terminal.Status != StatusRefundFailed {
		t.Fatalf("HTTP downgraded signed failure: %+v %v", terminal, err)
	}

	concurrent := capture("same-key-concurrent", 1000)
	started, resume := make(chan struct{}), make(chan struct{})
	provider.configure(func(_ context.Context, _ ProviderRefundRequest, count int) (ProviderRefundSubmission, error) {
		close(started)
		<-resume
		return ProviderRefundSubmission{Status: StatusRefundSubmitted, ProviderRefundReference: fmt.Sprintf("refund_concurrent_%d", count)}, nil
	})
	type answer struct {
		value RefundAllocation
		err   error
	}
	done := make(chan answer, 1)
	before := provider.count()
	go func() {
		value, err := service.RefundAllocationOnce(ctx, scope, concurrent.ID, "shipment-same-key", Money{AmountMinor: 400, Currency: "INR"}, "Same command while HTTP is pending")
		done <- answer{value, err}
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("provider did not start")
	}
	replay, err := service.RefundAllocationOnce(ctx, scope, concurrent.ID, "shipment-same-key", Money{AmountMinor: 400, Currency: "INR"}, "Same command while HTTP is pending")
	if err != nil || replay.Status != StatusRefundRequested || provider.count() != before+1 {
		t.Fatalf("concurrent replay posted twice: %+v %v", replay, err)
	}
	close(resume)
	completed := <-done
	if completed.err != nil || completed.value.Status != StatusRefundSubmitted || completed.value.ID != replay.ID {
		t.Fatalf("first request completion: %+v %v", completed.value, completed.err)
	}
}
