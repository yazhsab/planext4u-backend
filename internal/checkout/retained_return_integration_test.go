//go:build integration

package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/franchise"
	"github.com/yazhsab/planext4u-backend/internal/franchisepayout"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

func TestPostgresCatalogRetainedReturnsRequireActualReceiptsAndAbsoluteApprovedCosts(t *testing.T) {
	dsn := os.Getenv("CATALOG_RETAINED_RETURN_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("CATALOG_RETAINED_RETURN_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	root := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if root == "" {
		root = "../../migrations"
	}
	all, err := migrations.Discover(root)
	if err != nil {
		t.Fatal(err)
	}
	c, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(c.Conn())
	err = runner.Up(ctx, all, "all")
	c.Release()
	if err != nil {
		t.Fatal(err)
	}
	// Empty paired migrations can be rolled back and reapplied in their owning
	// schemas, restoring the actual consumer grants without CASCADE.
	for _, m := range all {
		if (m.Service == "ordering" && m.Version == 13) || (m.Service == "payment" && m.Version == 14) || (m.Service == "wallet" && m.Version == 11) || (m.Service == "fulfillment" && m.Version == 22) {
			var dependent migrations.Migration
			if m.Service == "payment" && m.Version == 14 {
				for _, candidate := range all {
					if candidate.Service == "payment" && candidate.Version == 18 {
						dependent = candidate
					}
				}
			}
			tx, e := pool.Begin(ctx)
			if e != nil {
				t.Fatal(e)
			}
			// The newer saved-address proof shares the retained scope lock.
			// Remove and restore its own triggers around the original function;
			// CASCADE would silently discard those guards and is never used.
			if dependent.Name != "" {
				if _, e = tx.Exec(ctx, dependent.Down); e != nil {
					tx.Rollback(ctx)
					t.Fatal(e)
				}
			}
			if _, e = tx.Exec(ctx, m.Down); e != nil {
				tx.Rollback(ctx)
				t.Fatal(e)
			}
			if _, e = tx.Exec(ctx, m.Up); e != nil {
				tx.Rollback(ctx)
				t.Fatal(e)
			}
			if dependent.Name != "" {
				if _, e = tx.Exec(ctx, dependent.Up); e != nil {
					tx.Rollback(ctx)
					t.Fatal(e)
				}
				var restored bool
				e = tx.QueryRow(ctx, `SELECT count(*)=4 FROM pg_catalog.pg_trigger WHERE tgname='a_retained_checkout_scope' AND tgrelid IN ('payment.outcome_deliveries'::regclass,'payment.command_records'::regclass,'payment.cod_allocations'::regclass,'payment.wallet_refund_receipts'::regclass) AND tgenabled IN ('O','A') AND tgfoid=to_regprocedure('payment.lock_retained_source_scope()')`).Scan(&restored)
				if e != nil || !restored {
					tx.Rollback(ctx)
					t.Fatal("paired rollback lost current saved-address guards", restored, e)
				}
			}
			if _, e = tx.Exec(ctx, `SET LOCAL ROLE planext4u_admin_runtime`); e != nil {
				tx.Rollback(ctx)
				t.Fatal(e)
			}
			for _, name := range retainedReturnReadViews() {
				if _, e = tx.Exec(ctx, "SELECT 1 FROM "+name+" LIMIT 0"); e != nil {
					tx.Rollback(ctx)
					t.Fatal("down/up reader grant", name, e)
				}
			}
			if e = tx.Rollback(ctx); e != nil {
				t.Fatal(e)
			}
		}
	}
	f := newPGPlaceFixture(t, pool)
	installQcommerceFixture(t, ctx, f)
	config, _ := pgxpool.ParseConfig(dsn)
	config.MaxConns = 1
	config.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, e := c.Exec(ctx, `SET ROLE planext4u_admin_runtime`)
		return e
	}
	admin, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	finance, _ := franchise.NewService(admin, f.clock)
	if err = finance.RetainedReturnsReady(ctx); err != nil {
		t.Fatal(err)
	}
	if err = finance.EnableRetainedReturns(ctx); err != nil {
		t.Fatal(err)
	}
	t.Run("readiness checks actual source grants and writer capability", func(t *testing.T) {
		for _, permission := range []struct{ revoke, grant string }{{`REVOKE SELECT ON payment.retained_refund_receipts FROM planext4u_admin_runtime`, `GRANT SELECT ON payment.retained_refund_receipts TO planext4u_admin_runtime`}, {`REVOKE UPDATE ON fulfillment.franchise_retained_jobs FROM planext4u_admin_runtime`, `GRANT UPDATE ON fulfillment.franchise_retained_jobs TO planext4u_admin_runtime`}} {
			if _, e := pool.Exec(ctx, permission.revoke); e != nil {
				t.Fatal(e)
			}
			e := finance.RetainedReturnsReady(ctx)
			_, restore := pool.Exec(ctx, permission.grant)
			if restore != nil {
				t.Fatal(restore)
			}
			if e == nil {
				t.Fatal("readiness ignored revoked required capability")
			}
		}
		if e := finance.RetainedReturnsReady(ctx); e != nil {
			t.Fatal("restored authority was not ready", e)
		}
	})
	a := franchise.Authorization{TenantID: f.scope.TenantID, Country: "IN", RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Independent retained cost assessment for actual purchased returns"}
	apply := func(action, target string, payload any) franchise.Authorization {
		t.Helper()
		a.ChangeID = uuid.NewString()
		raw, _ := json.Marshal(payload)
		if e := finance.Apply(ctx, a, action, target, raw); e != nil {
			t.Fatalf("%s: %v", action, e)
		}
		return a
	}
	apply(franchise.PublishRules, financial.Version, map[string]string{"version": financial.Version})
	micro, holder := retainedReturnNetwork(t, ctx, pool, f, apply)
	cash, _ := walletcash.NewService(pool, f.payments, f.clock)
	cash.SetPayerResolver(func(context.Context, walletcash.Scope) (payment.Payer, error) {
		return payment.Payer{Name: "Synthetic restricted return test"}, nil
	})
	f.service.deps.CashWallet = cash
	topup, _, err := cash.CreateTopup(ctx, cashScope(f.scope), "retained-return-real-funding", walletcash.TopupRequest{AmountMinor: 8000, Currency: "INR", PaymentMethod: payment.MethodRazorpay})
	if err != nil || topup.Payment == nil {
		t.Fatal(err)
	}
	f.capture(t, *topup.Payment)
	funded, _ := f.payments.Get(paymentScope(f.scope), topup.Payment.ID)
	if err = cash.ApplyProviderOutcome(ctx, funded); err != nil {
		t.Fatal(err)
	}
	quote, _, err := f.service.Quote(ctx, f.scope, "retained-real-reviewed-purchase", QuoteRequest{CartRevision: 1, AddressID: f.quote.Address.ID, DeliverySlot: f.quote.Delivery.ID, WalletPoints: 400, CashWalletMinor: 8000})
	if err != nil {
		t.Fatal(err)
	}
	placed, _, err := f.service.Place(ctx, f.scope, f.key, quote.ID, payment.MethodRazorpay)
	if err != nil {
		t.Fatal(err)
	}
	f.capture(t, placed.Payment)
	paid, _ := f.payments.Get(paymentScope(f.scope), placed.Payment.ID)
	if err = f.service.ApplyProviderOutcome(ctx, "retained-original-capture", paid); err != nil {
		t.Fatal(err)
	}
	current, _ := f.orders.Get(orderScope(f.scope), placed.Order.ID)
	current = completeCashOrder(t, f, current)
	apply(franchise.RecordProfit, current.ID, franchise.ProfitRecord{SourceKind: franchise.SourceCatalog, SourceID: current.ID, MicroCenterID: micro, Costs: franchise.Costs{COGSMinor: 10000, SupplierPayablesMinor: 5000, OperatingExpensesMinor: 1000}, EvidenceReference: "audited-original-absolute-costs"})
	f.advance(time.Second)
	period := franchise.Period{StartsAt: current.UpdatedAt.Add(-time.Minute), EndsAt: f.clock(), PolicyVersion: financial.Version}
	originalBatch := uuid.NewString()
	apply(franchise.PostDistribution, originalBatch, period)
	validate := func(id string) error {
		t.Helper()
		tx, e := admin.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer tx.Rollback(ctx)
		return franchise.ValidatePayableBatch(ctx, tx, f.scope.TenantID, "IN", id)
	}
	if err = validate(originalBatch); err != nil {
		t.Fatal("original source not payable", err)
	}
	bank := "bankref_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err = pool.Exec(ctx, `INSERT INTO bankverification.sessions(id,tenant_id,country,subject_id,application_role,reference,expected_name,provider_id,status,expires_at,updated_at,revision,destination_reference) VALUES($1,$2,'IN',$3,'FRANCHISE',$4,'Synthetic retained holder','retained-verification','VERIFIED',$5,$6,1,'retained-beneficiary')`, uuid.NewString(), f.scope.TenantID, holder, bank, f.clock().Add(time.Hour), f.clock()); err != nil {
		t.Fatal(err)
	}
	provider := &retainedLocalPayoutProvider{receipts: map[string]franchisepayout.Receipt{}}
	payouts, _ := franchisepayout.NewService(admin, provider, f.clock)
	requestTransfer := func(amount int64, unknown bool) string {
		t.Helper()
		id := uuid.NewString()
		if unknown {
			provider.unknownID = id
		}
		authorization := a
		authorization.ChangeID = uuid.NewString()
		raw, _ := json.Marshal(franchisepayout.Request{HolderID: holder, BankReference: bank, AmountMinor: amount, Currency: "INR"})
		if e := payouts.Apply(ctx, authorization, franchisepayout.RequestPayout, id, raw); e != nil {
			t.Fatal(e)
		}
		_, e := payouts.RunOnce(ctx)
		if unknown {
			if !errors.Is(e, franchisepayout.ErrUnavailable) {
				t.Fatal("ambiguous provider outcome was released", e)
			}
		} else if e != nil {
			t.Fatal(e)
		}
		return id
	}
	paidTransfer := requestTransfer(100, false)
	unknownTransfer := requestTransfer(50, true)
	originalGross := quote.Total.AmountMinor + quote.WalletApplied.AmountMinor + quoteCash(quote)
	for i := range 2 {
		f.advance(time.Second)
		requested, _, e := f.orders.RequestReturn(orderScope(f.scope), "retained-return-request-"+uuid.NewString(), current.ID, current.Revision, []order.ReturnLine{{VariantID: current.Snapshot.Lines[0].VariantID, Quantity: 1}}, "Returned original purchased unit")
		if e != nil {
			t.Fatal(e)
		}
		result, _, e := f.service.ApproveReturn(ctx, f.scope, "retained-return-approve-"+uuid.NewString(), requested.ID, requested.Revision, "Inspected returned original unit")
		if e != nil || !result.Pending {
			t.Fatal(result, e)
		}
		if _, e = finance.PreviewRetainedReturn(ctx, f.scope.TenantID, "IN", current.ID); !errors.Is(e, franchise.ErrIncomplete) {
			t.Fatal("pending refund was treated as settled return", e)
		}
		allocation, e := f.payments.GetRefundAllocation(ctx, paymentScope(f.scope), placed.Payment.ID, "return-"+result.Order.Return.ID)
		if e != nil {
			t.Fatal(e)
		}
		applyCashRefundEvent(t, f, paid, allocation.ProviderRefundReference, allocation.Amount.AmountMinor)
		current, _, e = f.service.FinalizeProviderRefund("retained-finalize-"+uuid.NewString(), placed.Payment.ID)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = finance.PreviewRetainedReturn(ctx, f.scope.TenantID, "IN", current.ID); !errors.Is(e, franchise.ErrIncomplete) {
			t.Fatal("unfinished compensation journal was treated as final", e)
		}
		if count, e := f.service.RecoverReturns(ctx, 10); e != nil || count != 1 {
			t.Fatal("return compensation not recovered", count, e)
		}
		preview, e := finance.PreviewRetainedReturn(ctx, f.scope.TenantID, "IN", current.ID)
		if e != nil || preview.ReturnCount != i+1 || preview.OriginalRevenueMinor != originalGross || preview.ReturnedMinor != int64((i+1)*10000) || preview.RetainedRevenueMinor != originalGross-int64((i+1)*10000) {
			t.Fatal("wrong actual retained gross", preview, e)
		}
		if err = validate(originalBatch); !errors.Is(err, franchise.ErrIncomplete) {
			t.Fatal("old returned entitlement remained payable", err)
		}
		cogs, supplier, opex, delivery, tax := int64(3000), int64(2500), int64(700), int64(0), int64(0)
		if i == 1 {
			cogs, supplier, opex = 0, 0, preview.RetainedRevenueMinor+500
		}
		request := franchise.RetainedCostApproval{SourceID: current.ID, ExpectedRevision: preview.AuthorityRevision, ExpectedCostRevision: preview.CostRevision, ReturnFingerprint: preview.ReturnFingerprint, Costs: franchise.ExplicitRetainedCosts{COGSMinor: &cogs, SupplierPayablesMinor: &supplier, OperatingExpensesMinor: &opex, DeliverySubsidiesMinor: &delivery, TaxesMinor: &tax}, EvidenceReference: "independently-assessed-retained-costs"}
		if i == 0 {
			disabled, _ := franchise.NewService(admin, f.clock)
			deny := a
			deny.ChangeID = uuid.NewString()
			raw, _ := json.Marshal(request)
			if e = disabled.Apply(ctx, deny, franchise.ApproveRetainedCosts, current.ID, raw); !errors.Is(e, franchise.ErrIncomplete) {
				t.Fatal("retained return writer defaulted on", e)
			}
			if _, e = disabled.ProcessRetainedReturns(ctx, 1); !errors.Is(e, franchise.ErrIncomplete) {
				t.Fatal("retained return worker defaulted on", e)
			}
			if _, e = finance.PreviewRetainedReturn(ctx, uuid.NewString(), "IN", current.ID); !errors.Is(e, franchise.ErrIncomplete) {
				t.Fatal("cross-tenant source leaked", e)
			}
			if _, e = finance.PreviewRetainedReturn(ctx, f.scope.TenantID, "NG", current.ID); !errors.Is(e, franchise.ErrIncomplete) {
				t.Fatal("cross-country source leaked", e)
			}
		}
		bad := request
		bad.Costs.TaxesMinor = nil
		a.ChangeID = uuid.NewString()
		raw, _ := json.Marshal(bad)
		if e = finance.Apply(ctx, a, franchise.ApproveRetainedCosts, current.ID, raw); !errors.Is(e, franchise.ErrInvalid) {
			t.Fatal("missing explicit zero cost inferred", e)
		}
		auth := apply(franchise.ApproveRetainedCosts, current.ID, request)
		if i == 0 {
			// The worker has already leased its job before it waits for the
			// financial source lock. A changed receipt must be re-read after
			// waiting, with no cost or earnings effect from the stale approval.
			blocker, e := pool.Begin(ctx)
			if e != nil {
				t.Fatal(e)
			}
			if _, e = blocker.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "franchise:"+f.scope.TenantID+":IN"); e != nil {
				t.Fatal(e)
			}
			if _, e = blocker.Exec(ctx, `UPDATE payment.refund_allocations SET status='REFUND_SUBMITTED' WHERE id=$1`, allocation.ID); e != nil {
				t.Fatal(e)
			}
			finished := make(chan error, 1)
			go func() { _, e := finance.ProcessRetainedReturns(ctx, 1); finished <- e }()
			waiting := false
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				if e = pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid() AND wait_event_type='Lock' AND wait_event='advisory' AND query LIKE '%pg_advisory_xact_lock(hashtextextended%')`).Scan(&waiting); e != nil {
					t.Fatal(e)
				}
				if waiting {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			if !waiting {
				blocker.Rollback(ctx)
				t.Fatal("worker did not reach held source lock after leasing")
			}
			if e = blocker.Commit(ctx); e != nil {
				t.Fatal(e)
			}
			if e = <-finished; e != nil {
				t.Fatal(e)
			}
			jobs, e := finance.RetainedReturnJobs(ctx, f.scope.TenantID, "IN")
			if e != nil || len(jobs) != 1 || jobs[0].State != "REQUIRES_REVIEW" || jobs[0].ReplacementBatchID != "" {
				t.Fatal("stale source approval changed earnings", jobs, e)
			}
			applyCashRefundEvent(t, f, paid, allocation.ProviderRefundReference, allocation.Amount.AmountMinor)
			preview, e = finance.PreviewRetainedReturn(ctx, f.scope.TenantID, "IN", current.ID)
			if e != nil || preview.CostRevision != 1 {
				t.Fatal("stale worker changed original cost revision", preview, e)
			}
			request.ExpectedRevision, request.ExpectedCostRevision, request.ReturnFingerprint = preview.AuthorityRevision, preview.CostRevision, preview.ReturnFingerprint
			f.advance(time.Millisecond)
			auth = apply(franchise.ApproveRetainedCosts, current.ID, request)
		}
		// All eight workers share a single restricted owner connection. One
		// immutable receipt and one reverse/replace must survive lost response.
		var wg sync.WaitGroup
		failures := make(chan error, 8)
		for range 8 {
			wg.Add(1)
			go func() { defer wg.Done(); _, e := finance.ProcessRetainedReturns(ctx, 1); failures <- e }()
		}
		wg.Wait()
		close(failures)
		for e := range failures {
			if e != nil {
				t.Fatal(e)
			}
		}
		jobs, e := finance.RetainedReturnJobs(ctx, f.scope.TenantID, "IN")
		if e != nil || len(jobs) != i+2 || jobs[0].State != "APPLIED" || jobs[0].ReplacementBatchID == "" {
			t.Fatal("missing atomic adjustment receipt", jobs, e)
		}
		job := jobs[0]
		if e = validate(job.ReplacementBatchID); e != nil {
			t.Fatal("verified retained entitlement not restored", e)
		}
		// Discarding the completed worker response and restarting cannot append
		// another cost revision, replacement, accrual or provider refund.
		restarted, _ := franchise.NewService(admin, f.clock)
		if e = restarted.EnableRetainedReturns(ctx); e != nil {
			t.Fatal(e)
		}
		if n, e := restarted.ProcessRetainedReturns(ctx, 10); e != nil || n != 0 {
			t.Fatal("completed work repeated on restart", n, e)
		}
		raw, _ = json.Marshal(request)
		if e = restarted.Apply(ctx, auth, franchise.ApproveRetainedCosts, current.ID, raw); e != nil {
			t.Fatal("committed approval replay refused", e)
		}
		wantNet := preview.RetainedRevenueMinor - cogs - supplier - opex - delivery - tax
		var net int64
		if e = pool.QueryRow(ctx, `SELECT (snapshot->>'net_profit_minor')::bigint FROM fulfillment.franchise_batches WHERE id=$1`, job.ReplacementBatchID).Scan(&net); e != nil || net != wantNet {
			t.Fatal("margin was prorated instead of absolute costs", net, e)
		}
		if i == 0 {
			retainedReturnAdversarialChecks(t, ctx, pool, finance, f, current, job.ReplacementBatchID)
			// Revoke a completed approval. Its immutable applied history and
			// original governed receipt remain, but new payout is blocked.
			apply(franchise.RevokeRetainedCosts, current.ID, franchise.RetainedCostRevocation{SourceID: current.ID, ExpectedRevision: preview.AuthorityRevision + 1})
			if e = validate(job.ReplacementBatchID); !errors.Is(e, franchise.ErrIncomplete) {
				t.Fatal("revoked retained costs funded payout", e)
			}
		}
	}
	var histories, replacements int
	if e := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM fulfillment.franchise_cost_history WHERE tenant_id=$1),(SELECT count(*) FROM fulfillment.franchise_retained_replacements WHERE tenant_id=$1)`, f.scope.TenantID).Scan(&histories, &replacements); e != nil || histories != 2 || replacements != 2 {
		t.Fatal("duplicate cost/earning effects", histories, replacements, e)
	}
	if f.provider.refunds.Load() != 2 {
		t.Fatal("adjustment made provider calls", f.provider.refunds.Load())
	}
	for _, m := range all {
		if (m.Service == "ordering" && m.Version == 13) || (m.Service == "fulfillment" && m.Version == 22) {
			tx, e := pool.Begin(ctx)
			if e != nil {
				t.Fatal(e)
			}
			_, e = tx.Exec(ctx, m.Down)
			tx.Rollback(ctx)
			if e == nil {
				t.Fatal("accepted return authority could be dropped", m.Service)
			}
		}
	}
	workspace, err := payouts.Workspace(ctx, f.scope.TenantID, "IN")
	if err != nil || len(workspace.Accounts) != 1 {
		t.Fatal(workspace, err)
	}
	account := workspace.Accounts[0]
	if account.EarnedMinor != 0 || account.PaidMinor != 100 || account.ReservedMinor != 50 || account.DebtMinor != 100 || account.AvailableMinor != 0 || !account.RequiresReconciliation {
		t.Fatal("actual paid cash or ambiguous reservation was rewritten", account)
	}
	var verified int64
	var unknown string
	if err = pool.QueryRow(ctx, `SELECT verified_paid_minor FROM fulfillment.franchise_payouts WHERE id=$1`, paidTransfer).Scan(&verified); err != nil || verified != 100 {
		t.Fatal("verified cash transfer erased", verified, err)
	}
	if err = pool.QueryRow(ctx, `SELECT status FROM fulfillment.franchise_payouts WHERE id=$1`, unknownTransfer).Scan(&unknown); err != nil || unknown != "UNKNOWN" {
		t.Fatal("unknown transfer reservation erased", unknown, err)
	}
	// Returned sources remain included when an independently governed period is
	// reopened and posted from cost-ready authority, instead of disappearing
	// because the original order is no longer in status COMPLETED.
	jobs, err := finance.RetainedReturnJobs(ctx, f.scope.TenantID, "IN")
	if err != nil {
		t.Fatal(err)
	}
	latest := jobs[0].ReplacementBatchID
	apply(franchise.ReverseDistribution, latest, map[string]string{"batch_id": latest})
	reposted := uuid.NewString()
	apply(franchise.PostDistribution, reposted, period)
	if err = validate(reposted); err != nil {
		t.Fatal("retained returned source omitted from a newly posted period", err)
	}
	var count int
	var net int64
	if err = pool.QueryRow(ctx, `SELECT (snapshot->>'source_count')::int,(snapshot->>'net_profit_minor')::bigint FROM fulfillment.franchise_batches WHERE id=$1`, reposted).Scan(&count, &net); err != nil || count != 1 || net != -500 {
		t.Fatal("period dropped actual return liability", count, net, err)
	}
}

