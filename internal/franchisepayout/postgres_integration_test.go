//go:build integration

package franchisepayout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/franchise"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/participants"
)

type payoutProvider struct {
	initialStatus                             string
	reuseProviderReference                    string
	reuseReceiptID                            string
	mu                                        sync.Mutex
	receipts                                  map[string]Receipt
	submits, effects, statuses, verifications int
	drop                                      bool
	wrong                                     bool
	proofWrong                                bool
	statusError                               bool
	block                                     chan struct{}
	submitted                                 chan struct{}
	submittedOnce                             sync.Once
}

type payoutQueryTracer struct{ t *testing.T }
type payoutQueryKey struct{}

func (p payoutQueryTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, payoutQueryKey{}, data.SQL)
}
func (p payoutQueryTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if data.Err != nil {
		p.t.Logf("query failed (parameters omitted): %s: %v", ctx.Value(payoutQueryKey{}), data.Err)
	}
}

func (p *payoutProvider) VerifyDestination(_ context.Context, d Destination) (DestinationProof, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.verifications++
	v := DestinationProof{Destination: d, Verified: true, NameMatched: true, HolderName: d.ExpectedHolderName}
	if p.proofWrong {
		v.DestinationReference = "wrong-beneficiary"
	}
	return v, nil
}
func (p *payoutProvider) Status(_ context.Context, t Transfer) (Receipt, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.statuses++
	if p.statusError {
		return Receipt{}, ErrUnavailable
	}
	r, ok := p.receipts[t.PayoutID]
	if !ok {
		return Receipt{Transfer: t, Status: "NOT_FOUND"}, nil
	}
	if p.wrong {
		r.AmountMinor++
	}
	return r, nil
}
func (p *payoutProvider) Submit(ctx context.Context, t Transfer) (Receipt, error) {
	p.mu.Lock()
	p.submits++
	r, ok := p.receipts[t.PayoutID]
	if !ok {
		r = Receipt{Transfer: t, Status: "SUCCEEDED", Sequence: 1, ProviderReference: "transfer-" + t.PayoutID, ReceiptID: "receipt-" + t.PayoutID + "-1", SettlementReference: "settlement-" + t.PayoutID}
		if p.initialStatus != "" {
			r.Status = p.initialStatus
			if r.Status != "SUCCEEDED" {
				r.SettlementReference = ""
			}
		}
		if p.reuseProviderReference != "" {
			r.ProviderReference = p.reuseProviderReference
		}
		if p.reuseReceiptID != "" {
			r.ReceiptID = p.reuseReceiptID
		}
		p.receipts[t.PayoutID] = r
		p.effects++
	}
	drop := p.drop
	p.drop = false
	block := p.block
	wrong := p.wrong
	if p.submitted != nil {
		p.submittedOnce.Do(func() { close(p.submitted) })
	}
	p.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return Receipt{}, ErrUnavailable
		}
	}
	if drop {
		return Receipt{}, ErrUnavailable
	}
	if wrong {
		r.AmountMinor++
	}
	return r, nil
}
func (p *payoutProvider) counts() (int, int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.submits, p.effects, p.statuses
}

type payoutFixture struct {
	t                   *testing.T
	ctx                 context.Context
	pool, restricted    *pgxpool.Pool
	clock               *atomic.Int64
	a                   franchise.Authorization
	holder, bank, batch string
	finance             *franchise.Service
	provider            *payoutProvider
	service             *Service
}

func (f *payoutFixture) now() time.Time          { return time.Unix(0, f.clock.Load()).UTC() }
func (f *payoutFixture) advance(d time.Duration) { f.clock.Add(int64(d)) }
func (f *payoutFixture) auth() franchise.Authorization {
	a := f.a
	a.ChangeID = "change-" + uuid.NewString()
	return a
}
func (f *payoutFixture) apply(action, target string, input any) franchise.Authorization {
	f.t.Helper()
	a := f.auth()
	raw, _ := json.Marshal(input)
	if err := f.service.Apply(f.ctx, a, action, target, raw); err != nil {
		f.t.Fatalf("%s: %v", action, err)
	}
	return a
}
func (f *payoutFixture) request(amount int64) (string, franchise.Authorization) {
	id := uuid.NewString()
	return id, f.apply(RequestPayout, id, Request{HolderID: f.holder, BankReference: f.bank, AmountMinor: amount, Currency: "INR"})
}
func (f *payoutFixture) workspace() Workspace {
	f.t.Helper()
	w, err := f.service.Workspace(f.ctx, f.a.TenantID, "IN")
	if err != nil {
		f.t.Fatal(err)
	}
	return w
}
func (f *payoutFixture) reverse() {
	f.t.Helper()
	a := f.auth()
	raw, _ := json.Marshal(map[string]string{"batch_id": f.batch})
	if err := f.finance.Apply(f.ctx, a, franchise.ReverseDistribution, f.batch, raw); err != nil {
		f.t.Fatal(err)
	}
}
func (f *payoutFixture) account() Account {
	f.t.Helper()
	w := f.workspace()
	for _, a := range w.Accounts {
		if a.HolderID == f.holder {
			return a
		}
	}
	f.t.Fatal("holder account missing")
	return Account{}
}

