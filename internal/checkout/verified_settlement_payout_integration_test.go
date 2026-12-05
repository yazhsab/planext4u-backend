//go:build integration

package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/franchisepayout"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/settlementsource"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type settlementBridge struct {
	mu                                                          sync.Mutex
	secret                                                      []byte
	values                                                      map[string]fulfillment.PayoutReceipt
	submits, effects, statuses, proofs                          int
	drop, statusDown, wrongRole, wrongAmount                    bool
	initialStatus, reuseProvider, reuseReceipt, reuseSettlement string
	started, release                                            chan struct{}
}

func (b *settlementBridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var result any
	status := http.StatusOK
	if r.Header.Get("Authorization") != "Bearer synthetic-settlement-token" {
		w.WriteHeader(401)
		return
	}
	if r.URL.Path == "/v1/settlement-payout-destinations/verify" {
		var d fulfillment.PayoutDestination
		if json.NewDecoder(r.Body).Decode(&d) != nil {
			w.WriteHeader(400)
			return
		}
		b.mu.Lock()
		b.proofs++
		wrong := b.wrongRole
		b.mu.Unlock()
		proof := fulfillment.PayoutDestinationProof{PayoutDestination: d, Verified: true, NameMatched: true, HolderName: d.ExpectedHolderName}
		if wrong {
			proof.ApplicationRole = "RIDER"
		}
		result = proof
	} else {
		var transfer fulfillment.PayoutTransfer
		if json.NewDecoder(r.Body).Decode(&transfer) != nil {
			w.WriteHeader(400)
			return
		}
		b.mu.Lock()
		switch r.URL.Path {
		case "/v1/settlement-payouts/lookup":
			b.statuses++
			if b.statusDown {
				b.mu.Unlock()
				w.WriteHeader(503)
				return
			}
			stored, ok := b.values[transfer.PayoutID]
			if ok {
				result = stored
			} else {
				result = fulfillment.PayoutReceipt{PayoutTransfer: transfer, Status: "NOT_FOUND"}
			}
		case "/v1/settlement-payouts":
			b.submits++
			stored, ok := b.values[transfer.PayoutID]
			if !ok {
				state := b.initialStatus
				if state == "" {
					state = "SUCCEEDED"
				}
				stored = fulfillment.PayoutReceipt{PayoutTransfer: transfer, ProviderReference: "transfer-" + transfer.PayoutID, ReceiptID: "receipt-" + transfer.PayoutID, Status: state, Sequence: 1}
				if state == "SUCCEEDED" {
					stored.SettlementReference = "settlement-" + transfer.PayoutID
				}
				if b.wrongAmount {
					stored.AmountMinor++
				}
				if b.reuseProvider != "" {
					stored.ProviderReference = b.reuseProvider
				}
				if b.reuseReceipt != "" {
					stored.ReceiptID = b.reuseReceipt
				}
				if b.reuseSettlement != "" {
					stored.SettlementReference = b.reuseSettlement
				}
				b.values[transfer.PayoutID] = stored
				b.effects++
			}
			result = stored
			drop, started, release := b.drop, b.started, b.release
			b.drop = false
			b.started = nil
			b.mu.Unlock()
			if started != nil {
				close(started)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			if drop {
				w.WriteHeader(503)
				return
			}
			goto respond
		default:
			b.mu.Unlock()
			w.WriteHeader(404)
			return
		}
		b.mu.Unlock()
	}
respond:
	raw, _ := json.Marshal(result)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-P4U-Receipt-Signature", franchisepayout.ReceiptSignature(b.secret, r.Header.Get("X-P4U-Request-Nonce"), r.Method, r.URL.Path, status, raw))
	w.WriteHeader(status)
	w.Write(raw)
}
func (b *settlementBridge) counts() (int, int, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.submits, b.effects, b.statuses
}

type verifiedSettlementFixture struct {
	t                    *testing.T
	ctx                  context.Context
	f                    *pgPlaceFixture
	pool, runtime, admin *pgxpool.Pool
	service, governance  *fulfillment.PostgresService
	provider             fulfillment.PayoutProvider
	bridge               *settlementBridge
	owner, finance       fulfillment.Actor
	auth                 fulfillment.PayoutAuthorization
	entry                fulfillment.LedgerEntry
	completed            order.Order
}

func newVerifiedSettlementFixture(t *testing.T, ctx context.Context, pool, runtime, admin *pgxpool.Pool) *verifiedSettlementFixture {
	t.Helper()
	f := newPGPlaceFixture(t, pool)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = pool.Exec(cleanup, `UPDATE fulfillment.settlement_payout_transfers SET next_attempt_at='infinity' WHERE tenant_id=$1`, f.scope.TenantID)
	})
	installQcommerceFixture(t, ctx, f)
	cash, _ := walletcash.NewService(pool, f.payments, f.clock)
	cash.SetPayerResolver(func(context.Context, walletcash.Scope) (payment.Payer, error) {
		return payment.Payer{Name: "Synthetic customer"}, nil
	})
	f.service.deps.CashWallet = cash
	topup, _, err := cash.CreateTopup(ctx, cashScope(f.scope), "verified-payout-cash-funding", walletcash.TopupRequest{AmountMinor: 3000, Currency: "INR", PaymentMethod: payment.MethodRazorpay})
	if err != nil || topup.Payment == nil {
		t.Fatal(err)
	}
	f.capture(t, *topup.Payment)
	funded, _ := f.payments.Get(paymentScope(f.scope), topup.Payment.ID)
	if err = cash.ApplyProviderOutcome(ctx, funded); err != nil {
		t.Fatal(err)
	}
	quote, _, err := f.service.Quote(ctx, f.scope, "verified-payout-source-quote", QuoteRequest{CartRevision: 1, AddressID: f.quote.Address.ID, DeliverySlot: f.quote.Delivery.ID, WalletPoints: 400, CashWalletMinor: 3000})
	if err != nil {
		t.Fatal(err)
	}
	placed, _, err := f.service.Place(ctx, f.scope, f.key, quote.ID, payment.MethodRazorpay)
	if err != nil {
		t.Fatal(err)
	}
	f.capture(t, placed.Payment)
	paid, _ := f.payments.Get(paymentScope(f.scope), placed.Payment.ID)
	if err = f.service.ApplyProviderOutcome(ctx, "verified-payout-source-capture", paid); err != nil {
		t.Fatal(err)
	}
	current, err := f.orders.Get(orderScope(f.scope), placed.Order.ID)
	if err != nil {
		t.Fatal(err)
	}
	current = completeCashOrder(t, f, current)
	vendor := current.Snapshot.Lines[0].VendorID
	reference := "bankref_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err = pool.Exec(ctx, `UPDATE supply.vendor_applications SET bank_reference=$3,bank_holder_name='Verified Vendor',bank_status='VERIFIED' WHERE tenant_id=$1 AND vendor_identity_id=$2`, f.scope.TenantID, vendor, reference); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO bankverification.sessions(id,tenant_id,country,subject_id,application_role,reference,expected_name,provider_id,status,expires_at,updated_at,revision,destination_reference) VALUES($1,$2,'IN',$3,'VENDOR',$4,'Verified Vendor','provider-verification-001','VERIFIED',$5,$6,1,'beneficiary-verified-vendor')`, uuid.NewString(), f.scope.TenantID, vendor, reference, f.clock().Add(24*time.Hour), f.clock()); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO fulfillment.policies(tenant_id,country,version,offer_ttl_seconds,location_ttl_seconds,chat_after_delivery_seconds,settlement_cooling_seconds,commission_basis_points,tax_basis_points,updated_at) VALUES($1,'IN','approved-original-policy',60,60,600,0,1000,1800,$2)`, f.scope.TenantID, f.clock()); err != nil {
		t.Fatal(err)
	}
	bridge := &settlementBridge{secret: []byte(strings.Repeat("synthetic-payout-authentication", 2)), values: map[string]fulfillment.PayoutReceipt{}}
	server := httptest.NewServer(bridge)
	t.Cleanup(server.Close)
	base, _ := url.Parse(server.URL)
	provider, err := fulfillment.NewSettlementHTTPProvider(fulfillment.SettlementHTTPProviderConfig{BaseURL: base, Token: "synthetic-settlement-token", HMACSecret: bridge.secret, Timeout: 5 * time.Second, Development: true})
	if err != nil {
		t.Fatal(err)
	}
	service, _ := fulfillment.NewPostgresService(runtime, f.clock)
	service.SetPayoutProvider(provider)
	service.SetPayoutFundingValidator(settlementsource.Validate)
	gov, _ := fulfillment.NewPostgresService(admin, f.clock)
	gov.SetPayoutProvider(provider)
	gov.SetPayoutFundingValidator(settlementsource.Validate)
	for _, configured := range []*fulfillment.PostgresService{service, gov} {
		if err := configured.PayoutReady(ctx); err != nil {
			t.Fatal("source authority readiness/grants missing", err)
		}
	}
	worker := fulfillment.Actor{TenantID: f.scope.TenantID, Country: "IN", Subject: uuid.NewString(), Roles: []string{"SETTLEMENT_WORKER"}}
	entry, err := service.SeedOrderSettlement(worker, vendor, current.ID, "VENDOR_ORDER_SETTLEMENT", vendor, current.Snapshot)
	if err != nil || entry.Net.AmountMinor != 18000 {
		t.Fatal("actual source producer failed", entry, err)
	}
	return &verifiedSettlementFixture{t: t, ctx: ctx, f: f, pool: pool, runtime: runtime, admin: admin, service: service, governance: gov, provider: provider, bridge: bridge, owner: fulfillment.Actor{TenantID: f.scope.TenantID, Country: "IN", Subject: vendor, Roles: []string{"VENDOR"}}, finance: fulfillment.Actor{TenantID: f.scope.TenantID, Country: "IN", Subject: uuid.NewString(), Roles: []string{"FINANCE"}, MFAVerified: true}, auth: fulfillment.PayoutAuthorization{TenantID: f.scope.TenantID, Country: "IN", RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Independent verified supplier payout approval"}, entry: entry, completed: current}
}
func (f *verifiedSettlementFixture) request(key string) (fulfillment.Payout, bool, error) {
	return f.service.RequestPayoutForRole(f.owner, key, "VENDOR", []string{f.entry.ID})
}
func (f *verifiedSettlementFixture) payout(id string) fulfillment.Payout {
	f.t.Helper()
	p, e := f.service.GetPayout(f.ctx, f.owner.TenantID, "IN", id)
	if e != nil {
		f.t.Fatal(e)
	}
	return p
}
func (f *verifiedSettlementFixture) govern(action string, p fulfillment.Payout) {
	f.t.Helper()
	a := f.auth
	a.ChangeID = uuid.NewString()
	raw, _ := json.Marshal(fulfillment.PayoutRevisionInput{PayoutID: p.ID, ExpectedRevision: p.Revision})
	if e := f.governance.ApplyPayout(f.ctx, a, action, p.ID, raw); e != nil {
		f.t.Fatal(action, e)
	}
}

func (f *verifiedSettlementFixture) approved() fulfillment.Payout {
	f.t.Helper()
	p, _, err := f.request("verified-source-payout")
	if err != nil {
		f.t.Fatal(err)
	}
	f.govern("APPROVE_PAYOUT", p)
	return f.payout(p.ID)
}
func (f *verifiedSettlementFixture) run() error {
	f.t.Helper()
	did, err := f.service.RunPayoutOnce(f.ctx)
	if !did {
		f.t.Fatal("due payout was not processed", err)
	}
	return err
}
func (f *verifiedSettlementFixture) claims(id string) int {
	f.t.Helper()
	var count int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM fulfillment.payout_entry_claims WHERE payout_id=$1`, id).Scan(&count); err != nil {
		f.t.Fatal(err)
	}
	return count
}
func (f *verifiedSettlementFixture) nextReceipt(id, state string) {
	f.bridge.mu.Lock()
	defer f.bridge.mu.Unlock()
	r := f.bridge.values[id]
	r.Sequence++
	r.ReceiptID = "receipt-" + uuid.NewString()
	r.Status = state
	if state == "SUCCEEDED" {
		r.SettlementReference = "settlement-" + id
	} else {
		r.SettlementReference = ""
	}
	f.bridge.values[id] = r
	f.f.advance(2 * time.Minute)
}

func TestPostgresVerifiedSettlementPayoutRecoverySourceRefundReplayAndBankScope(t *testing.T) {
	raw := os.Getenv("SETTLEMENT_PAYOUT_DATABASE_TEST_URL")
	if raw == "" {
		t.Skip("SETTLEMENT_PAYOUT_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	all, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	connection, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(connection.Conn())
	err = runner.Up(ctx, all, "all")
	connection.Release()
	if err != nil {
		t.Fatal(err)
	}
	restricted := func(role string) *pgxpool.Pool {
		cfg, e := pgxpool.ParseConfig(raw)
		if e != nil {
			t.Fatal(e)
		}
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error { _, e := c.Exec(ctx, "SET ROLE "+role); return e }
		p, e := pgxpool.NewWithConfig(ctx, cfg)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(p.Close)
		return p
	}
	runtime, admin := restricted("planext4u_fulfillment_runtime"), restricted("planext4u_admin_runtime")
	t.Run("cross-engine-provider-receipt-and-bank-reference-reuse", func(t *testing.T) {
		runCrossEngineReferenceCases(t, func(t *testing.T) *verifiedSettlementFixture {
			return newVerifiedSettlementFixture(t, ctx, pool, runtime, admin)
		})
	})
	t.Run("real-source-credit-concurrent-reservation-lost-ack-and-restart", func(t *testing.T) {
		f := newVerifiedSettlementFixture(t, ctx, pool, runtime, admin)
		ledger, e := f.service.LedgerForRole(f.owner, f.owner.Subject, "VENDOR")
		if e != nil || len(ledger) != 1 || !ledger[0].PayoutEligible {
			t.Fatal("verified source eligibility not presented", ledger, e)
		}
		type result struct {
			p      fulfillment.Payout
			replay bool
			err    error
		}
		results := make(chan result, 12)
		for range 12 {
			go func() { p, replay, e := f.request("same-durable-request-key"); results <- result{p, replay, e} }()
		}
		var payout fulfillment.Payout
		created := 0
		for range 12 {
			r := <-results
			if r.err != nil {
				t.Fatal(r.err)
			}
			if payout.ID != "" && payout.ID != r.p.ID {
				t.Fatal("idempotent request duplicated")
			}
			payout = r.p
			if !r.replay {
				created++
			}
		}
		if created != 1 {
			t.Fatal("multiple reservations", created)
		}
		if _, _, e = f.request("different-request-must-not-double-spend"); !errors.Is(e, fulfillment.ErrConflict) {
			t.Fatal("same earned credit reserved twice", e)
		}
		if _, _, e = f.service.ExecutePayout(f.finance, "operator-bool-must-fail", payout.ID, payout.Revision, "invented-provider-reference", true); !errors.Is(e, fulfillment.ErrPayoutAuthority) {
			t.Fatal("operator could establish paid cash", e)
		}
		f.govern("APPROVE_PAYOUT", payout)
		f.bridge.mu.Lock()
		f.bridge.drop = true
		f.bridge.mu.Unlock()
		if did, e := f.service.RunPayoutOnce(ctx); !did || !errors.Is(e, fulfillment.ErrPayoutUnavailable) {
			t.Fatal("lost ACK was not ambiguous", did, e)
		}
		pending := f.payout(payout.ID)
		if pending.Status != fulfillment.PayoutUnknown || pending.VerifiedPaidMinor != 0 || pending.CanCancel {
			t.Fatal("ambiguous cash was released or called paid", pending)
		}
		f.f.advance(2 * time.Minute)
		restarted, _ := fulfillment.NewPostgresService(runtime, f.f.clock)
		restarted.SetPayoutProvider(f.provider)
		restarted.SetPayoutFundingValidator(settlementsource.Validate)
		if did, e := restarted.RunPayoutOnce(ctx); !did || e != nil {
			t.Fatal("new process did not recover signed status", did, e)
		}
		paid := f.payout(payout.ID)
		if paid.Status != fulfillment.PayoutPaid || paid.VerifiedPaidMinor != 18000 || paid.SettlementReference == "" {
			t.Fatal("cash lacked verified receipt", paid)
		}
		if submits, effects, _ := f.bridge.counts(); submits != 1 || effects != 1 {
			t.Fatal("restart repeated bank effect", submits, effects)
		}
		reconciliation, e := f.governance.Reconcile(f.finance, f.owner.Subject)
		if e != nil || reconciliation.PaidMinor != 18000 || reconciliation.FundingShortfallMinor != 0 || reconciliation.RequiresReconciliation {
			t.Fatal(reconciliation, e)
		}
		// A later source refund changes funding, never the already confirmed cash.
		var debitID, sourceReference string
		if e = pool.QueryRow(ctx, `SELECT id::text,source_reference FROM wallet.ledger_entries WHERE tenant_id=$1 AND country='IN' AND customer_identity_id=$2 AND entry_type='DEBIT'`, f.owner.TenantID, f.f.scope.CustomerID).Scan(&debitID, &sourceReference); e != nil {
			t.Fatal(e)
		}
		if _, _, e = f.f.points.ReverseDebit(walletScope(f.f.scope), "payout-return-original-tender", debitID, sourceReference); e != nil {
			t.Fatal(e)
		}
		reconciliation, e = f.governance.Reconcile(f.finance, f.owner.Subject)
		if e != nil || reconciliation.PaidMinor != 18000 || reconciliation.FundingShortfallMinor != 18000 || !reconciliation.RequiresReconciliation {
			t.Fatal("source reversal erased cash or hid shortfall", reconciliation, e)
		}
		if p := f.payout(payout.ID); p.VerifiedPaidMinor != 18000 {
			t.Fatal(p)
		}
	})
	t.Run("pending-is-not-cash-and-immutable-paid-survives-provider-contradiction", func(t *testing.T) {
		f := newVerifiedSettlementFixture(t, ctx, pool, runtime, admin)
		p := f.approved()
		f.bridge.initialStatus = "PENDING"
		if err := f.run(); err != nil {
			t.Fatal(err)
		}
		if v := f.payout(p.ID); v.Status != fulfillment.PayoutPending || v.VerifiedPaidMinor != 0 || v.CanCancel || f.claims(p.ID) != 1 {
			t.Fatal(v)
		}
		f.nextReceipt(p.ID, "SUCCEEDED")
		if err := f.run(); err != nil {
			t.Fatal(err)
		}
		paid := f.payout(p.ID)
		if paid.Status != fulfillment.PayoutPaid || paid.VerifiedPaidMinor != 18000 {
			t.Fatal(paid)
		}
		f.nextReceipt(p.ID, "FAILED")
		f.govern("RETRY_PAYOUT", paid)
		if err := f.run(); err != nil {
			t.Fatal(err)
		}
		if v := f.payout(p.ID); v.Status != fulfillment.PayoutPaid || v.VerifiedPaidMinor != 18000 || !v.RequiresReconciliation || f.claims(p.ID) != 1 {
			t.Fatal("contradiction erased cash", v)
		}
		if submits, _, _ := f.bridge.counts(); submits != 1 {
			t.Fatal("status polling resubmitted", submits)
		}
	})
	t.Run("authenticated-final-failure-releases-only-claims-and-late-cash-is-reconciliation", func(t *testing.T) {
		f := newVerifiedSettlementFixture(t, ctx, pool, runtime, admin)
		p := f.approved()
		f.bridge.initialStatus = "FAILED"
		if err := f.run(); err != nil {
			t.Fatal(err)
		}
		failed := f.payout(p.ID)
		if failed.Status != fulfillment.PayoutFailed || failed.VerifiedPaidMinor != 0 || f.claims(p.ID) != 0 {
			t.Fatal(failed)
		}
		second, _, err := f.request("final-failure-reissue")
		if err != nil {
			t.Fatal("proven failure left credit permanently reserved", err)
		}
		f.nextReceipt(p.ID, "SUCCEEDED")
		f.govern("RETRY_PAYOUT", failed)
		if err := f.run(); err != nil {
			t.Fatal(err)
		}
		if v := f.payout(p.ID); v.VerifiedPaidMinor != 18000 || !v.RequiresReconciliation {
			t.Fatal("late contradictory bank cash hidden", v)
		}
		// The replacement has never been dispatched and may still be cancelled.
		f.govern("CANCEL_PAYOUT", second)
		if v := f.payout(second.ID); v.Status != fulfillment.PayoutCancelled || v.VerifiedPaidMinor != 0 {
			t.Fatal(v)
		}
	})
	t.Run("provider-outage-before-submit-retains-reservation-and-recovers-same-id", func(t *testing.T) {
		f := newVerifiedSettlementFixture(t, ctx, pool, runtime, admin)
		p := f.approved()
		f.bridge.statusDown = true
		if err := f.run(); !errors.Is(err, fulfillment.ErrPayoutUnavailable) {
			t.Fatal(err)
		}
		if v := f.payout(p.ID); v.Status != fulfillment.PayoutUnknown || v.CanCancel || f.claims(p.ID) != 1 {
			t.Fatal(v)
		}
		if submits, _, _ := f.bridge.counts(); submits != 0 {
			t.Fatal(submits)
		}
		f.bridge.mu.Lock()
		f.bridge.statusDown = false
		f.bridge.mu.Unlock()
		f.f.advance(2 * time.Minute)
		if err := f.run(); err != nil {
			t.Fatal(err)
		}
		if v := f.payout(p.ID); v.VerifiedPaidMinor != 18000 {
			t.Fatal(v)
		}
		if submits, effects, _ := f.bridge.counts(); submits != 1 || effects != 1 {
			t.Fatal(submits, effects)
		}
	})
	t.Run("fresh-destination-and-current-holder-authority-block-dispatch", func(t *testing.T) {
		for _, change := range []string{"destination", "disabled", "signed-wrong-role"} {
			t.Run(change, func(t *testing.T) {
				f := newVerifiedSettlementFixture(t, ctx, pool, runtime, admin)
				p := f.approved()
				var err error
				switch change {
				case "destination":
					_, err = pool.Exec(ctx, `UPDATE bankverification.sessions SET destination_reference='changed-beneficiary' WHERE tenant_id=$1 AND subject_id=$2`, f.owner.TenantID, f.owner.Subject)
				case "disabled":
					_, err = pool.Exec(ctx, `UPDATE identity.identities SET disabled_at=$3 WHERE tenant_id=$1 AND id=$2`, f.owner.TenantID, f.owner.Subject, f.f.clock())
				case "signed-wrong-role":
					f.bridge.wrongRole = true
				}
				if err != nil {
					t.Fatal(err)
				}
				if err = f.run(); err == nil {
					t.Fatal("revoked or miscorrelated destination dispatched")
				}
				if submits, _, _ := f.bridge.counts(); submits != 0 {
					t.Fatal(submits)
				}
				if v := f.payout(p.ID); v.VerifiedPaidMinor != 0 || v.Status != fulfillment.PayoutReview {
					t.Fatal(v)
				}
				f.govern("CANCEL_PAYOUT", f.payout(p.ID))
				if f.claims(p.ID) != 0 {
					t.Fatal("safe cancellation did not release claim")
				}
			})
		}
	})
	t.Run("signed-wrong-amount-never-establishes-paid-or-releases-claim", func(t *testing.T) {
		f := newVerifiedSettlementFixture(t, ctx, pool, runtime, admin)
		p := f.approved()
		f.bridge.wrongAmount = true
		if err := f.run(); !errors.Is(err, fulfillment.ErrPayoutAuthority) {
			t.Fatal(err)
		}
		if v := f.payout(p.ID); v.VerifiedPaidMinor != 0 || v.Status != fulfillment.PayoutReview || v.CanCancel || f.claims(p.ID) != 1 {
			t.Fatal(v)
		}
	})
	t.Run("scope-governance-provider-configuration-and-immutable-credit-authority", func(t *testing.T) {
		f := newVerifiedSettlementFixture(t, ctx, pool, runtime, admin)
		noProvider, _ := fulfillment.NewPostgresService(runtime, f.f.clock)
		noProvider.SetPayoutFundingValidator(settlementsource.Validate)
		if _, _, err := noProvider.RequestPayoutForRole(f.owner, "provider-not-configured", "VENDOR", []string{f.entry.ID}); !errors.Is(err, fulfillment.ErrPayoutUnavailable) {
			t.Fatal("unconfigured provider accepted transfer", err)
		}
		if _, _, err := f.service.RequestPayoutForRole(f.owner, "wrong-hosted-bank-role", "RIDER", []string{f.entry.ID}); !errors.Is(err, fulfillment.ErrForbidden) {
			t.Fatal(err)
		}
		p, _, err := f.request("scoped-independent-approval")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.service.GetPayout(ctx, uuid.NewString(), "IN", p.ID); !errors.Is(err, fulfillment.ErrNotFound) {
			t.Fatal("cross-tenant payout exposed", err)
		}
		if _, err = f.service.GetPayout(ctx, f.owner.TenantID, "NG", p.ID); !errors.Is(err, fulfillment.ErrNotFound) {
			t.Fatal("cross-country payout exposed", err)
		}
		a := f.auth
		a.ChangeID = uuid.NewString()
		a.ApprovedBy = f.owner.Subject
		raw, _ := json.Marshal(fulfillment.PayoutRevisionInput{PayoutID: p.ID, ExpectedRevision: p.Revision})
		if err = f.governance.ApplyPayout(ctx, a, "APPROVE_PAYOUT", p.ID, raw); !errors.Is(err, fulfillment.ErrForbidden) {
			t.Fatal("beneficiary approved own cash", err)
		}
		a = f.auth
		a.ChangeID = uuid.NewString()
		if err = f.governance.ApplyPayout(ctx, a, "APPROVE_PAYOUT", p.ID, raw); err != nil {
			t.Fatal(err)
		}
		if err = f.governance.ApplyPayout(ctx, a, "APPROVE_PAYOUT", p.ID, raw); err != nil {
			t.Fatal("exact governance replay failed", err)
		}
		a.ChangeID = uuid.NewString()
		if err = f.governance.ApplyPayout(ctx, a, "APPROVE_PAYOUT", p.ID, raw); !errors.Is(err, fulfillment.ErrConflict) {
			t.Fatal("stale governance revision accepted", err)
		}
		if _, err = runtime.Exec(ctx, `UPDATE fulfillment.ledger_entries SET net_minor=1 WHERE id=$1`, f.entry.ID); err == nil {
			t.Fatal("runtime repriced immutable credit")
		}
		if _, err = admin.Exec(ctx, `UPDATE fulfillment.ledger_entries SET source_fingerprint=repeat('f',64) WHERE id=$1`, f.entry.ID); err == nil {
			t.Fatal("admin forged source proof")
		}
		if err = f.run(); err != nil {
			t.Fatal(err)
		}
		if _, err = runtime.Exec(ctx, `UPDATE fulfillment.settlement_payout_receipts SET status='FAILED' WHERE payout_id=$1`, p.ID); err == nil {
			t.Fatal("receipt history mutable")
		}
	})
	t.Run("source-refund-before-first-bank-effect-blocks-dispatch", func(t *testing.T) {
		f := newVerifiedSettlementFixture(t, ctx, pool, runtime, admin)
		p := f.approved()
		var debit, reference string
		if err := pool.QueryRow(ctx, `SELECT id::text,source_reference FROM wallet.ledger_entries WHERE tenant_id=$1 AND country='IN' AND customer_identity_id=$2 AND entry_type='DEBIT'`, f.owner.TenantID, f.f.scope.CustomerID).Scan(&debit, &reference); err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.f.points.ReverseDebit(walletScope(f.f.scope), "pre-transfer-source-refund", debit, reference); err != nil {
			t.Fatal(err)
		}
		if err := f.run(); !errors.Is(err, settlementsource.ErrIneligible) {
			t.Fatal(err)
		}
		if submits, _, _ := f.bridge.counts(); submits != 0 {
			t.Fatal("refunded source funded bank cash", submits)
		}
		if v := f.payout(p.ID); v.VerifiedPaidMinor != 0 || v.Status != fulfillment.PayoutReview || !v.CanCancel {
			t.Fatal(v)
		}
		f.govern("CANCEL_PAYOUT", f.payout(p.ID))
		var count int
		if err := runtime.QueryRow(ctx, `SELECT count(*) FROM fulfillment.ledger_entries WHERE id=$1`, f.entry.ID).Scan(&count); err != nil || count != 1 {
			t.Fatal("cancellation erased earned history", count, err)
		}
	})
	t.Run("lease-expiry-and-new-worker-polls-existing-effect-without-second-submit", func(t *testing.T) {
		f := newVerifiedSettlementFixture(t, ctx, pool, runtime, admin)
		p := f.approved()
		f.bridge.started = make(chan struct{})
		f.bridge.release = make(chan struct{})
		started, release := f.bridge.started, f.bridge.release
		result := make(chan error, 1)
		go func() { _, err := f.service.RunPayoutOnce(ctx); result <- err }()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("submit did not start")
		}
		f.f.advance(2 * time.Minute)
		restarted, _ := fulfillment.NewPostgresService(runtime, f.f.clock)
		restarted.SetPayoutProvider(f.provider)
		restarted.SetPayoutFundingValidator(settlementsource.Validate)
		if did, err := restarted.RunPayoutOnce(ctx); !did || err != nil {
			t.Fatal(did, err)
		}
		close(release)
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		if v := f.payout(p.ID); v.VerifiedPaidMinor != 18000 || v.RequiresReconciliation {
			t.Fatal(v)
		}
		if submits, effects, _ := f.bridge.counts(); submits != 1 || effects != 1 {
			t.Fatal("duplicate external effect", submits, effects)
		}
	})
	t.Run("durable-source-accrual-recovers-without-provider-and-does-not-duplicate-credit", func(t *testing.T) {
		f := newVerifiedSettlementFixture(t, ctx, pool, runtime, admin)
		if _, err := pool.Exec(ctx, `DELETE FROM fulfillment.ledger_entries WHERE id=$1`, f.entry.ID); err != nil {
			t.Fatal(err)
		}
		worker, _ := fulfillment.NewPostgresService(runtime, f.f.clock)
		worker.SetPayoutFundingValidator(settlementsource.Validate)
		for range 5 {
			if _, err := worker.RunSettlementAccrualOnce(ctx); err != nil {
				t.Fatal(err)
			}
			f.f.advance(6 * time.Second)
		}
		var count, attempts int
		var status string
		if err := runtime.QueryRow(ctx, `SELECT count(*) FROM fulfillment.ledger_entries WHERE tenant_id=$1 AND reference_id=$2 AND account_identity_id=$3 AND source_kind='CATALOG'`, f.owner.TenantID, f.completed.ID, f.owner.Subject).Scan(&count); err != nil || count != 1 {
			t.Fatal("catch-up lost or duplicated source payable", count, err)
		}
		if err := runtime.QueryRow(ctx, `SELECT status,attempt_count FROM fulfillment.settlement_accrual_attempts WHERE tenant_id=$1 AND source_id=$2 AND account_identity_id=$3`, f.owner.TenantID, f.completed.ID, f.owner.Subject).Scan(&status, &attempts); err != nil || status != "CREDITED" || attempts != 1 {
			t.Fatal(status, attempts, err)
		}
		restarted, _ := fulfillment.NewPostgresService(runtime, f.f.clock)
		restarted.SetPayoutFundingValidator(settlementsource.Validate)
		if did, err := restarted.RunSettlementAccrualOnce(ctx); did || err != nil {
			t.Fatal("restart rediscovered already credited source", did, err)
		}
		entry, payable, err := f.service.SeedSupplierSettlement(ctx, fulfillment.Actor{TenantID: f.owner.TenantID, Country: "IN", Subject: uuid.NewString(), Roles: []string{"SETTLEMENT_WORKER"}}, f.owner.Subject, "CATALOG", f.completed.ID)
		if err != nil || !payable || entry.ID != f.entry.ID || entry.Net.AmountMinor != 18000 {
			t.Fatal("explicit source replay changed original credit", entry, payable, err)
		}
	})
	t.Run("participant-rejection-waits-for-bounded-bank-attempt-and-cannot-erase-cash", func(t *testing.T) {
		f := newVerifiedSettlementFixture(t, ctx, pool, runtime, admin)
		p := f.approved()
		f.bridge.started = make(chan struct{})
		f.bridge.release = make(chan struct{})
		started, release := f.bridge.started, f.bridge.release
		processed := make(chan error, 1)
		go func() { _, err := f.service.RunPayoutOnce(ctx); processed <- err }()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("bank attempt never began")
		}
		disabled := make(chan error, 1)
		go func() {
			_, err := pool.Exec(ctx, `UPDATE identity.identities SET disabled_at=$3 WHERE tenant_id=$1 AND id=$2`, f.owner.TenantID, f.owner.Subject, f.f.clock())
			disabled <- err
		}()
		select {
		case err := <-disabled:
			t.Fatal("lifecycle changed during the guarded bank effect", err)
		case <-time.After(60 * time.Millisecond):
		}
		close(release)
		if err := <-processed; err != nil {
			t.Fatal(err)
		}
		if err := <-disabled; err != nil {
			t.Fatal(err)
		}
		if v := f.payout(p.ID); v.VerifiedPaidMinor != 18000 {
			t.Fatal("concurrent revocation erased known cash", v)
		}
	})
}