func retainedReturnAdversarialChecks(t *testing.T, ctx context.Context, pool *pgxpool.Pool, finance *franchise.Service, f *pgPlaceFixture, current order.Order, batch string) {
	t.Helper()
	for _, mutation := range []struct {
		name, sql string
		args      []any
	}{
		{"refund amount", `UPDATE payment.refund_allocations SET amount_minor=amount_minor+1 WHERE payment_id=$1`, []any{current.Snapshot.PaymentID}},
		{"point refund", `UPDATE wallet.ledger_entries SET delta_points=delta_points+1 WHERE tenant_id=$1 AND entry_type='REVERSAL'`, []any{f.scope.TenantID}},
		{"cash command", `UPDATE wallet.cash_commands SET idempotency_key='unknown-refund-command' WHERE tenant_id=$1 AND idempotency_key LIKE 'cash-return-%'`, []any{f.scope.TenantID}},
		{"source price", `UPDATE ordering.orders SET checkout_snapshot=jsonb_set(checkout_snapshot,'{lines,0,unit_price,amount_minor}','99999') WHERE id=$1`, []any{current.ID}},
		{"original completion", `UPDATE ordering.timeline_events SET created_at=created_at+interval '1 second' WHERE order_id=$1 AND status='COMPLETED'`, []any{current.ID}},
		{"return quantity", `UPDATE ordering.return_cases SET lines=jsonb_set(lines,'{0,quantity}','3') WHERE order_id=$1`, []any{current.ID}},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			tx, e := pool.Begin(ctx)
			if e != nil {
				t.Fatal(e)
			}
			defer tx.Rollback(ctx)
			if _, e = tx.Exec(ctx, mutation.sql, mutation.args...); e != nil {
				t.Fatal(e)
			}
			if _, e = tx.Exec(ctx, `SET LOCAL ROLE planext4u_admin_runtime`); e != nil {
				t.Fatal(e)
			}
			if e = franchise.ValidatePayableBatch(ctx, tx, f.scope.TenantID, "IN", batch); !errors.Is(e, franchise.ErrIncomplete) {
				t.Fatal("changed actual authority funded payout", e)
			}
		})
	}
	t.Run("all monetary source mutations serialize with payout authority", func(t *testing.T) {
		held, e := pool.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer held.Rollback(ctx)
		if _, e = held.Exec(ctx, `SET LOCAL ROLE planext4u_admin_runtime`); e != nil {
			t.Fatal(e)
		}
		if e = franchise.ValidatePayableBatch(ctx, held, f.scope.TenantID, "IN", batch); e != nil {
			t.Fatal(e)
		}
		for _, write := range []struct {
			sql  string
			args []any
		}{{`UPDATE ordering.orders SET updated_at=updated_at WHERE id=$1`, []any{current.ID}}, {`UPDATE payment.refund_allocations SET updated_at=updated_at WHERE payment_id=$1`, []any{current.Snapshot.PaymentID}}, {`UPDATE wallet.ledger_entries SET balance_after=balance_after WHERE tenant_id=$1 AND entry_type='REVERSAL'`, []any{f.scope.TenantID}}, {`UPDATE wallet.cash_commands SET created_at=created_at WHERE tenant_id=$1 AND idempotency_key LIKE 'cash-return-%'`, []any{f.scope.TenantID}}} {
			other, e := pool.Begin(ctx)
			if e != nil {
				t.Fatal(e)
			}
			if _, e = other.Exec(ctx, `SET LOCAL lock_timeout='100ms'`); e != nil {
				t.Fatal(e)
			}
			_, e = other.Exec(ctx, write.sql, write.args...)
			other.Rollback(ctx)
			var pg *pgconn.PgError
			if !errors.As(e, &pg) || pg.Code != "55P03" {
				t.Fatal("actual source writer did not wait for payout authority", e)
			}
		}
	})
	t.Run("return sequence cannot be rewritten", func(t *testing.T) {
		tx, e := pool.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer tx.Rollback(ctx)
		if _, e = tx.Exec(ctx, `SET LOCAL ROLE planext4u_ordering_runtime`); e != nil {
			t.Fatal(e)
		}
		if _, e = tx.Exec(ctx, `UPDATE ordering.return_cases SET source_sequence=NULL WHERE order_id=$1`, current.ID); e == nil {
			t.Fatal("new return admission ordering was mutable")
		}
	})
	t.Run("source scope cannot move around the financial lock", func(t *testing.T) {
		for _, mutation := range []struct {
			role, sql string
			args      []any
		}{{"planext4u_wallet_runtime", `UPDATE wallet.ledger_entries SET tenant_id=$2 WHERE tenant_id=$1 AND entry_type='REVERSAL'`, []any{f.scope.TenantID, uuid.NewString()}}, {"planext4u_payment_runtime", `UPDATE payment.refund_allocations SET country='NG' WHERE payment_id=$1`, []any{current.Snapshot.PaymentID}}, {"planext4u_ordering_runtime", `UPDATE ordering.orders SET customer_identity_id=$2 WHERE id=$1`, []any{current.ID, uuid.NewString()}}, {"planext4u_ordering_runtime", `UPDATE ordering.return_cases SET order_id=$2 WHERE order_id=$1`, []any{current.ID, uuid.NewString()}}} {
			tx, e := pool.Begin(ctx)
			if e != nil {
				t.Fatal(e)
			}
			if _, e = tx.Exec(ctx, `SET LOCAL ROLE `+mutation.role); e != nil {
				tx.Rollback(ctx)
				t.Fatal(e)
			}
			_, e = tx.Exec(ctx, mutation.sql, mutation.args...)
			tx.Rollback(ctx)
			var pg *pgconn.PgError
			if !errors.As(e, &pg) || pg.Code != "P0001" {
				t.Fatal("scoped source mutation was not rejected at owner boundary", e)
			}
		}
	})
	t.Run("historical unsequenced return stays in review", func(t *testing.T) {
		tx, e := pool.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer tx.Rollback(ctx)
		if _, e = tx.Exec(ctx, `SET LOCAL ROLE planext4u_ordering_owner`); e != nil {
			t.Fatal(e)
		}
		if _, e = tx.Exec(ctx, `ALTER TABLE ordering.return_cases DISABLE TRIGGER return_source_sequence_guard`); e != nil {
			t.Fatal(e)
		}
		if _, e = tx.Exec(ctx, `UPDATE ordering.return_cases SET source_sequence=NULL WHERE order_id=$1`, current.ID); e != nil {
			t.Fatal(e)
		}
		if _, e = tx.Exec(ctx, `SET LOCAL ROLE planext4u_admin_runtime`); e != nil {
			t.Fatal(e)
		}
		if e = franchise.ValidatePayableBatch(ctx, tx, f.scope.TenantID, "IN", batch); !errors.Is(e, franchise.ErrIncomplete) {
			t.Fatal("historic order of cumulative refunds was guessed", e)
		}
	})
	t.Run("grant outage is not zero earnings", func(t *testing.T) {
		tx, e := pool.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer tx.Rollback(ctx)
		if _, e = tx.Exec(ctx, `REVOKE SELECT ON wallet.retained_point_receipts FROM planext4u_admin_runtime`); e != nil {
			t.Fatal(e)
		}
		if _, e = tx.Exec(ctx, `SET LOCAL ROLE planext4u_admin_runtime`); e != nil {
			t.Fatal(e)
		}
		e = franchise.ValidatePayableBatch(ctx, tx, f.scope.TenantID, "IN", batch)
		var pg *pgconn.PgError
		if errors.Is(e, franchise.ErrIncomplete) || !errors.As(e, &pg) || pg.Code != "42501" {
			t.Fatal("source outage converted into confirmed shortfall", e)
		}
	})
}