func newFixture(t *testing.T, ctx context.Context, pool, restricted *pgxpool.Pool) *payoutFixture {
	t.Helper()
	clock := &atomic.Int64{}
	clock.Store(time.Now().UTC().Truncate(time.Second).UnixNano())
	f := &payoutFixture{t: t, ctx: ctx, pool: pool, restricted: restricted, clock: clock, a: franchise.Authorization{TenantID: uuid.NewString(), Country: "IN", RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Verified payout acceptance fixture"}, holder: uuid.NewString(), bank: "bankref_" + strings.ReplaceAll(uuid.NewString(), "-", "")}
	// Each subtest owns a synthetic tenant, while the real worker is global.
	// Retire only this fixture's queue scheduling after the subtest, without
	// inventing a settlement or releasing any ambiguous transfer reservation.
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, _ = pool.Exec(cleanup, `UPDATE fulfillment.franchise_payouts SET next_attempt_at='9999-01-01' WHERE tenant_id=$1`, f.a.TenantID)
	})
	f.provider = &payoutProvider{receipts: map[string]Receipt{}}
	f.service, _ = NewService(restricted, f.provider, f.now)
	f.finance, _ = franchise.NewService(restricted, f.now)
	if err := f.service.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'local',$1,$3)`, f.holder, f.a.TenantID, f.now())
	master := uuid.NewString()
	codes := []string{}
	for i := 1; i <= 40; i++ {
		codes = append(codes, fmt.Sprintf("600%03d", i))
	}
	applyFinance := func(action, target string, input any) {
		t.Helper()
		raw, _ := json.Marshal(input)
		if err := f.finance.Apply(ctx, f.auth(), action, target, raw); err != nil {
			t.Fatalf("finance %s: %v", action, err)
		}
	}
	applyFinance(franchise.PublishRules, financial.Version, map[string]string{"version": financial.Version})
	applyFinance(franchise.CreateCenter, master, franchise.Center{ID: master, Tier: "MASTER", Name: "Synthetic Master", PostalCodes: codes})
	var micro string
	for i := 0; i < 10; i++ {
		mini := uuid.NewString()
		applyFinance(franchise.CreateCenter, mini, franchise.Center{ID: mini, Tier: "MINI", ParentID: master, Name: "Synthetic Mini " + strconv.Itoa(i), PostalCodes: codes[i*4 : i*4+4]})
		for j := 0; j < 4; j++ {
			id := uuid.NewString()
			if i == 0 && j == 0 {
				micro = id
			}
			applyFinance(franchise.CreateCenter, id, franchise.Center{ID: id, Tier: "MICRO", ParentID: mini, Name: fmt.Sprintf("Synthetic Micro %d/%d", i, j), PostalCodes: []string{codes[i*4+j]}})
		}
	}
	licenseID := uuid.NewString()
	applyFinance(franchise.GrantLicense, licenseID, franchise.License{ID: licenseID, CenterID: master, HolderID: f.holder, ValidFrom: f.now().Add(-30 * 24 * time.Hour), VerificationReference: "verified-payout-license"})
	verification := uuid.NewString()
	exec(`INSERT INTO bankverification.sessions(id,tenant_id,country,subject_id,application_role,reference,expected_name,provider_id,status,expires_at,updated_at,revision,destination_reference)
 VALUES($1,$2,'IN',$3,'FRANCHISE',$4,'Demo Holder','verification-provider-001','VERIFIED',$5,$6,1,'beneficiary-verified-001')`, verification, f.a.TenantID, f.holder, f.bank, f.now().Add(time.Hour), f.now())
	paymentID, orderID, customer := uuid.NewString(), uuid.NewString(), uuid.NewString()
	completed := f.now().Add(-48 * time.Hour)
	exec(`INSERT INTO payment.payments(id,tenant_id,country,customer_identity_id,order_reference,method,status,amount_minor,currency,idempotency_key,request_fingerprint,created_at,updated_at)
 VALUES($1,$2,'IN',$3,$4,'RAZORPAY','CAPTURED',5000000,'INR',$4,$5,$6,$6)`, paymentID, f.a.TenantID, customer, "payout-source-"+orderID, strings.Repeat("a", 64), completed)
	snap := order.CheckoutSnapshot{CheckoutReference: "payout-source-" + orderID, PaymentID: paymentID, PaymentMethod: "RAZORPAY", Total: order.Money{AmountMinor: 5000000, Currency: "INR"}, Address: order.AddressSnapshot{PostalCode: codes[0]}}
	raw, _ := json.Marshal(snap)
	exec(`INSERT INTO ordering.orders(id,tenant_id,country,customer_identity_id,revision,status,checkout_snapshot,allowed_actions,created_at,updated_at) VALUES($1,$2,'IN',$3,1,'COMPLETED',$4,'{}',$5,$5)`, orderID, f.a.TenantID, customer, raw, completed)
	exec(`INSERT INTO ordering.timeline_events(order_id,status,actor,created_at) VALUES($1,'COMPLETED','CUSTOMER',$2)`, orderID, completed)
	applyFinance(franchise.RecordProfit, orderID, franchise.ProfitRecord{OrderID: orderID, MicroCenterID: micro, Costs: franchise.Costs{COGSMinor: 2500000}, EvidenceReference: "verified-payout-source-costs"})
	f.batch = uuid.NewString()
	applyFinance(franchise.PostDistribution, f.batch, franchise.Period{StartsAt: f.now().Add(-72 * time.Hour), EndsAt: f.now().Add(-24 * time.Hour), PolicyVersion: financial.Version})
	if a := f.account(); a.EarnedMinor != 175000 || a.AvailableMinor != 175000 || !a.BankReady || a.HolderName != "Demo Holder" {
		t.Fatalf("invalid initial entitlement: %+v", a)
	}
	return f
}

func TestPostgresFranchiseVerifiedPayoutRecoveryReplayIsolationAndDebt(t *testing.T) {
	rawURL := os.Getenv("FRANCHISE_PAYOUT_DATABASE_TEST_URL")
	if rawURL == "" {
		t.Skip("FRANCHISE_PAYOUT_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, rawURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	all, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	if err = runner.Up(ctx, all, "all"); err != nil {
		t.Fatal(err)
	}
	conn.Release()
	config, err := pgxpool.ParseConfig(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.Tracer = payoutQueryTracer{t: t}
	config.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, "SET ROLE planext4u_admin_runtime")
		return err
	}
	restricted, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer restricted.Close()
	var moneyMutable, receiptMutable bool
	if e := restricted.QueryRow(ctx, `SELECT has_column_privilege(current_user,'fulfillment.franchise_payouts','amount_minor','UPDATE'),has_table_privilege(current_user,'fulfillment.franchise_payout_receipts','UPDATE')`).Scan(&moneyMutable, &receiptMutable); e != nil || moneyMutable || receiptMutable {
		t.Fatalf("payout money or receipt history is mutable by runtime: %v %v %v", moneyMutable, receiptMutable, e)
	}

	t.Run("lost-provider-ack-restart-replay-isolation-and-post-payment-debt", func(t *testing.T) {
		f := newFixture(t, ctx, pool, restricted)
		f.provider.drop = true
		id, a := f.request(175000)
		payload, _ := json.Marshal(Request{HolderID: f.holder, BankReference: f.bank, AmountMinor: 175000, Currency: "INR"})
		var wg sync.WaitGroup
		failures := make(chan error, 12)
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); failures <- f.service.Apply(ctx, a, RequestPayout, id, payload) }()
		}
		wg.Wait()
		close(failures)
		for e := range failures {
			if e != nil {
				t.Fatal(e)
			}
		}
		changed, _ := json.Marshal(Request{HolderID: f.holder, BankReference: f.bank, AmountMinor: 175001, Currency: "INR"})
		if e := f.service.Apply(ctx, a, RequestPayout, id, changed); !errors.Is(e, ErrConflict) {
			t.Fatal("changed request replay", e)
		}
		other := a
		other.Country = "NG"
		if e := f.service.Apply(ctx, other, RequestPayout, id, payload); !errors.Is(e, ErrConflict) {
			t.Fatal("country replay", e)
		}
		other = f.auth()
		other.ApprovedBy = other.RequestedBy
		if e := f.service.Apply(ctx, other, RequestPayout, uuid.NewString(), payload); !errors.Is(e, ErrForbidden) {
			t.Fatal("self approval", e)
		}
		if work, e := f.service.RunOnce(ctx); !work || !errors.Is(e, ErrUnavailable) {
			t.Fatal("missing ambiguous result", work, e)
		}
		w := f.workspace()
		if len(w.Payouts) != 1 || w.Payouts[0].Status != Unknown || w.Payouts[0].CanCancel {
			t.Fatalf("unknown transfer not held: %+v", w)
		}
		if a := f.account(); a.PaidMinor != 0 || a.ReservedMinor != 175000 || a.AvailableMinor != 0 {
			t.Fatalf("unknown money released: %+v", a)
		}
		cancelRaw, _ := json.Marshal(RevisionCommand{PayoutID: id, ExpectedRevision: w.Payouts[0].Revision})
		if e := f.service.Apply(ctx, f.auth(), CancelPayout, id, cancelRaw); !errors.Is(e, ErrConflict) {
			t.Fatal("ambiguous transfer cancelled", e)
		}
		f.advance(2 * time.Minute)
		restarted, _ := NewService(restricted, f.provider, f.now)
		f.service = restarted
		if work, e := f.service.RunOnce(ctx); !work || e != nil {
			t.Fatal(work, e)
		}
		w = f.workspace()
		if w.Payouts[0].Status != Paid || w.Payouts[0].SettlementReference == "" {
			t.Fatalf("verified receipt not paid: %+v", w.Payouts[0])
		}
		if submits, effects, _ := f.provider.counts(); submits != 1 || effects != 1 {
			t.Fatalf("duplicate bank effects: calls %d effects %d", submits, effects)
		}
		otherWorkspace, e := f.service.Workspace(ctx, f.a.TenantID, "NG")
		if e != nil || len(otherWorkspace.Accounts) != 0 || len(otherWorkspace.Payouts) != 0 {
			t.Fatal("country data leaked", e)
		}
		f.reverse()
		account := f.account()
		if account.EarnedMinor != 0 || account.PaidMinor != 175000 || account.DebtMinor != 175000 || !account.RequiresReconciliation || account.AvailableMinor != 0 {
			t.Fatalf("cash reversal hidden: %+v", account)
		}
		if f.workspace().Payouts[0].Status != Paid {
			t.Fatal("statement reversal pretended to claw back bank cash")
		}
	})

	t.Run("different-concurrent-requests-cannot-overdraw", func(t *testing.T) {
		f := newFixture(t, ctx, pool, restricted)
		var wg sync.WaitGroup
		failures := make(chan error, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				input, _ := json.Marshal(Request{HolderID: f.holder, BankReference: f.bank, AmountMinor: 100000, Currency: "INR"})
				failures <- f.service.Apply(ctx, f.auth(), RequestPayout, uuid.NewString(), input)
			}()
		}
		wg.Wait()
		close(failures)
		passed, rejected := 0, 0
		for e := range failures {
			if e == nil {
				passed++
			} else if errors.Is(e, ErrInsufficient) {
				rejected++
			} else {
				t.Fatal(e)
			}
		}
		if passed != 1 || rejected != 1 {
			t.Fatal(passed, rejected)
		}
		if a := f.account(); a.ReservedMinor != 100000 || a.AvailableMinor != 75000 {
			t.Fatal(a)
		}
	})

	t.Run("terminal-recheck-never-erases-verified-paid-cash", func(t *testing.T) {
		f := newFixture(t, ctx, pool, restricted)
		id, _ := f.request(100000)
		if _, e := f.service.RunOnce(ctx); e != nil {
			t.Fatal(e)
		}
		p := f.workspace().Payouts[0]
		if p.Status != Paid || !p.CanRetry {
			t.Fatal(p)
		}
		f.provider.mu.Lock()
		r := f.provider.receipts[id]
		settlement := r.SettlementReference
		r.Status = "FAILED"
		r.Sequence = 2
		r.ReceiptID = "receipt-" + id + "-2"
		r.SettlementReference = ""
		f.provider.receipts[id] = r
		f.provider.mu.Unlock()
		f.apply(RetryPayout, id, RevisionCommand{PayoutID: id, ExpectedRevision: p.Revision})
		if a := f.account(); a.PaidMinor != 100000 || a.ReservedMinor != 0 {
			t.Fatal("recheck hid settled bank cash", a)
		}
		if _, e := f.service.RunOnce(ctx); e != nil {
			t.Fatal(e)
		}
		p = f.workspace().Payouts[0]
		if p.Status != Paid || !p.RequiresReconciliation || p.SettlementReference != settlement {
			t.Fatal("contradictory provider event erased paid receipt", p)
		}
		if a := f.account(); a.PaidMinor != 100000 || a.AvailableMinor != 0 || !a.RequiresReconciliation {
			t.Fatal(a)
		}

		f.apply(RetryPayout, id, RevisionCommand{PayoutID: id, ExpectedRevision: p.Revision})
		if a := f.account(); a.PaidMinor != 100000 || a.AvailableMinor != 0 || !a.RequiresReconciliation {
			t.Error("approved recheck released uncommitted funds before provider proof", a)
		}
		input, _ := json.Marshal(Request{HolderID: f.holder, BankReference: f.bank, AmountMinor: 75000, Currency: "INR"})
		if e := f.service.Apply(ctx, f.auth(), RequestPayout, uuid.NewString(), input); !errors.Is(e, ErrInsufficient) {
			t.Error("unresolved reconciliation allowed another payout", e)
		}
		if _, e := f.service.RunOnce(ctx); !errors.Is(e, ErrUnverified) {
			t.Error("exact replay of contradictory terminal evidence was accepted as reconciliation", e)
		}
		p = f.workspace().Payouts[0]
		if p.ID != id || p.Status != Paid || !p.RequiresReconciliation || p.SettlementReference != settlement {
			t.Fatal("exact contradictory replay replaced settled state", p)
		}
		var receipts, anomalies int
		if e := pool.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM fulfillment.franchise_payout_receipts WHERE payout_id=$1),
			(SELECT count(*) FROM fulfillment.franchise_payout_anomalies WHERE payout_id=$1 AND reason='TERMINAL_CHANGED')`,
			id).Scan(&receipts, &anomalies); e != nil || receipts != 2 || anomalies != 1 {
			t.Fatal("exact contradiction duplicated durable evidence", receipts, anomalies, e)
		}

		f.provider.mu.Lock()
		r.Status = "SUCCEEDED"
		r.Sequence = 3
		r.ReceiptID = "receipt-" + id + "-3"
		r.SettlementReference = settlement
		f.provider.receipts[id] = r
		f.provider.statusError = true
		f.provider.mu.Unlock()
		f.apply(RetryPayout, id, RevisionCommand{PayoutID: id, ExpectedRevision: p.Revision})
		if _, e := f.service.RunOnce(ctx); !errors.Is(e, ErrUnavailable) {
			t.Fatal("provider lookup outage did not leave an uncertain recheck", e)
		}
		if a := f.account(); a.PaidMinor != 100000 || a.AvailableMinor != 0 || !a.RequiresReconciliation {
			t.Fatal("provider lookup outage lifted the reconciliation hold", a)
		}
		f.provider.mu.Lock()
		f.provider.statusError = false
		f.provider.mu.Unlock()
		f.advance(2 * time.Minute)
		if _, e := f.service.RunOnce(ctx); e != nil {
			t.Fatal(e)
		}
		p = f.workspace().Payouts[0]
		if p.Status != Paid || p.RequiresReconciliation || p.SettlementReference != settlement {
			t.Fatal("consistent authenticated settlement did not resolve reconciliation", p)
		}
		if a := f.account(); a.PaidMinor != 100000 || a.AvailableMinor != 75000 || a.RequiresReconciliation {
			t.Fatal("reconciled cash or available entitlement diverged", a)
		}
		if submits, effects, _ := f.provider.counts(); submits != 1 || effects != 1 {
			t.Fatal("a recheck submitted another transfer", submits, effects)
		}
	})

	t.Run("accepted-and-pending-are-not-paid-and-only-final-failure-releases", func(t *testing.T) {
		for _, initial := range []string{"PENDING", "FAILED"} {
			t.Run(initial, func(t *testing.T) {
				f := newFixture(t, ctx, pool, restricted)
				f.provider.initialStatus = initial
				id, _ := f.request(175000)
				if _, e := f.service.RunOnce(ctx); e != nil {
					t.Fatal(e)
				}
				p := f.workspace().Payouts[0]
				a := f.account()
				if p.Status == Paid || a.PaidMinor != 0 || p.SettlementReference != "" {
					t.Fatal("acceptance was treated as bank settlement", p, a)
				}
				if initial == "FAILED" {
					if p.Status != Failed || a.ReservedMinor != 0 || a.AvailableMinor != 175000 {
						t.Fatal("verified final failure did not release funds", p, a)
					}
				} else {
					if p.Status != Pending || a.ReservedMinor != 175000 || a.AvailableMinor != 0 {
						t.Fatal("pending transfer released funds", p, a)
					}
					f.provider.mu.Lock()
					r := f.provider.receipts[id]
					r.Status = "SUCCEEDED"
					r.Sequence = 2
					r.ReceiptID = "receipt-" + id + "-2"
					r.SettlementReference = "settlement-" + id
					f.provider.receipts[id] = r
					f.provider.mu.Unlock()
					f.advance(2 * time.Minute)
					if _, e := f.service.RunOnce(ctx); e != nil {
						t.Fatal(e)
					}
					if a = f.account(); a.PaidMinor != 175000 || a.ReservedMinor != 0 {
						t.Fatal(a)
					}
					var receipts int
					if e := pool.QueryRow(ctx, `SELECT count(*) FROM fulfillment.franchise_payout_receipts WHERE payout_id=$1`, id).Scan(&receipts); e != nil || receipts != 2 {
						t.Fatal("immutable receipt history missing", receipts, e)
					}
				}
			})
		}
	})

	t.Run("lookup-outage-keeps-reservation-and-recovers-before-first-submit", func(t *testing.T) {
		f := newFixture(t, ctx, pool, restricted)
		f.provider.statusError = true
		f.request(175000)
		if _, e := f.service.RunOnce(ctx); !errors.Is(e, ErrUnavailable) {
			t.Fatal(e)
		}
		if submits, effects, _ := f.provider.counts(); submits != 0 || effects != 0 {
			t.Fatal("lookup outage initialized transfer", submits, effects)
		}
		if a := f.account(); a.ReservedMinor != 175000 || a.PaidMinor != 0 || a.AvailableMinor != 0 {
			t.Fatal(a)
		}
		f.provider.mu.Lock()
		f.provider.statusError = false
		f.provider.mu.Unlock()
		f.advance(2 * time.Minute)
		if _, e := f.service.RunOnce(ctx); e != nil {
			t.Fatal(e)
		}
		if submits, effects, _ := f.provider.counts(); submits != 1 || effects != 1 {
			t.Fatal(submits, effects)
		}
	})

	t.Run("late-success-after-final-failure-exposes-real-cash-debt", func(t *testing.T) {
		f := newFixture(t, ctx, pool, restricted)
		f.provider.initialStatus = "FAILED"
		oldID, _ := f.request(175000)
		if _, e := f.service.RunOnce(ctx); e != nil {
			t.Fatal(e)
		}
		f.provider.mu.Lock()
		f.provider.initialStatus = "SUCCEEDED"
		f.provider.mu.Unlock()
		f.request(175000)
		if _, e := f.service.RunOnce(ctx); e != nil {
			t.Fatal(e)
		}
		w := f.workspace()
		var prior Payout
		for _, p := range w.Payouts {
			if p.ID == oldID {
				prior = p
			}
		}
		if prior.Status != Failed || !prior.CanRetry {
			t.Fatal(prior)
		}
		f.provider.mu.Lock()
		r := f.provider.receipts[oldID]
		r.Status = "SUCCEEDED"
		r.Sequence = 2
		r.ReceiptID = "receipt-" + oldID + "-2"
		r.SettlementReference = "late-settlement-" + oldID
		f.provider.receipts[oldID] = r
		f.provider.mu.Unlock()
		f.apply(RetryPayout, oldID, RevisionCommand{PayoutID: oldID, ExpectedRevision: prior.Revision})
		if _, e := f.service.RunOnce(ctx); e != nil {
			t.Fatal(e)
		}
		if a := f.account(); a.PaidMinor != 350000 || a.DebtMinor != 175000 || a.AvailableMinor != 0 || !a.RequiresReconciliation {
			t.Fatal("provider contradiction hid actual cash debt", a)
		}
		if submits, _, _ := f.provider.counts(); submits != 2 {
			t.Fatal("terminal recheck resubmitted bank transfer", submits)
		}
	})

	t.Run("global-provider-and-receipt-reference-reuse-is-not-payment-proof", func(t *testing.T) {
		for _, kind := range []string{"provider", "receipt"} {
			t.Run(kind, func(t *testing.T) {
				f := newFixture(t, ctx, pool, restricted)
				firstID, _ := f.request(100000)
				if _, e := f.service.RunOnce(ctx); e != nil {
					t.Fatal(e)
				}
				f.provider.mu.Lock()
				first := f.provider.receipts[firstID]
				if kind == "provider" {
					f.provider.reuseProviderReference = first.ProviderReference
				} else {
					f.provider.reuseReceiptID = first.ReceiptID
				}
				f.provider.mu.Unlock()
				secondID, _ := f.request(75000)
				if _, e := f.service.RunOnce(ctx); !errors.Is(e, ErrUnverified) {
					t.Fatal("reused global proof accepted", e)
				}
				for _, p := range f.workspace().Payouts {
					if p.ID == secondID && (p.Status != Review || !p.RequiresReconciliation || p.CanCancel) {
						t.Fatal(p)
					}
				}
				if a := f.account(); a.PaidMinor != 100000 || a.ReservedMinor != 75000 || a.AvailableMinor != 0 || !a.RequiresReconciliation {
					t.Fatal(a)
				}
			})
		}
	})

	t.Run("provider-configuration-and-injected-success-fail-closed", func(t *testing.T) {
		f := newFixture(t, ctx, pool, restricted)
		unconfigured, _ := NewService(restricted, nil, f.now)
		if e := unconfigured.Ready(ctx); e != nil {
			t.Fatal(e)
		}
		w, e := unconfigured.Workspace(ctx, f.a.TenantID, "IN")
		if e != nil || w.ProviderConfigured {
			t.Fatal(w, e)
		}
		input := Request{HolderID: f.holder, BankReference: f.bank, AmountMinor: 1000, Currency: "INR"}
		raw, _ := json.Marshal(input)
		if e = unconfigured.Apply(ctx, f.auth(), RequestPayout, uuid.NewString(), raw); !errors.Is(e, ErrUnavailable) {
			t.Fatal(e)
		}
		for _, extra := range []string{`,"success":true}`, `,"provider_reference":"manual-paid"}`, `,"destination_reference":"manual-beneficiary"}`} {
			injected := append(append([]byte{}, raw[:len(raw)-1]...), []byte(extra)...)
			if e = f.service.Apply(ctx, f.auth(), RequestPayout, uuid.NewString(), injected); !errors.Is(e, ErrInvalid) {
				t.Fatal("operator proof injection accepted", e)
			}
		}
		id, _ := f.request(1000)
		raw, _ = json.Marshal(input)
		if e = f.service.Apply(ctx, f.auth(), RequestPayout, id, raw); !errors.Is(e, ErrConflict) {
			t.Fatal("different approved command reused payout target", e)
		}
		public, _ := json.Marshal(f.workspace())
		if strings.Contains(string(public), "beneficiary-verified-001") || strings.Contains(string(public), "verification-provider-001") {
			t.Fatal("private beneficiary tokens leaked")
		}
	})

	t.Run("reversal-before-dispatch-prevents-bank-effect-and-remains-cancellable", func(t *testing.T) {
		f := newFixture(t, ctx, pool, restricted)
		id, _ := f.request(175000)
		f.reverse()
		if _, e := f.service.RunOnce(ctx); e != nil {
			t.Fatal(e)
		}
		w := f.workspace()
		if w.Payouts[0].Status != Review || !w.Payouts[0].CanCancel {
			t.Fatal(w.Payouts[0])
		}
		if submits, effects, statuses := f.provider.counts(); submits != 0 || effects != 0 || statuses != 0 {
			t.Fatal("reversed funds reached provider", submits, effects, statuses)
		}
		f.apply(CancelPayout, id, RevisionCommand{PayoutID: id, ExpectedRevision: w.Payouts[0].Revision})
		if a := f.account(); a.ReservedMinor != 0 || a.PaidMinor != 0 || a.DebtMinor != 0 {
			t.Fatal(a)
		}
	})

	t.Run("signed-correlations-cannot-pay-the-wrong-amount-and-recheck-recovers", func(t *testing.T) {
		f := newFixture(t, ctx, pool, restricted)
		f.provider.wrong = true
		id, _ := f.request(175000)
		if _, e := f.service.RunOnce(ctx); !errors.Is(e, ErrUnverified) {
			t.Fatal(e)
		}
		w := f.workspace()
		if w.Payouts[0].Status != Review || w.Payouts[0].CanCancel || !w.Payouts[0].CanRetry || !w.Payouts[0].RequiresReconciliation {
			t.Fatal(w.Payouts[0])
		}
		if a := f.account(); a.PaidMinor != 0 || a.ReservedMinor != 175000 {
			t.Fatal(a)
		}
		f.provider.mu.Lock()
		f.provider.wrong = false
		f.provider.mu.Unlock()
		f.apply(RetryPayout, id, RevisionCommand{PayoutID: id, ExpectedRevision: w.Payouts[0].Revision})
		if _, e := f.service.RunOnce(ctx); e != nil {
			t.Fatal(e)
		}
		if a := f.account(); a.PaidMinor != 175000 || a.ReservedMinor != 0 {
			t.Fatal(a)
		}
		if submits, effects, _ := f.provider.counts(); submits != 1 || effects != 1 {
			t.Fatal(submits, effects)
		}
	})

	t.Run("expired-worker-lease-polls-accepted-transfer-without-another-submit", func(t *testing.T) {
		f := newFixture(t, ctx, pool, restricted)
		f.provider.block = make(chan struct{})
		f.provider.submitted = make(chan struct{})
		f.request(175000)
		result := make(chan error, 1)
		go func() { _, e := f.service.RunOnce(ctx); result <- e }()
		select {
		case <-f.provider.submitted:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		f.advance(2 * time.Minute)
		restarted, _ := NewService(restricted, f.provider, f.now)
		if _, e := restarted.RunOnce(ctx); e != nil {
			t.Fatal(e)
		}
		close(f.provider.block)
		if e := <-result; e != nil {
			t.Fatal(e)
		}
		if submits, effects, _ := f.provider.counts(); submits != 1 || effects != 1 {
			t.Fatal("lease expiry duplicated transfer", submits, effects)
		}
		if a := f.account(); a.PaidMinor != 175000 {
			t.Fatal(a)
		}
	})

	t.Run("revoked-holder-and-changed-bank-token-fail-before-dispatch", func(t *testing.T) {
		for _, change := range []string{"disabled", "destination", "provider-proof", "registered", "rejected"} {
			t.Run(change, func(t *testing.T) {
				f := newFixture(t, ctx, pool, restricted)
				f.request(175000)
				switch change {
				case "disabled":
					_, err = pool.Exec(ctx, `UPDATE identity.identities SET disabled_at=$2 WHERE id=$1`, f.holder, f.now())
				case "destination":
					_, err = pool.Exec(ctx, `UPDATE bankverification.sessions SET destination_reference='changed-beneficiary' WHERE tenant_id=$1 AND subject_id=$2`, f.a.TenantID, f.holder)
				case "provider-proof":
					f.provider.proofWrong = true
				case "registered", "rejected":
					lifecycle, _ := participants.NewService(restricted, f.now)
					apply := func(action string, payload any) {
						t.Helper()
						raw, _ := json.Marshal(payload)
						a := participants.Authorization{TenantID: f.a.TenantID, Country: f.a.Country, ChangeID: uuid.NewString(), RequestedBy: f.a.RequestedBy, ApprovedBy: f.a.ApprovedBy, Reason: f.a.Reason}
						if e := lifecycle.Apply(ctx, a, action, f.holder, raw); e != nil {
							t.Fatal(e)
						}
					}
					apply(participants.Register, participants.Input{IdentityID: f.holder, Roles: []string{participants.Roles[0]}, PrimaryRole: participants.Roles[0]})
					if change == "rejected" {
						apply(participants.SetStatus, participants.StatusInput{IdentityID: f.holder, ExpectedRevision: 1, Status: participants.Rejected})
					}
				}
				if err != nil {
					t.Fatal(err)
				}
				if _, e := f.service.RunOnce(ctx); !errors.Is(e, ErrUnverified) {
					t.Fatal(e)
				}
				if submits, effects, statuses := f.provider.counts(); submits != 0 || effects != 0 || statuses != 0 {
					t.Fatal("unverified destination sent money", submits, effects, statuses)
				}
			})
		}
	})
	for _, migration := range all {
		if migration.Service != "fulfillment" || migration.Version != 15 {
			continue
		}
		tx, e := pool.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		// Migration 19 adds a read-only cross-engine registry over these tables.
		// Remove that later dependency inside this rolled-back test transaction;
		// the already-applied migration 15 must remain byte-for-byte unchanged.
		if _, e = tx.Exec(ctx, `DROP VIEW IF EXISTS fulfillment.payout_provider_reference_registry`); e != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(e)
		}
		if _, e = tx.Exec(ctx, migration.Down); e == nil {
			_, e = tx.Exec(ctx, migration.Up)
		}
		_ = tx.Rollback(ctx)
		if e != nil {
			t.Fatalf("verified payout migration rollback/upgrade: %v", e)
		}
	}
}
