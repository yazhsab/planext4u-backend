//go:build integration

package payment

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

func TestPostgresPaymentOutcomeDeliverySurvivesLedgerCommitCrashAndNewerEvents(t *testing.T) {
	dsn := os.Getenv("PAYMENT_OUTCOME_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("PAYMENT_OUTCOME_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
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
	catalogue, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrations.NewRunner(conn.Conn())
	if err != nil {
		t.Fatal(err)
	}
	if err = runner.Up(ctx, catalogue, "all"); err != nil {
		t.Fatal(err)
	}
	conn.Release()
	var nanos atomic.Int64
	nanos.Store(time.Now().UTC().UnixNano())
	clock := func() time.Time { return time.Unix(0, nanos.Load()).UTC() }
	secret := []byte("synthetic-outcome-provider-secret-32-bytes")
	provider := &outcomeTestProvider{}
	newService := func() *PostgresService {
		t.Helper()
		service, err := NewPostgresService(pool, clock, map[Method][]byte{MethodRazorpay: secret}, map[Method]ProviderInitializer{MethodRazorpay: provider})
		if err != nil {
			t.Fatal(err)
		}
		return service
	}
	service := newService()
	scope := Scope{TenantID: uuid.NewString(), Country: "IN", CustomerID: uuid.NewString()}
	create := func(method Method, label string) Payment {
		t.Helper()
		v, _, err := service.Create(scope, "outcome-payment-"+label, uuid.NewString(), method, Money{AmountMinor: 10000, Currency: "INR"})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	captureBody := func(v Payment) []byte {
		b, _ := json.Marshal(map[string]any{"event": "payment.captured", "payload": map[string]any{"payment": map[string]any{"entity": map[string]any{"id": "pay_outcome_" + v.ID, "order_id": v.ProviderReference, "status": "captured", "amount": v.Amount.AmountMinor, "currency": v.Amount.Currency, "notes": map[string]string{"planext4u_payment_id": v.ID}}}}})
		return b
	}

	drain := func(handler func(context.Context, string, Payment) error) (int, error) {
		return service.ProcessOutcomes(ctx, 100, handler)
	}
	var count int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM payment.outcome_deliveries WHERE tenant_id=$1`, scope.TenantID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("historical outcomes inferred: %d %v", count, err)
	}
	value := create(MethodRazorpay, "late-atomic-001")
	if _, err = service.CancelUncaptured(scope, value.ID); err != nil {
		t.Fatal(err)
	}
	body := captureBody(value)
	if _, _, err = service.HandleProviderWebhook(MethodRazorpay, "invalid-signature", "outcome-denied-signature", body); !errors.Is(err, ErrSignatureInvalid) {
		t.Fatalf("invalid signature: %v", err)
	}
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM payment.outcome_deliveries WHERE payment_id=$1`, value.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("unverified event queued: %d %v", count, err)
	}
	// An outbox failure must roll back both payment evidence and event receipt.
	_, err = pool.Exec(ctx, `CREATE FUNCTION payment.fail_outcome_test() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic outcome commit failure'; END $$; CREATE TRIGGER fail_outcome_test BEFORE INSERT OR UPDATE ON payment.outcome_deliveries FOR EACH ROW EXECUTE FUNCTION payment.fail_outcome_test()`)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = service.HandleProviderWebhook(MethodRazorpay, Sign(secret, body), "outcome-atomic-late-capture-"+value.ID, body); err == nil {
		t.Fatal("ledger committed without outcome")
	}
	actual, err := service.Get(scope, value.ID)
	if err != nil || actual.Status != StatusCancelled {
		t.Fatalf("failed ledger transaction escaped: %+v %v", actual, err)
	}
	_, err = pool.Exec(ctx, `DROP TRIGGER fail_outcome_test ON payment.outcome_deliveries; DROP FUNCTION payment.fail_outcome_test()`)
	if err != nil {
		t.Fatal(err)
	}
	actual, _, err = service.HandleProviderWebhook(MethodRazorpay, Sign(secret, body), "outcome-atomic-late-capture-"+value.ID, body)
	if err != nil || actual.Status != StatusCaptured {
		t.Fatalf("verified late capture: %+v %v", actual, err)
	}
	// Model death after ledger commit: no caller invokes source orchestration.
	service = newService()
	var deliveredKey string
	if count, err = drain(func(_ context.Context, key string, p Payment) error {
		deliveredKey = key
		if p.scope != scope || p.ID != value.ID || p.Status != StatusCaptured || p.Amount != value.Amount {
			return ErrReconciliation
		}
		return nil
	}); err != nil || count != 1 || deliveredKey != "payment-outcome-"+value.ID+"-1" {
		t.Fatalf("restart lost verified outcome: %d %s %v", count, deliveredKey, err)
	}
	if _, replay, err := service.HandleProviderWebhook(MethodRazorpay, Sign(secret, body), "outcome-atomic-late-capture-"+value.ID, body); err != nil || !replay {
		t.Fatalf("signed replay: %t %v", replay, err)
	}
	if count, err = drain(func(context.Context, string, Payment) error { return errors.New("unexpected duplicate") }); err != nil || count != 0 {
		t.Fatalf("signed replay requeued: %d %v", count, err)
	}
	if _, err = service.ReconcileWithProvider(ctx, scope, value.ID); err != nil {
		t.Fatal(err)
	}
	old, found, err := service.claimOutcome(ctx)
	if err != nil || !found || old.PaymentID != value.ID {
		t.Fatalf("claim reconciled event: %+v %t %v", old, found, err)
	}
	// A genuine provider refund result races the old handler's ACK.
	if _, err = service.RequestRefundOnce(ctx, scope, value.ID, value.Amount, "Appointment cancelled after late capture"); err != nil {
		t.Fatal(err)
	}
	if err = service.finishOutcome(ctx, old, true); err != nil {
		t.Fatal(err)
	}
	var generation, ack int64
	if err = pool.QueryRow(ctx, `SELECT generation,acknowledged_generation FROM payment.outcome_deliveries WHERE payment_id=$1`, value.ID).Scan(&generation, &ack); err != nil || generation != old.Generation+1 || ack != old.Generation {
		t.Fatalf("old ACK consumed new event: gen=%d ack=%d old=%d %v", generation, ack, old.Generation, err)
	}
	stale, found, err := service.claimOutcome(ctx)
	if err != nil || !found {
		t.Fatal(err)
	}
	nanos.Add(int64(3 * time.Minute))
	reclaimed, found, err := service.claimOutcome(ctx)
	if err != nil || !found || reclaimed.Generation != stale.Generation || reclaimed.Token == stale.Token {
		t.Fatalf("abandoned lease not reclaimed: %+v %+v %v", stale, reclaimed, err)
	}
	if err = service.finishOutcome(ctx, stale, true); !errors.Is(err, ErrOutcomePending) {
		t.Fatalf("stale token acknowledged: %v", err)
	}
	if err = service.finishOutcome(ctx, reclaimed, false); err != nil {
		t.Fatal(err)
	}
	nanos.Add(int64(5 * time.Minute))
	service = newService()
	var retryKey string
	if count, err = drain(func(_ context.Context, key string, _ Payment) error {
		retryKey = key
		return errors.New("source unavailable")
	}); !errors.Is(err, ErrOutcomePending) || count != 0 {
		t.Fatalf("handler failure was lost: %d %v", count, err)
	}
	nanos.Add(int64(5 * time.Minute))
	if count, err = drain(func(_ context.Context, key string, p Payment) error {
		if key != retryKey || key != "payment-outcome-"+value.ID+"-"+strconv.FormatInt(reclaimed.Generation, 10) || p.Status != StatusRefundSubmitted {
			return ErrReconciliation
		}
		return nil
	}); err != nil || count != 1 {
		t.Fatalf("source retry identity changed: %d %v", count, err)
	}
	// Native refund completion must enqueue even after the HTTP delivery was ACKed.
	refunded, _ := service.Get(scope, value.ID)
	refundBody, _ := json.Marshal(map[string]any{"event": "refund.processed", "payload": map[string]any{"refund": map[string]any{"entity": map[string]any{"id": refunded.ProviderRefundReference, "payment_id": refunded.ProviderTransactionReference, "status": "processed", "amount": value.Amount.AmountMinor, "currency": value.Amount.Currency, "notes": map[string]string{"planext4u_payment_id": value.ID}}}}})
	if _, _, err = service.HandleProviderWebhook(MethodRazorpay, Sign(secret, refundBody), "outcome-native-refund-complete-"+value.ID, refundBody); err != nil {
		t.Fatal(err)
	}
	if count, err = drain(func(_ context.Context, _ string, p Payment) error {
		if p.Status != StatusRefunded {
			return ErrReconciliation
		}
		return nil
	}); err != nil || count != 1 {
		t.Fatalf("native refund outcome: %d %v", count, err)
	}

	t.Run("actual-wallet-receipt-and-replay", func(t *testing.T) {
		points, err := wallet.NewPostgresService(pool, clock, wallet.RewardPolicy{}, wallet.Program{})
		if err != nil {
			t.Fatal(err)
		}
		if err = service.SetWalletRefundAuthority(points); err != nil {
			t.Fatal(err)
		}
		v := create(MethodWallet, "wallet-proof-001")
		ws := wallet.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}
		if _, _, err = points.Credit(ws, "outcome-wallet-credit-001", "FIXTURE", "synthetic-points", 1000, clock().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		debit, _, err := points.Redeem(ws, "outcome-wallet-debit-001", v.OrderReference, 100)
		if err != nil {
			t.Fatal(err)
		}
		if count, err = drain(func(context.Context, string, Payment) error { return ErrReconciliation }); err != nil || count != 0 {
			t.Fatalf("wallet method selection queued captured assertion: %d %v", count, err)
		}
		if _, err = service.FinalizeWalletRefund(ctx, scope, v.ID, debit.ID, v.Amount); !errors.Is(err, ErrReconciliation) {
			t.Fatalf("wallet intent was evidence: %v", err)
		}
		if _, _, err = points.ReverseDebit(ws, "outcome-wallet-reverse-001", debit.ID, v.OrderReference); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err = service.FinalizeWalletRefund(ctx, scope, v.ID, debit.ID, v.Amount); err != nil {
				t.Fatal(err)
			}
		}
		if count, err = drain(func(_ context.Context, _ string, p Payment) error {
			if p.ID != v.ID || p.Status != StatusRefunded {
				return ErrReconciliation
			}
			return nil
		}); err != nil || count != 1 {
			t.Fatalf("wallet confirmed outcome: %d %v", count, err)
		}
		if err = pool.QueryRow(ctx, `SELECT generation FROM payment.outcome_deliveries WHERE payment_id=$1`, v.ID).Scan(&generation); err != nil || generation != 1 {
			t.Fatalf("wallet replay increments generation: %d %v", generation, err)
		}
	})
	t.Run("cash-allocation-signed-refund", func(t *testing.T) {
		cashSecret := []byte("synthetic-cash-outcome-provider-secret-32")
		if err = service.SetCashRefundProvider(provider, cashSecret); err != nil {
			t.Fatal(err)
		}
		v := create(MethodCOD, "cash-proof-001")
		allocationID := uuid.NewString()
		if err = service.RegisterCODAllocations(ctx, scope, v.ID, []CODAllocationSpec{{ID: allocationID, Amount: v.Amount}}); err != nil {
			t.Fatal(err)
		}
		if _, err = service.SettleCODAllocation(ctx, scope, v.ID, allocationID, v.Amount, true); err != nil {
			t.Fatal(err)
		}
		refund, err := service.RefundAllocationOnce(ctx, scope, v.ID, "outcome-cash-return", v.Amount, "Cash delivery returned")
		if err != nil {
			t.Fatal(err)
		}
		event := ProviderEvent{EventID: "outcome-cash-refund-" + v.ID, PaymentID: v.ID, TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID, AllocationID: "outcome-cash-return", ProviderReference: v.OrderReference, ProviderRefundReference: refund.ProviderRefundReference, Status: StatusRefunded, AmountMinor: v.Amount.AmountMinor, Currency: v.Amount.Currency}
		b, _ := json.Marshal(event)
		if _, _, err = service.HandleWebhook(MethodCOD, Sign(cashSecret, b), b); err != nil {
			t.Fatal(err)
		}
		if count, err = drain(func(_ context.Context, _ string, p Payment) error {
			if p.ID != v.ID || p.Status != StatusRefunded || p.scope != scope {
				return ErrReconciliation
			}
			return nil
		}); err != nil || count != 1 {
			t.Fatalf("cash verified outcome: %d %v", count, err)
		}
		if err = pool.QueryRow(ctx, `SELECT generation,acknowledged_generation FROM payment.outcome_deliveries WHERE payment_id=$1`, v.ID).Scan(&generation, &ack); err != nil || generation != 3 || ack != generation {
			t.Fatalf("cash generation: %d/%d %v", generation, ack, err)
		}
	})
}

type outcomeTestProvider struct{}

func (*outcomeTestProvider) Initialize(_ context.Context, v ProviderInitialization) (ProviderSession, error) {
	ref := "order_outcome_" + v.PaymentID
	return ProviderSession{ProviderReference: ref, ClientHandoff: ClientHandoff{Type: "RAZORPAY_CHECKOUT", PublicKey: "rzp_test_outcome", ProviderOrderID: ref}}, nil
}
func (*outcomeTestProvider) Verify(_ context.Context, v Payment) (ProviderVerification, error) {
	return ProviderVerification{ProviderReference: v.ProviderReference, ProviderTransactionReference: "pay_outcome_" + v.ID, Status: StatusCaptured, Amount: v.Amount}, nil
}
func (*outcomeTestProvider) Refund(_ context.Context, v ProviderRefundRequest) (ProviderRefundSubmission, error) {
	return ProviderRefundSubmission{ProviderRefundReference: "refund_outcome_" + v.PaymentID, Status: StatusRefundSubmitted}, nil
}