func retainedReturnReadViews() []string {
	return []string{"ordering.retained_catalog_sources", "ordering.retained_return_sources", "payment.retained_payment_sources", "payment.retained_refund_receipts", "wallet.retained_point_receipts", "wallet.retained_cash_receipts", "fulfillment.franchise_retained_cost_authorities", "fulfillment.franchise_retained_cost_heads", "fulfillment.franchise_retained_jobs", "fulfillment.franchise_retained_replacements"}
}

func retainedReturnNetwork(t *testing.T, ctx context.Context, pool *pgxpool.Pool, f *pgPlaceFixture, apply func(string, string, any) franchise.Authorization) (string, string) {
	t.Helper()
	master := uuid.NewString()
	codes := make([]string, 40)
	for i := range codes {
		codes[i] = fmt.Sprintf("600%03d", i+1)
	}
	apply(franchise.CreateCenter, master, franchise.Center{ID: master, Tier: "MASTER", Name: "Synthetic master", PostalCodes: codes})
	micro := ""
	for i := range 10 {
		mini := uuid.NewString()
		apply(franchise.CreateCenter, mini, franchise.Center{ID: mini, ParentID: master, Tier: "MINI", Name: fmt.Sprintf("Synthetic mini %d", i), PostalCodes: codes[i*4 : i*4+4]})
		for j := range 4 {
			id := uuid.NewString()
			apply(franchise.CreateCenter, id, franchise.Center{ID: id, ParentID: mini, Tier: "MICRO", Name: fmt.Sprintf("Synthetic micro %d %d", i, j), PostalCodes: codes[i*4+j : i*4+j+1]})
			if i == 0 && j == 0 {
				micro = id
			}
		}
	}
	holder := uuid.NewString()
	if _, e := pool.Exec(ctx, `INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'synthetic',$1,$3)`, holder, f.scope.TenantID, f.clock()); e != nil {
		t.Fatal(e)
	}
	licence := uuid.NewString()
	apply(franchise.GrantLicense, licence, franchise.License{ID: licence, CenterID: master, HolderID: holder, ValidFrom: f.clock().Add(-time.Hour), VerificationReference: "verified-retained-test-holder"})
	return micro, holder
}

