//go:build integration

package franchise

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

type cashSourceProvider struct{}

func (cashSourceProvider) Initialize(_ context.Context, v payment.ProviderInitialization) (payment.ProviderSession, error) {
	ref := "order_" + strings.ReplaceAll(v.PaymentID, "-", "")
	return payment.ProviderSession{ProviderReference: ref, ClientHandoff: payment.ClientHandoff{Type: "RAZORPAY_CHECKOUT", PublicKey: "rzp_test_cash_source", ProviderOrderID: ref}}, nil
}
func (cashSourceProvider) Refund(context.Context, payment.ProviderRefundRequest) (payment.ProviderRefundSubmission, error) {
	return payment.ProviderRefundSubmission{}, errors.New("no generic cash funding refund is authorized")
}

func TestPostgresFranchiseCashTenderRecognizesSpendOnlyAndHoldsRefundDebt(t *testing.T) {
	f := newRevenueFixture(t)
	f.network()
	clock := func() time.Time { return f.completed.Add(-time.Hour) }
	secret := []byte(strings.Repeat("synthetic-cash-source-provider", 2))
	payments, err := payment.NewPostgresService(f.pool, clock, map[payment.Method][]byte{payment.MethodRazorpay: secret}, map[payment.Method]payment.ProviderInitializer{payment.MethodRazorpay: cashSourceProvider{}})
	if err != nil {
		t.Fatal(err)
	}
	config, err := pgxpool.ParseConfig(os.Getenv("FRANCHISE_REVENUE_DATABASE_TEST_URL"))
	if err != nil {
		t.Fatal(err)
	}
	config.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, `SET ROLE planext4u_wallet_runtime`)
		return err
	}
	cashPool, err := pgxpool.NewWithConfig(f.ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer cashPool.Close()
	cash, err := walletcash.NewService(cashPool, payments, clock)
	if err != nil {
		t.Fatal(err)
	}
	cash.SetPayerResolver(func(context.Context, walletcash.Scope) (payment.Payer, error) {
		return payment.Payer{Name: "Synthetic customer"}, nil
	})
	scope := walletcash.Scope{TenantID: f.a.TenantID, Country: "IN", CustomerID: f.customer}
	payScope := payment.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}
	topup, _, err := cash.CreateTopup(f.ctx, scope, "fund-franchise-cash-liability", walletcash.TopupRequest{AmountMinor: 30000, Currency: "INR", PaymentMethod: payment.MethodRazorpay})
	if err != nil || topup.Payment == nil {
		t.Fatal(err)
	}
	event := func(p payment.Payment, status payment.Status, amount int64) payment.Payment {
		body, _ := json.Marshal(payment.ProviderEvent{EventID: "cash-source-event-" + uuid.NewString(), PaymentID: p.ID, ProviderReference: p.ProviderReference, ProviderTransactionReference: "pay_" + strings.ReplaceAll(p.ID, "-", ""), Status: status, AmountMinor: amount, Currency: p.Amount.Currency})
		value, _, err := payments.HandleWebhook(p.Method, payment.Sign(secret, body), body)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	funded := event(*topup.Payment, payment.StatusCaptured, 30000)
	if err = cash.ApplyProviderOutcome(f.ctx, funded); err != nil {
		t.Fatal(err)
	}
	source := walletcash.Source{Kind: "CATALOG", ID: "catalog-revenue-source"}
	r, _, err := cash.Reserve(f.ctx, scope, "reserve-funded-franchise-source", source, payment.Money{AmountMinor: 20000, Currency: "INR"})
	if err != nil {
		t.Fatal(err)
	}
	debit, _, err := cash.Commit(f.ctx, scope, "commit-funded-franchise-source", r.ID)
	if err != nil {
		t.Fatal(err)
	}
	zero, _, err := payments.CreateWithPayer(f.ctx, payScope, "zero-external-franchise-source", source.ID, payment.MethodWallet, payment.Money{Currency: "INR"}, payment.Payer{})
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	f.catalog(id, zero.ID, 0, 0)
	// Checkout's full snapshot/unit allocations are covered by the separate
	// catalog cash integration gate. This fixture exercises the independent
	// owner source, live funding and immutable debit read boundaries.
	tender, _ := json.Marshal(map[string]any{"amount": payment.Money{AmountMinor: 20000, Currency: "INR"}, "debit_id": debit.ID, "allocation_version": "minor-units-v1"})
	f.exec(`UPDATE ordering.orders SET checkout_snapshot=jsonb_set(jsonb_set(checkout_snapshot,'{payment_method}','"WALLET"'),'{cash_tender}',$2::jsonb) WHERE id=$1`, id, tender)
	f.apply(RecordProfit, id, ProfitRecord{SourceKind: SourceCatalog, SourceID: id, MicroCenterID: f.micro, EvidenceReference: "original-cash-purchase-authority"})
	period := Period{StartsAt: f.completed.Add(-time.Minute), EndsAt: f.completed.Add(time.Minute), PolicyVersion: financial.Version}
	f.apply(PostDistribution, uuid.NewString(), period)
	view, err := f.service.Workspace(f.ctx, f.a.TenantID, "IN")
	if err != nil || len(view.Statements) != 1 || view.Statements[0].SourceCount != 1 || view.Statements[0].NetProfitMinor != 20000 || view.Statements[0].RequiresReconciliation {
		t.Fatal("cash deposit counted as earned revenue or spend was omitted", view, err)
	}
	// A customer's equal-valued sibling debit is not this source's authority.
	f.exec(`UPDATE ordering.orders SET checkout_snapshot=jsonb_set(checkout_snapshot,'{cash_tender,debit_id}',to_jsonb($2::text)) WHERE id=$1`, id, uuid.NewString())
	view, err = f.service.Workspace(f.ctx, f.a.TenantID, "IN")
	if err != nil || !view.Statements[0].RequiresReconciliation {
		t.Fatal("missing cash debit remained payable", view, err)
	}
	f.exec(`UPDATE ordering.orders SET checkout_snapshot=jsonb_set(checkout_snapshot,'{cash_tender,debit_id}',to_jsonb($2::text)) WHERE id=$1`, id, debit.ID)
	if _, err = payments.RequestRefundOnce(f.ctx, payScope, funded.ID, payment.Money{AmountMinor: 15000, Currency: "INR"}, "Unauthorized generic topup refund"); !errors.Is(err, payment.ErrInvalidTransition) {
		t.Fatal("generic funding refund bypassed cash wallet", err)
	}
	f.exec(`UPDATE payment.payments SET status='REFUND_SUBMITTED',refund_amount_minor=15000 WHERE id=$1`, funded.ID)
	view, err = f.service.Workspace(f.ctx, f.a.TenantID, "IN")
	if err != nil || !view.Statements[0].RequiresReconciliation {
		t.Fatal("pending funding refund did not hold cash-funded payout", view, err)
	}
	p, err := payments.Get(payScope, funded.ID)
	if err != nil {
		t.Fatal(err)
	}
	refunded := event(p, payment.StatusRefunded, 15000)
	if err = cash.ApplyProviderOutcome(f.ctx, refunded); err != nil {
		t.Fatal(err)
	}
	a, err := cash.Account(f.ctx, scope)
	if err != nil || a.DebtMinor != 5000 || a.AvailableMinor != 0 {
		t.Fatal("verified funding reversal lost debt", a, err)
	}
	view, err = f.service.Workspace(f.ctx, f.a.TenantID, "IN")
	if err != nil || !view.Statements[0].RequiresReconciliation {
		t.Fatal("cash debt funded franchise payout", view, err)
	}
	if _, _, err = cash.Refund(f.ctx, scope, "cash-return-after-funding-reversal", debit.ID, source, payment.Money{AmountMinor: 20000, Currency: "INR"}); err != nil {
		t.Fatal(err)
	}
	view, err = f.service.Workspace(f.ctx, f.a.TenantID, "IN")
	if err != nil || !view.Statements[0].RequiresReconciliation {
		t.Fatal("refunded purchase remained earned after debt cleared", view, err)
	}
}