// This is an isolated provider test double, never a runtime provider or seed of
// paid cash. The actual payout service correlates and commits its receipts.
type retainedLocalPayoutProvider struct {
	mu        sync.Mutex
	unknownID string
	receipts  map[string]franchisepayout.Receipt
}

func (p *retainedLocalPayoutProvider) VerifyDestination(_ context.Context, d franchisepayout.Destination) (franchisepayout.DestinationProof, error) {
	return franchisepayout.DestinationProof{Destination: d, Verified: true, NameMatched: true, HolderName: d.ExpectedHolderName}, nil
}
func (p *retainedLocalPayoutProvider) Status(_ context.Context, t franchisepayout.Transfer) (franchisepayout.Receipt, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if t.PayoutID == p.unknownID {
		if _, ok := p.receipts[t.PayoutID]; ok {
			return franchisepayout.Receipt{}, franchisepayout.ErrUnavailable
		}
	}
	if r, ok := p.receipts[t.PayoutID]; ok {
		return r, nil
	}
	return franchisepayout.Receipt{Transfer: t, Status: "NOT_FOUND"}, nil
}
func (p *retainedLocalPayoutProvider) Submit(_ context.Context, t franchisepayout.Transfer) (franchisepayout.Receipt, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := franchisepayout.Receipt{Transfer: t, Status: "SUCCEEDED", Sequence: 1, ProviderReference: "retained-transfer-" + t.PayoutID, ReceiptID: "retained-receipt-" + t.PayoutID, SettlementReference: "retained-settlement-" + t.PayoutID}
	if t.PayoutID == p.unknownID {
		r.Status = "PENDING"
		r.SettlementReference = ""
		p.receipts[t.PayoutID] = r
		return franchisepayout.Receipt{}, franchisepayout.ErrUnavailable
	}
	p.receipts[t.PayoutID] = r
	return r, nil
}
