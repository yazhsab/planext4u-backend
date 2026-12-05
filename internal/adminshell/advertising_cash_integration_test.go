//go:build integration

package adminshell

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/adreconciliation"
	"github.com/yazhsab/planext4u-backend/internal/audit"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
	"github.com/yazhsab/planext4u-backend/internal/governance"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

type cashEvidenceFixture struct {
	now         time.Time
	lookups     atomic.Int32
	unavailable atomic.Bool
	beforeBank  func(context.Context, adcashevidence.Lookup) error
}

func (f *cashEvidenceFixture) ReadRemittance(_ context.Context, lookup adcashevidence.Lookup) (adcashevidence.Remittance, error) {
	f.lookups.Add(1)
	if f.unavailable.Load() {
		return adcashevidence.Remittance{}, adcashevidence.ErrUnavailable
	}
	return adcashevidence.Remittance{
		Scope: lookup.Scope, AuthorityID: "remittance-reader", Reference: lookup.Reference, Currency: "INR", AmountMinor: 9007199254740993,
		FinalizedAt: f.now.Add(-24 * time.Hour), ObservedAt: f.now, EvidenceSHA256: strings.Repeat("a", 64),
	}, nil
}

func (f *cashEvidenceFixture) ReadBankMovement(ctx context.Context, lookup adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
	f.lookups.Add(1)
	if f.beforeBank != nil {
		if err := f.beforeBank(ctx, lookup); err != nil {
			return adcashevidence.BankMovement{}, err
		}
	}
	amount := int64(9007199254740993)
	settled := f.now.Add(-time.Hour)
	if strings.HasPrefix(lookup.Reference, "bank:net-") {
		amount, settled = 70000, f.now.Add(-15*time.Minute)
		if lookup.Reference == "bank:net-mismatch" {
			amount--
		}
	}
	if lookup.Reference == "bank:mismatch" {
		amount--
	}
	return adcashevidence.BankMovement{
		Scope: lookup.Scope, AuthorityID: "bank-reader", Reference: lookup.Reference, RemittanceAuthorityID: "remittance-reader",
		RemittanceReference: "remit:" + strings.TrimPrefix(lookup.Reference, "bank:"), Currency: "INR", AmountMinor: amount,
		SettledAt: settled, ObservedAt: f.now, EvidenceSHA256: strings.Repeat("b", 64),
	}, nil
}

func (f *cashEvidenceFixture) ReadPublisherAdjustment(_ context.Context, lookup adcashevidence.Lookup) (adcashevidence.PublisherAdjustment, error) {
	f.lookups.Add(1)
	if f.unavailable.Load() {
		return adcashevidence.PublisherAdjustment{}, adcashevidence.ErrUnavailable
	}
	if strings.HasPrefix(lookup.Reference, "adjust:split-") {
		return splitDebitHTTPPublisher(f, lookup)
	}
	original := "remit:match"
	if lookup.Reference == "adjust:wrong-original" {
		original = "remit:other"
	}
	return adcashevidence.PublisherAdjustment{
		Remittance: adcashevidence.Remittance{
			Scope: lookup.Scope, AuthorityID: "remittance-reader", Reference: lookup.Reference, Currency: "INR", AmountMinor: adjustmentFixtureAmount(lookup.Reference),
			FinalizedAt: f.now.Add(-45 * time.Minute), ObservedAt: f.now, EvidenceSHA256: strings.Repeat("c", 64),
		},
		OriginalRemittanceReference: original,
	}, nil
}

func (f *cashEvidenceFixture) ReadBankDebit(ctx context.Context, lookup adcashevidence.Lookup) (adcashevidence.BankDebit, error) {
	f.lookups.Add(1)
	if f.beforeBank != nil {
		if err := f.beforeBank(ctx, lookup); err != nil {
			return adcashevidence.BankDebit{}, err
		}
	}
	if strings.HasPrefix(lookup.Reference, "debit:split-") {
		return splitDebitHTTPBank(f, lookup)
	}
	ref := "adjust:" + strings.TrimPrefix(lookup.Reference, "debit:")
	amount := adjustmentFixtureAmount(ref)
	if lookup.Reference == "debit:mismatch" {
		amount--
	}
	return adcashevidence.BankDebit{
		BankMovement: adcashevidence.BankMovement{
			Scope: lookup.Scope, AuthorityID: "bank-reader", Reference: lookup.Reference, RemittanceAuthorityID: "remittance-reader",
			RemittanceReference: ref, Currency: "INR", AmountMinor: amount,
			SettledAt: f.now.Add(-30 * time.Minute), ObservedAt: f.now, EvidenceSHA256: strings.Repeat("d", 64),
		},
		OriginalBankMovementReference: "bank:match",
	}, nil
}

func adjustmentFixtureAmount(reference string) int64 {
	if reference == "adjust:remainder" {
		return 5000000000000000
	}
	return 4007199254740993
}

func TestPostgresAdvertisingCashApprovalHTTPIsScopedAndAtomic(t *testing.T) {
	testPostgresAdvertisingCashApprovalHTTP(t, "ADVERTISING_CASH_DATABASE_TEST_URL", false, false)
}

func TestPostgresAdvertisingCashAdjustmentApprovalHTTPIsScopedAndAtomic(t *testing.T) {
	testPostgresAdvertisingCashApprovalHTTP(t, "ADVERTISING_CASH_ADJUSTMENTS_DATABASE_TEST_URL", true, false)
}

func TestPostgresAdvertisingNettingApprovalHTTPIsScopedAndAtomic(t *testing.T) {
	testPostgresAdvertisingCashApprovalHTTP(t, "ADVERTISING_CASH_NETTING_DATABASE_TEST_URL", false, true)
}

func (f *cashEvidenceFixture) ReadNettedRemittance(_ context.Context, l adcashevidence.Lookup) (adcashevidence.NettedRemittance, error) {
	f.lookups.Add(1)
	if f.unavailable.Load() {
		return adcashevidence.NettedRemittance{}, adcashevidence.ErrUnavailable
	}
	original, correction := "remit:match", "offset:"+strings.TrimPrefix(l.Reference, "remit:")
	if l.Reference == "remit:net-wrong-original" {
		original = "remit:absent"
	}
	if l.Reference == "remit:net-reuse" {
		correction = "offset:net-match"
	}
	claims := adcashevidence.NettedRemittanceClaims{Scope: l.Scope, AuthorityID: "remittance-reader", Reference: l.Reference,
		Currency: "INR", AmountMinor: 70000, GrossAmountMinor: 120000, FinalizedAt: f.now.Add(-30 * time.Minute),
		Deductions: []adcashevidence.NettingDeduction{{OriginalRemittanceReference: original, Reference: correction, AmountMinor: 50000, FinalizedAt: f.now.Add(-45 * time.Minute)}},
	}
	digest, err := adcashevidence.NettedRemittanceFingerprint(claims)
	return adcashevidence.NettedRemittance{NettedRemittanceClaims: claims, ObservedAt: f.now, EvidenceSHA256: digest}, err
}

func TestPostgresAdvertisingZeroCashApprovalHTTPIsScopedAndAtomic(t *testing.T) {
	testPostgresAdvertisingCashApprovalHTTP(t, "ADVERTISING_ZERO_CASH_DATABASE_TEST_URL", false, false, true)
}
func TestPostgresAdvertisingSplitCreditApprovalHTTPIsScopedAndAtomic(t *testing.T) {
	testPostgresAdvertisingCashApprovalHTTP(t, "ADVERTISING_SPLIT_OPERATOR_DATABASE_TEST_URL", false, false, false, true)
}
func TestPostgresAdvertisingSplitDebitApprovalHTTPIsScopedAndAtomic(t *testing.T) {
	testPostgresAdvertisingCashApprovalHTTP(t, "ADVERTISING_SPLIT_DEBIT_OPERATOR_DATABASE_TEST_URL", false, false, false, false, true)
}
func (f *cashEvidenceFixture) ReadSplitRemittance(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.SplitRemittance, error) {
	p, err := f.ReadNettedRemittance(ctx, l)
	if err != nil {
		return adcashevidence.SplitRemittance{}, err
	}
	v := adcashevidence.SplitRemittanceClaims{Scope: p.Scope, AuthorityID: p.AuthorityID, Reference: p.Reference, Currency: p.Currency, AmountMinor: p.AmountMinor, GrossAmountMinor: p.GrossAmountMinor, FinalizedAt: p.FinalizedAt, Deductions: p.Deductions,
		Transfers: []adcashevidence.SplitTransfer{{Reference: l.Reference + ":transfer-a", AmountMinor: 40000, IssuedAt: p.FinalizedAt.Add(-time.Minute)}, {Reference: l.Reference + ":transfer-b", AmountMinor: 30000, IssuedAt: p.FinalizedAt}}}
	h, e := adcashevidence.SplitRemittanceFingerprint(v)
	return adcashevidence.SplitRemittance{SplitRemittanceClaims: v, ObservedAt: f.now, EvidenceSHA256: h}, e
}
func (f *cashEvidenceFixture) ReadSplitCreditConfirmation(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.SplitCreditConfirmation, error) {
	if f.beforeBank != nil {
		if err := f.beforeBank(ctx, l); err != nil {
			return adcashevidence.SplitCreditConfirmation{}, err
		}
	}
	p, err := f.ReadSplitRemittance(ctx, adcashevidence.Lookup{Scope: l.Scope, Reference: "remit:" + strings.TrimPrefix(l.Reference, "bank:")})
	if err != nil {
		return adcashevidence.SplitCreditConfirmation{}, err
	}
	v := adcashevidence.SplitCreditConfirmationClaims{Scope: l.Scope, AuthorityID: "bank-reader", Reference: l.Reference, PublisherAuthorityID: p.AuthorityID, PublisherRemittanceReference: p.Reference, PublisherEvidenceSHA256: p.EvidenceSHA256, Currency: "INR", AmountMinor: 70000, FinalizedAt: f.now.Add(-15 * time.Minute),
		Credits: []adcashevidence.SplitCredit{{TransferReference: p.Transfers[0].Reference, BankMovementReference: l.Reference + ":credit-a", AmountMinor: 40000, SettledAt: f.now.Add(-20 * time.Minute)}, {TransferReference: p.Transfers[1].Reference, BankMovementReference: l.Reference + ":credit-b", AmountMinor: 30000, SettledAt: f.now.Add(-18 * time.Minute)}}}
	if l.Reference == "bank:net-mismatch" {
		v.PublisherEvidenceSHA256 = strings.Repeat("e", 64)
	}
	h, e := adcashevidence.SplitCreditConfirmationFingerprint(v)
	return adcashevidence.SplitCreditConfirmation{SplitCreditConfirmationClaims: v, ObservedAt: f.now, EvidenceSHA256: h}, e
}
func (f *cashEvidenceFixture) ReadZeroCashSettlement(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.ZeroCashSettlement, error) {
	p, err := f.ReadNettedRemittance(ctx, l)
	if err != nil {
		return adcashevidence.ZeroCashSettlement{}, err
	}
	v := adcashevidence.ZeroCashClaims(p.NettedRemittanceClaims)
	v.AmountMinor = 0
	v.GrossAmountMinor = 50000
	digest, err := adcashevidence.ZeroCashFingerprint(v)
	return adcashevidence.ZeroCashSettlement{ZeroCashClaims: v, ObservedAt: f.now, EvidenceSHA256: digest}, err
}
func (f *cashEvidenceFixture) ReadNonCashConfirmation(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.NonCashConfirmation, error) {
	p, err := f.ReadZeroCashSettlement(ctx, adcashevidence.Lookup{Scope: l.Scope, Reference: "remit:" + strings.TrimPrefix(l.Reference, "bank:")})
	if err != nil {
		return adcashevidence.NonCashConfirmation{}, err
	}
	v := adcashevidence.NonCashConfirmationClaims{Scope: l.Scope, AuthorityID: "bank-reader", Reference: l.Reference, Basis: "FULLY_OFFSET_NO_TRANSFER", PublisherAuthorityID: p.AuthorityID, PublisherSettlementReference: p.Reference, PublisherEvidenceSHA256: p.EvidenceSHA256, Currency: "INR", CashAmountMinor: 0, FinalizedAt: f.now.Add(-15 * time.Minute)}
	if l.Reference == "bank:net-mismatch" {
		v.PublisherEvidenceSHA256 = strings.Repeat("e", 64)
	}
	digest, err := adcashevidence.NonCashConfirmationFingerprint(v)
	return adcashevidence.NonCashConfirmation{NonCashConfirmationClaims: v, ObservedAt: f.now, EvidenceSHA256: digest}, err
}
func testPostgresAdvertisingCashApprovalHTTP(t *testing.T, databaseEnv string, testAdjustments, testNetting bool, zeroMode ...bool) {
	testZero := len(zeroMode) > 0 && zeroMode[0]
	testSplit := len(zeroMode) > 1 && zeroMode[1]
	testSplitDebit := len(zeroMode) > 2 && zeroMode[2]

	t.Helper()
	ctx, root := integrationfixture.Database(t, databaseEnv)
	cfg := root.Config()
	cfg.MaxConns, cfg.MinConns = 1, 0
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, `SET ROLE planext4u_admin_runtime`)
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var now time.Time
	if err = root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	clock := func() time.Time { return now }
	tenant := uuid.NewString()
	makePrincipal := func(tenant, country string, role Role, auth time.Time) Principal {
		return Principal{SessionID: uuid.NewString(), DisplayName: "Synthetic administrator", TenantID: tenant, SubjectID: uuid.NewString(),
			SelectedCountry: country, AllowedCountries: []string{"IN", "NG"}, Roles: []Role{role}, AuthMethods: []string{"webauthn"}, AuthenticatedAt: auth}
	}
	requester := makePrincipal(tenant, "IN", RoleSuperAdmin, now)
	approver := makePrincipal(tenant, "IN", RoleSuperAdmin, now)
	store, _ := NewMemorySessionStore(clock)
	a, b := issue(t, store, requester), issue(t, store, approver)
	ng := issue(t, store, makePrincipal(tenant, "NG", RoleSuperAdmin, now))
	other := issue(t, store, makePrincipal(uuid.NewString(), "IN", RoleSuperAdmin, now))
	viewer := issue(t, store, makePrincipal(tenant, "IN", RoleViewer, now))
	stale := issue(t, store, makePrincipal(tenant, "IN", RoleSuperAdmin, now.Add(-6*time.Minute)))
	currentPublisher := "p4u-publisher"
	adjustmentsEnabled := false
	nettingEnabled := false
	zeroEnabled := false
	splitEnabled := false
	splitDebitsEnabled := false
	scopes := func(tenantID, country string) (adminops.AdvertisingCashBinding, bool) {
		return adminops.AdvertisingCashBinding{Scope: adcashevidence.Scope{TenantID: tenantID, CountryCode: country, Provider: "ADMOB", PublisherID: currentPublisher, SettlementAccountID: "receiving-account-alias"},
			RemittanceAuthorityID: "remittance-reader", BankAuthorityID: "bank-reader", AdjustmentsEnabled: adjustmentsEnabled, NettingEnabled: nettingEnabled, ZeroCashEnabled: zeroEnabled, SplitCreditsEnabled: splitEnabled, SplitDebitsEnabled: splitDebitsEnabled}, tenantID == tenant && country == "IN"
	}
	live, _ := adminpolicy.NewService(pool, clock)
	fallback, _ := adminops.NewPostgresDomainExecutor(pool, clock)
	registry, _ := erasurepolicy.NewService(pool)
	reader := &cashEvidenceFixture{now: now}
	ledger := adreconciliation.NewService(pool, reader)
	if err = ledger.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	makeOperations := func(enabled bool) *adminops.PostgresService {
		t.Helper()
		var owner adminops.Executor = fallback
		if enabled {
			owner, err = adminops.NewAdvertisingCashExecutor(ledger, scopes, live, owner, clock)
			if err != nil {
				t.Fatal(err)
			}
		}
		outer, _ := adminops.NewErasureExecutor(registry, live, owner, false, clock)
		router, _ := adminops.NewRoutingExecutor(fallback, map[adminops.Domain]adminops.Executor{adminops.DomainPolicy: outer})
		ops, _ := adminops.NewPostgresService(pool, clock, router)
		ops.SetAuthorizer(live)
		return ops
	}
	const path = "/admin/api/v1/advertising/cash-receipts"
	const adjustmentPath = "/admin/api/v1/advertising/cash-adjustments"
	const origin = "https://admin.planext4u.net"
	h := &Handler{sessions: store, clock: clock, policy: live, operations: makeOperations(false), requireMFA: true, allowedOrigins: map[string]bool{origin: true}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin/api/v1/advertising/zero-cash-settlements", h.advertisingZeroCash(ledger, scopes, live))
	mux.HandleFunc("GET /admin/api/v1/advertising/split-credit-settlements", h.advertisingSplitCredits(ledger, scopes, live))
	mux.HandleFunc("GET /admin/api/v1/advertising/split-bank-credits", h.advertisingSplitBankCredits(ledger, live))
	mux.HandleFunc("GET /admin/api/v1/advertising/split-credit-debits", h.advertisingSplitDebits(ledger, scopes, live))
	mux.HandleFunc("GET "+path, h.advertisingCashReceipts(ledger, scopes, live))
	mux.HandleFunc("GET "+adjustmentPath, h.advertisingCashAdjustments(ledger, live))
	mux.HandleFunc("GET /admin/api/v1/advertising/cash-netting-history", h.advertisingNettingHistory(ledger, live))
	mux.HandleFunc("POST /admin/api/v1/operations", h.submitOperation)
	mux.HandleFunc("POST /admin/api/v1/operations/{change_id}/approve", h.approveOperation)
	mux.HandleFunc("POST /admin/api/v1/operations/{change_id}/reject", h.rejectOperation)
	var activeHandler http.Handler = mux
	request := func(method, path, token string, payload any) *httptest.ResponseRecorder {
		t.Helper()
		if payload == nil {
			return serve(activeHandler, method, path, nil, token, "", "")
		}
		body, _ := json.Marshal(payload)
		return serve(activeHandler, method, path, body, token, resolveCSRF(t, store, token), origin)
	}
	check := func(w *httptest.ResponseRecorder, code int, message string) {
		t.Helper()
		if w.Code != code || !strings.Contains(w.Body.String(), message) {
			t.Fatalf("wanted %d %q; got %d %s", code, message, w.Code, w.Body.String())
		}
	}
	command := func(token, name, reason string, extra bool) *httptest.ResponseRecorder {
		payload := map[string]any{"remittance_reference": "remit:" + name, "bank_movement_reference": "bank:" + name}
		if extra {
			payload["amount_minor"] = "9007199254740993"
		}
		return request("POST", "/admin/api/v1/operations", token, map[string]any{"domain": "POLICY", "action": adminops.ActionReconcileAdCash, "target_id": adminops.AdCashTarget, "reason": reason, "payload": payload})
	}
	const reason = "Reconcile issued remittance with settled credit"
	submit := func(name, reason string) adminops.Change {
		t.Helper()
		w := command(a, name, reason, false)
		check(w, 201, "PENDING_APPROVAL")
		var c adminops.Change
		if err := json.Unmarshal(w.Body.Bytes(), &c); err != nil || c.Risk != adminops.RiskHigh || c.Revision != 1 || len(c.ID) != 71 {
			t.Fatalf("invalid governed proposal: %+v (%v)", c, err)
		}
		return c
	}
	approve := func(token string, c adminops.Change) *httptest.ResponseRecorder {
		return request("POST", "/admin/api/v1/operations/"+c.ID+"/approve", token, map[string]any{"expected_revision": c.Revision})
	}
	check(command(a, "disabled", reason, false), 403, "ADMIN_OPERATION_FORBIDDEN")
	h.operations = makeOperations(true)
	check(command(ng, "wrong-country", reason, false), 403, "ADMIN_OPERATION_FORBIDDEN")
	check(command(viewer, "read-only", reason, false), 403, "ADMIN_OPERATION_FORBIDDEN")
	check(command(a, "caller-amount", reason, true), 422, "ADMIN_OPERATION_INVALID")
	check(request("GET", path, "", nil), 401, "ADMIN_AUTHENTICATION_REQUIRED")
	check(request("GET", path+"?country=NG", b, nil), 422, "ADVERTISING_CASH_REQUEST_INVALID")
	check(request("GET", path, b, nil), 200, `"configured":true`)
	check(request("GET", path, ng, nil), 200, `"configured":false`)

	c := submit("match", reason)
	if replay := submit("match", reason); replay.ID != c.ID || reader.lookups.Load() != 0 {
		t.Fatal("exact proposal retries must not perform any provider lookup")
	}
	check(approve(a, c), 409, "ADMIN_FOUR_EYES_REQUIRED")
	check(approve(stale, c), 403, "ADMIN_FRESH_MFA_REQUIRED")
	check(approve(ng, c), 404, "ADMIN_CHANGE_NOT_FOUND")
	currentPublisher = "different-configured-publisher"
	if replay := submit("match", reason); replay.ID != c.ID || replay.Command.Payload["binding_sha256"] != c.Command.Payload["binding_sha256"] {
		t.Fatal("configuration change replaced the binding on an exact proposal retry")
	}
	check(approve(b, c), 403, "ADMIN_OPERATION_FORBIDDEN")
	currentPublisher = "p4u-publisher"
	if reader.lookups.Load() != 0 {
		t.Fatal("unauthorized approval reached the evidence reader")
	}
	check(approve(b, submit("mismatch", reason)), 409, "ADVERTISING_CASH_EVIDENCE_MISMATCH")
	check(approve(b, c), 200, `"status":"EXECUTED"`)
	reader.unavailable.Store(true)
	before := reader.lookups.Load()
	check(approve(b, c), 200, `"status":"EXECUTED"`)
	if reader.lookups.Load() != before {
		t.Fatal("lost-ack retry read the external authorities again")
	}
	reader.unavailable.Store(false)
	check(approve(b, submit("match", "A separate request cannot book the same evidence")), 409, "ADVERTISING_CASH_ALREADY_RECONCILED")
	page := request("GET", path, b, nil)
	check(page, 200, `"amount_minor":"9007199254740993"`)
	if page.Header().Get("Cache-Control") != "no-store" || strings.Contains(page.Body.String(), "bank:match") || strings.Contains(page.Body.String(), "receiving-account") {
		t.Fatal("cash workspace leaked internal evidence or permitted caching")
	}
	check(request("GET", path+"?before_change_id="+c.ID, b, nil), 200, `"items":[]`)
	check(request("GET", path, ng, nil), 200, `"items":[]`)
	check(request("GET", path, other, nil), 200, `"items":[]`)
	if testSplitDebit {
		guard := func(context.Context, pgx.Tx) error { return nil }
		seedID := "change-" + strings.Repeat("e", 64)
		seed, err := ledger.ApplySplitCredits(ctx, adreconciliation.SplitCreditRequest{ChangeID: seedID, TenantID: tenant, CountryCode: "IN", RequestedBy: requester.SubjectID, ApprovedBy: approver.SubjectID, Reason: "Synthetic independently accepted original split inventory", Provider: "ADMOB", PublisherID: currentPublisher, SettlementAccountID: "receiving-account-alias", PublisherRemittanceReference: "remit:split-original", AccountConfirmationReference: "bank:split-original"}, guard, guard)
		if err != nil || seed.CashAmountMinor != 70000 || seed.GrossAmountMinor != 120000 {
			t.Fatal("split original fixture failed", seed, err)
		}
		proposal := func(token, original, name, why string, extra bool) *httptest.ResponseRecorder {
			payload := map[string]any{"publisher_adjustment_reference": "adjust:" + name, "bank_debit_reference": "debit:" + name}
			if extra {
				payload["amount_minor"] = 10000
			}
			return request("POST", "/admin/api/v1/operations", token, map[string]any{"domain": "POLICY", "action": adminops.ActionReconcileAdSplitDebit, "target_id": original, "reason": why, "payload": payload})
		}
		const why = "Record independently settled physical split credit correction"
		submitDebit := func(original, name, why string) adminops.Change {
			t.Helper()
			w := proposal(a, original, name, why, false)
			check(w, 201, "PENDING_APPROVAL")
			var v adminops.Change
			if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || v.Risk != adminops.RiskHigh || v.Command.Action != adminops.ActionReconcileAdSplitDebit || v.Command.TargetID != original {
				t.Fatal("malformed split debit proposal", v, err)
			}
			return v
		}
		history := "/admin/api/v1/advertising/split-credit-debits?original_change_id=" + seedID
		check(request("GET", history, b, nil), 200, `"configured":false`)
		adjustmentsEnabled, splitEnabled = true, true
		check(proposal(a, seedID, "split-partial", why, false), 403, "ADMIN_OPERATION_FORBIDDEN")
		adjustmentsEnabled, splitEnabled, splitDebitsEnabled = false, false, true
		check(request("GET", history, b, nil), 200, `"configured":true`)
		check(proposal(viewer, seedID, "split-partial", why, false), 403, "ADMIN_OPERATION_FORBIDDEN")
		check(proposal(a, seedID, "split-partial", why, true), 422, "ADMIN_OPERATION_INVALID")
		check(request("GET", history, "", nil), 401, "ADMIN_AUTHENTICATION_REQUIRED")
		check(request("GET", history, viewer, nil), 403, "ADMIN_PERMISSION_FORBIDDEN")
		for _, token := range []string{ng, other} {
			check(request("GET", history, token, nil), 404, "ADVERTISING_CASH_RECEIPT_NOT_FOUND")
		}
		for _, suffix := range []string{"&country=NG", "&original_change_id=" + seedID, "&before_change_id=" + c.ID} {
			check(request("GET", history+suffix, b, nil), 422, "ADVERTISING_CASH_REQUEST_INVALID")
		}
		pending := submitDebit(seedID, "split-partial", why)
		before := reader.lookups.Load()
		if repeat := submitDebit(seedID, "split-partial", why); repeat.ID != pending.ID {
			t.Fatal("split debit proposal changed on exact retry")
		}
		check(approve(a, pending), 409, "ADMIN_FOUR_EYES_REQUIRED")
		check(approve(stale, pending), 403, "ADMIN_FRESH_MFA_REQUIRED")
		check(approve(ng, pending), 404, "ADMIN_CHANGE_NOT_FOUND")
		splitDebitsEnabled = false
		check(approve(b, pending), 403, "ADMIN_OPERATION_FORBIDDEN")
		splitDebitsEnabled = true
		currentPublisher = "different-configured-publisher"
		check(approve(b, pending), 403, "ADMIN_OPERATION_FORBIDDEN")
		currentPublisher = "p4u-publisher"
		check(approve(b, submitDebit(c.ID, "split-partial", why)), 409, "ADVERTISING_CASH_EVIDENCE_MISMATCH")
		if reader.lookups.Load() != before {
			t.Fatal("unauthorized split debit contacted evidence sources")
		}
		for _, name := range []string{"split-wrong-original", "split-mismatch", "split-bundle", "split-foreign", "split-overdraw"} {
			check(approve(b, submitDebit(seedID, name, why)), 409, "ADVERTISING_CASH_EVIDENCE_MISMATCH")
		}
		for _, subject := range []string{"reject", requester.SubjectID, approver.SubjectID} {
			blocked := submitDebit(seedID, "split-blocked-"+subject, why)
			reader.beforeBank = func(ctx context.Context, _ adcashevidence.Lookup) error {
				if subject == "reject" {
					w := request("POST", "/admin/api/v1/operations/"+blocked.ID+"/reject", b, map[string]any{"expected_revision": 1, "reason": "Reject correction during source verification"})
					if w.Code != 200 {
						t.Errorf("concurrent split debit rejection: %s", w.Body.String())
						return adcashevidence.ErrUnavailable
					}
					return nil
				}
				_, err := root.Exec(ctx, `INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at) VALUES($1,'IN',$2,ARRAY['VIEWER'],1,clock_timestamp())`, tenant, subject)
				return err
			}
			if subject == "reject" {
				check(approve(b, blocked), 409, "ADMIN_CHANGE_STALE")
			} else {
				check(approve(b, blocked), 403, "ADMIN_OPERATION_FORBIDDEN")
				if _, err := root.Exec(ctx, `DELETE FROM configuration.admin_role_bindings WHERE tenant_id=$1 AND country='IN' AND subject_id=$2`, tenant, subject); err != nil {
					t.Fatal(err)
				}
			}
			reader.beforeBank = nil
		}
		var wg sync.WaitGroup
		responses := make(chan *httptest.ResponseRecorder, 4)
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); responses <- approve(b, pending) }()
		}
		wg.Wait()
		close(responses)
		for w := range responses {
			check(w, 200, `"status":"EXECUTED"`)
		}
		reader.unavailable.Store(true)
		before = reader.lookups.Load()
		check(approve(b, pending), 200, `"status":"EXECUTED"`)
		if reader.lookups.Load() != before {
			t.Fatal("accepted split debit retry contacted sources during outage")
		}
		reader.unavailable.Store(false)
		check(approve(b, submitDebit(seedID, "split-partial", "Changed proposal cannot reuse accepted physical evidence")), 409, "ADVERTISING_CASH_ALREADY_RECONCILED")
		second := submitDebit(seedID, "split-second", why)
		check(approve(b, second), 200, `"status":"EXECUTED"`)
		w := request("GET", history, b, nil)
		check(w, 200, `"amount_minor":"10000"`)
		var page struct {
			Items []advertisingSplitDebitView `json:"items"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || len(page.Items) != 2 {
			t.Fatal("physical debit history incomplete", err, page)
		}
		for _, v := range page.Items {
			index := 0
			if v.ChangeID == second.ID {
				index = 1
			}
			sum := sha256.Sum256([]byte(seed.ChangeID + "\n" + seed.Transfers[index].Reference))
			if v.OriginalChangeID != seedID || v.OriginalCreditID != hex.EncodeToString(sum[:]) || v.Kind != "SPLIT_CREDIT_DEBIT" {
				t.Fatal("history lost exact opaque original credit identity", v)
			}
		}
		if w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "adjust:") || strings.Contains(w.Body.String(), "debit:") || strings.Contains(w.Body.String(), "remit:") || strings.Contains(w.Body.String(), "bank:") || strings.Contains(w.Body.String(), "evidence_sha256") {
			t.Fatal("split debit history disclosed private source authority")
		}
		check(request("GET", history+"&before_change_id="+second.ID, b, nil), 200, pending.ID)
		check(request("GET", history+"&before_change_id="+pending.ID, b, nil), 200, `"items":[]`)
		readOnly := adreconciliation.NewService(pool, nil)
		for i, expected := range []string{second.ID, pending.ID} {
			cursor := ""
			if i > 0 {
				cursor = second.ID
			}
			items, err := readOnly.ListSplitCreditAdjustments(ctx, adreconciliation.SplitDebitHistoryRequest{TenantID: tenant, CountryCode: "IN", OriginalChangeID: seedID, BeforeChangeID: cursor, Limit: 1}, guard)
			if err != nil || len(items) != 1 || items[0].ChangeID != expected {
				t.Fatal("bounded read-only debit cursor lost history", items, err)
			}
		}
		if _, err := readOnly.ListSplitCreditAdjustments(ctx, adreconciliation.SplitDebitHistoryRequest{TenantID: tenant, CountryCode: "IN", OriginalChangeID: seedID, Limit: 1}, func(context.Context, pgx.Tx) error { return adminops.ErrForbidden }); err != adminops.ErrForbidden {
			t.Fatal("history bypassed current read authority", err)
		}
		calls := 0
		if _, err := readOnly.ListSplitCreditAdjustments(ctx, adreconciliation.SplitDebitHistoryRequest{TenantID: tenant, CountryCode: "IN", OriginalChangeID: seedID, Limit: 1}, func(context.Context, pgx.Tx) error {
			calls++
			if calls == 2 {
				return adminops.ErrForbidden
			}
			return nil
		}); err != adminops.ErrForbidden || calls != 2 {
			t.Fatal("history did not recheck authority before returning", calls, err)
		}
		splitDebitsEnabled = false
		reader.unavailable.Store(true)
		before = reader.lookups.Load()
		check(request("GET", history, b, nil), 200, `"configured":false`)
		check(request("GET", history, b, nil), 200, pending.ID)
		check(proposal(a, seedID, "split-disabled", why, false), 403, "ADMIN_OPERATION_FORBIDDEN")
		if reader.lookups.Load() != before {
			t.Fatal("paused read-only history contacted sources")
		}
		var debits, claims, ordinary, audits int
		var remaining int64
		if err := root.QueryRow(ctx, `SELECT (SELECT count(*) FROM configuration.advertising_split_credit_adjustments WHERE tenant_id=$1),
 (SELECT count(*) FROM configuration.advertising_split_credit_debit_claims WHERE original_change_id=$2),
 (SELECT count(*) FROM configuration.advertising_cash_adjustments WHERE tenant_id=$1),
 (SELECT count(*) FROM admin.operation_events WHERE tenant_id=$1 AND action=$3 AND reason='FOUR_EYES_APPROVED'),
 (SELECT remaining_minor FROM configuration.advertising_cash_receipt_balances WHERE original_change_id=$2)`, tenant, seedID, "POLICY."+adminops.ActionReconcileAdSplitDebit).Scan(&debits, &claims, &ordinary, &audits, &remaining); err != nil || debits != 2 || claims != 2 || ordinary != 0 || audits != 2 || remaining != 100000 {
			t.Fatal("physical debits and approval audits were not atomic and exact", debits, claims, ordinary, audits, remaining, err)
		}
		return
	}
	if testNetting || testZero || testSplit {
		action, target := adminops.ActionReconcileAdCashNetting, adminops.AdCashTarget
		publisherKey, accountKey := "remittance_reference", "bank_movement_reference"
		enabled := &nettingEnabled
		configurationPath, configurationEnabled, configurationDisabled := path, `"netting_configured":true`, `"netting_configured":false`
		if testZero {
			action, target = adminops.ActionReconcileAdZeroCash, adminops.AdZeroCashTarget
			publisherKey, accountKey = "publisher_settlement_reference", "account_confirmation_reference"
			enabled = &zeroEnabled
			configurationPath, configurationEnabled, configurationDisabled = "/admin/api/v1/advertising/zero-cash-settlements", `"configured":true`, `"configured":false`
		}
		if testSplit {
			action, target = adminops.ActionReconcileAdSplitCredits, adminops.AdSplitCreditTarget
			publisherKey, accountKey = "publisher_remittance_reference", "account_confirmation_reference"
			enabled = &splitEnabled
			configurationPath, configurationEnabled, configurationDisabled = "/admin/api/v1/advertising/split-credit-settlements", `"configured":true`, `"configured":false`
		}

		proposal := func(token, name string, extra bool) *httptest.ResponseRecorder {
			payload := map[string]any{publisherKey: "remit:" + name, accountKey: "bank:" + name}
			if extra {
				payload["amount_minor"] = 70000
			}
			return request("POST", "/admin/api/v1/operations", token, map[string]any{"domain": "POLICY", "action": action,
				"target_id": target, "reason": "Verify exact final netting and independent bank cash", "payload": payload})
		}
		submitNetting := func(name string) adminops.Change {
			t.Helper()
			w := proposal(a, name, false)
			check(w, 201, "PENDING_APPROVAL")
			var value adminops.Change
			if err := json.Unmarshal(w.Body.Bytes(), &value); err != nil || value.Risk != adminops.RiskHigh || value.Command.Action != action {
				t.Fatal("invalid governed netting proposal", err)
			}
			return value
		}
		before := reader.lookups.Load()
		check(proposal(a, "net-match", false), 403, "ADMIN_OPERATION_FORBIDDEN")
		*enabled = true
		check(proposal(viewer, "net-match", false), 403, "ADMIN_OPERATION_FORBIDDEN")
		check(proposal(stale, "net-match", false), 403, "ADMIN_FRESH_MFA_REQUIRED")
		check(proposal(a, "net-match", true), 422, "ADMIN_OPERATION_INVALID")
		check(request("GET", configurationPath, b, nil), 200, configurationEnabled)
		net := submitNetting("net-match")
		if again := submitNetting("net-match"); again.ID != net.ID {
			t.Fatal("exact proposal retry changed the netting operation")
		}
		check(approve(a, net), 409, "ADMIN_FOUR_EYES_REQUIRED")
		check(approve(stale, net), 403, "ADMIN_FRESH_MFA_REQUIRED")
		check(approve(ng, net), 404, "ADMIN_CHANGE_NOT_FOUND")
		*enabled = false
		check(approve(b, net), 403, "ADMIN_OPERATION_FORBIDDEN")
		*enabled = true
		if reader.lookups.Load() != before {
			t.Fatal("unauthorized netting contacted the external sources")
		}
		check(approve(b, submitNetting("net-wrong-original")), 409, "ADVERTISING_CASH_EVIDENCE_MISMATCH")
		check(approve(b, submitNetting("net-mismatch")), 409, "ADVERTISING_CASH_EVIDENCE_MISMATCH")
		if testSplit {
			var wg sync.WaitGroup
			responses := make(chan *httptest.ResponseRecorder, 4)
			for i := 0; i < 4; i++ {
				wg.Add(1)
				go func() { defer wg.Done(); responses <- approve(b, net) }()
			}
			wg.Wait()
			close(responses)
			for w := range responses {
				check(w, 200, `"status":"EXECUTED"`)
			}
		} else {
			check(approve(b, net), 200, `"status":"EXECUTED"`)
		}
		reader.unavailable.Store(true)
		before = reader.lookups.Load()
		check(approve(b, net), 200, `"status":"EXECUTED"`)
		if reader.lookups.Load() != before {
			t.Fatal("committed netting recovery contacted the provider")
		}
		reader.unavailable.Store(false)
		check(approve(b, submitNetting("net-reuse")), 409, "ADVERTISING_CASH_ALREADY_RECONCILED")
		history := "/admin/api/v1/advertising/cash-netting-history?receipt_change_id=" + net.ID + "&direction=INCOMING"
		w := request("GET", history, b, nil)
		check(w, 200, `"amount_minor":"50000"`)
		if w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "offset:") || strings.Contains(w.Body.String(), "remit:") || strings.Contains(w.Body.String(), "receiving-account") {
			t.Fatal("netting history exposed private evidence or permitted caching")
		}
		var page struct {
			Items []nettingHistoryLineView `json:"items"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || len(page.Items) != 1 || page.Items[0].NettingChangeID != net.ID || page.Items[0].OriginalChangeID != c.ID || !nettingCursor.MatchString(page.Items[0].ID) {
			t.Fatal("netting history lost its original receipt binding", err)
		}

		hash := sha256.Sum256([]byte(net.ID + "\n" + "offset:net-match"))
		if page.Items[0].ID != hex.EncodeToString(hash[:]) {
			t.Fatal("historical cursor identity changed")
		}
		if testZero {
			if page.Items[0].SettlementKind != "ZERO_CASH_SETTLEMENT" {
				t.Fatal("no-transfer confirmation was labelled bank cash")
			}
			z := request("GET", configurationPath, b, nil)
			check(z, 200, `"cash_amount_minor":"0"`)
			check(z, 200, `"gross_amount_minor":"50000"`)
			if z.Header().Get("Cache-Control") != "no-store" || strings.Contains(z.Body.String(), "receiving-account") || strings.Contains(z.Body.String(), "remit:") || strings.Contains(z.Body.String(), "bank:") {
				t.Fatal("non-cash workspace leaked source evidence")
			}
			check(request("GET", configurationPath+"?before_change_id="+net.ID, b, nil), 200, `"items":[]`)
			check(request("GET", configurationPath+"?before_change_id="+c.ID, b, nil), 422, "ADVERTISING_CASH_REQUEST_INVALID")
			check(request("GET", configurationPath+"?country=NG", b, nil), 422, "ADVERTISING_CASH_REQUEST_INVALID")
			check(request("GET", configurationPath, ng, nil), 200, `"items":[]`)
			check(request("GET", configurationPath, other, nil), 200, `"items":[]`)
			check(request("GET", configurationPath, viewer, nil), 403, "ADMIN_PERMISSION_FORBIDDEN")
		}
		if testSplit {
			if page.Items[0].SettlementKind != "SPLIT_CREDIT_SETTLEMENT" {
				t.Fatal("split recovery labelled another settlement kind")
			}
			z := request("GET", configurationPath, b, nil)
			for _, field := range []string{`"cash_amount_minor":"70000"`, `"gross_amount_minor":"120000"`, `"remaining_amount_minor":"120000"`, `"credit_count":2`} {
				check(z, 200, field)
			}
			if z.Header().Get("Cache-Control") != "no-store" || strings.Contains(z.Body.String(), "remit:") || strings.Contains(z.Body.String(), "bank:") {
				t.Fatal("split summary exposed private authority")
			}
			creditsPath := "/admin/api/v1/advertising/split-bank-credits?settlement_change_id=" + net.ID
			w := request("GET", creditsPath, b, nil)
			check(w, 200, `"amount_minor":"40000"`)
			check(w, 200, `"amount_minor":"30000"`)
			var credits struct {
				Items []advertisingSplitBankCreditView `json:"items"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &credits); err != nil || len(credits.Items) != 2 {
				t.Fatal("actual credit inventory incomplete", err)
			}
			if w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "remit:") || strings.Contains(w.Body.String(), "bank:") || strings.Contains(w.Body.String(), "evidence_sha256") {
				t.Fatal("bank credit history disclosed source references")
			}
			check(request("GET", creditsPath+"&before_id="+credits.Items[0].ID, b, nil), 200, `"amount_minor":"40000"`)
			check(request("GET", creditsPath+"&before_id="+credits.Items[1].ID, b, nil), 200, `"items":[]`)
			check(request("GET", creditsPath+"&before_id="+page.Items[0].ID, b, nil), 422, "ADVERTISING_CASH_REQUEST_INVALID")
			for _, token := range []string{ng, other} {
				check(request("GET", creditsPath, token, nil), 404, "ADVERTISING_CASH_RECEIPT_NOT_FOUND")
				check(request("GET", configurationPath, token, nil), 200, `"items":[]`)
			}
			check(request("GET", creditsPath, viewer, nil), 403, "ADMIN_PERMISSION_FORBIDDEN")
			check(request("GET", configurationPath+"?before_change_id="+net.ID, b, nil), 200, `"items":[]`)
			check(request("GET", configurationPath+"?before_change_id="+c.ID, b, nil), 422, "ADVERTISING_CASH_REQUEST_INVALID")
			check(request("GET", creditsPath+"&country=NG", b, nil), 422, "ADVERTISING_CASH_REQUEST_INVALID")
			for _, tc := range []struct {
				name   string
				revoke bool
			}{{"split-rejected-during-read", false}, {"split-role-revoked-during-read", true}} {
				pending := submitNetting(tc.name)
				reader.beforeBank = func(ctx context.Context, _ adcashevidence.Lookup) error {
					if tc.revoke {
						_, err := root.Exec(ctx, `INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at) VALUES($1,'IN',$2,ARRAY['VIEWER'],1,clock_timestamp())`, tenant, requester.SubjectID)
						return err
					}
					w := request("POST", "/admin/api/v1/operations/"+pending.ID+"/reject", b, map[string]any{"expected_revision": 1, "reason": "Reject split proposal during independent evidence lookup"})
					if w.Code != 200 {
						t.Errorf("concurrent reject %s", w.Body.String())
						return adcashevidence.ErrUnavailable
					}
					return nil
				}
				if tc.revoke {
					check(approve(b, pending), 403, "ADMIN_OPERATION_FORBIDDEN")
				} else {
					check(approve(b, pending), 409, "ADMIN_CHANGE_STALE")
				}
				reader.beforeBank = nil
				if tc.revoke {
					if _, err := root.Exec(ctx, `DELETE FROM configuration.admin_role_bindings WHERE tenant_id=$1 AND country='IN' AND subject_id=$2`, tenant, requester.SubjectID); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
		check(request("GET", history+"&before_id="+page.Items[0].ID, b, nil), 200, `"items":[]`)
		check(request("GET", strings.Replace(history, "INCOMING", "OUTGOING", 1)+"&before_id="+page.Items[0].ID, b, nil), 422, "ADVERTISING_CASH_REQUEST_INVALID")
		check(request("GET", "/admin/api/v1/advertising/cash-netting-history?receipt_change_id="+c.ID+"&direction=OUTGOING", b, nil), 200, `"amount_minor":"50000"`)
		check(request("GET", history, ng, nil), 404, "ADVERTISING_CASH_RECEIPT_NOT_FOUND")
		check(request("GET", history, other, nil), 404, "ADVERTISING_CASH_RECEIPT_NOT_FOUND")
		check(request("GET", history, viewer, nil), 403, "ADMIN_PERMISSION_FORBIDDEN")
		check(request("GET", history+"&country=NG", b, nil), 422, "ADVERTISING_CASH_REQUEST_INVALID")
		*enabled = false
		check(request("GET", history, b, nil), 200, `"amount_minor":"50000"`)
		check(request("GET", configurationPath, b, nil), 200, configurationDisabled)
		var credits, offsets, debits, audits int
		wantCredits := 2
		query := `SELECT
            (SELECT count(*) FROM configuration.advertising_cash_receipts WHERE tenant_id=$1),
            (SELECT count(*) FROM configuration.advertising_cash_nettings n JOIN configuration.advertising_cash_receipts r ON r.change_id=n.change_id WHERE r.tenant_id=$1),
            (SELECT count(*) FROM configuration.advertising_cash_adjustments WHERE tenant_id=$1),
            (SELECT count(*) FROM admin.operation_events WHERE tenant_id=$1 AND action=$2 AND reason='FOUR_EYES_APPROVED')`
		if testZero {
			wantCredits = 1
			query = `SELECT
 (SELECT count(*) FROM configuration.advertising_cash_receipts WHERE tenant_id=$1),
 (SELECT count(*) FROM configuration.advertising_zero_cash_settlements WHERE tenant_id=$1),
 (SELECT count(*) FROM configuration.advertising_cash_adjustments WHERE tenant_id=$1),
 (SELECT count(*) FROM admin.operation_events WHERE tenant_id=$1 AND action=$2 AND reason='FOUR_EYES_APPROVED')`
		}
		if testSplit {
			wantCredits = 1
			query = `SELECT (SELECT count(*) FROM configuration.advertising_cash_receipts WHERE tenant_id=$1),
 (SELECT count(*) FROM configuration.advertising_split_credit_settlements WHERE tenant_id=$1),
 (SELECT count(*) FROM configuration.advertising_cash_adjustments WHERE tenant_id=$1),
 (SELECT count(*) FROM admin.operation_events WHERE tenant_id=$1 AND action=$2 AND reason='FOUR_EYES_APPROVED')`
		}
		if err := root.QueryRow(ctx, query, tenant, "POLICY."+action).Scan(&credits, &offsets, &debits, &audits); err != nil || credits != wantCredits || offsets != 1 || debits != 0 || audits != 1 {
			t.Fatal("netting lost atomic cash/approval accounting", credits, offsets, debits, audits, err)
		}
		if testSplit {
			readLedger := adreconciliation.NewService(pool, nil)
			if err := readLedger.ReadyRead(ctx); err != nil {
				t.Fatal(err)
			}
			auditService, _ := audit.NewService(audit.NewMemoryRepository(), clock)
			governanceService, _ := governance.NewService(governance.Configuration{TenantID: tenant, Countries: []governance.CountryControl{{Country: "IN"}}}, clock)
			activeHandler, err = NewHandler(Config{AdvertisingCash: readLedger, Policy: live, Sessions: store, Operations: makeOperations(false), Audit: auditService, Governance: governanceService, Clock: clock, AllowedOrigins: []string{origin}, RequireMFA: true})
			if err != nil {
				t.Fatal(err)
			}
			check(request("GET", configurationPath, b, nil), 200, configurationDisabled)
			check(request("GET", "/admin/api/v1/advertising/split-bank-credits?settlement_change_id="+net.ID, b, nil), 200, `"amount_minor":"40000"`)
			check(proposal(a, "disabled-new-split", false), 403, "ADMIN_OPERATION_FORBIDDEN")
		}
		return
	}
	if testAdjustments {
		adjustmentCommand := func(token, originalID, name, reason string, extra bool) *httptest.ResponseRecorder {
			payload := map[string]any{"publisher_adjustment_reference": "adjust:" + name, "bank_debit_reference": "debit:" + name}
			if extra {
				payload["amount_minor"] = "4007199254740993"
			}
			return request("POST", "/admin/api/v1/operations", token, map[string]any{
				"domain": "POLICY", "action": adminops.ActionReconcileAdCashAdjustment, "target_id": originalID, "reason": reason, "payload": payload,
			})
		}
		const adjustmentReason = "Record the independently settled advertising debit"
		submitAdjustment := func(originalID, name, reason string) adminops.Change {
			t.Helper()
			w := adjustmentCommand(a, originalID, name, reason, false)
			check(w, 201, "PENDING_APPROVAL")
			var change adminops.Change
			if err := json.Unmarshal(w.Body.Bytes(), &change); err != nil || change.Command.TargetID != originalID ||
				change.Command.Action != adminops.ActionReconcileAdCashAdjustment || len(change.ID) != 71 || change.Risk != adminops.RiskHigh {
				t.Fatalf("invalid adjustment proposal: %+v (%v)", change, err)
			}
			return change
		}
		history := adjustmentPath + "?original_change_id=" + c.ID
		check(request("GET", history, b, nil), 200, `"items":[]`)
		check(adjustmentCommand(a, c.ID, "partial", adjustmentReason, false), 403, "ADMIN_OPERATION_FORBIDDEN")
		adjustmentsEnabled = true
		check(request("GET", path, b, nil), 200, `"adjustments_configured":true`)
		check(request("GET", history, "", nil), 401, "ADMIN_AUTHENTICATION_REQUIRED")
		check(request("GET", history, ng, nil), 404, "ADVERTISING_CASH_RECEIPT_NOT_FOUND")
		check(request("GET", history, other, nil), 404, "ADVERTISING_CASH_RECEIPT_NOT_FOUND")
		check(request("GET", history+"&country=NG", b, nil), 422, "ADVERTISING_CASH_REQUEST_INVALID")
		check(request("GET", history+"&original_change_id="+c.ID, b, nil), 422, "ADVERTISING_CASH_REQUEST_INVALID")
		check(adjustmentCommand(viewer, c.ID, "partial", adjustmentReason, false), 403, "ADMIN_OPERATION_FORBIDDEN")
		check(adjustmentCommand(a, c.ID, "partial", adjustmentReason, true), 422, "ADMIN_OPERATION_INVALID")
		partial := submitAdjustment(c.ID, "partial", adjustmentReason)
		before := reader.lookups.Load()
		if replay := submitAdjustment(c.ID, "partial", adjustmentReason); replay.ID != partial.ID || reader.lookups.Load() != before {
			t.Fatal("exact adjustment proposal retry performed a source lookup")
		}
		check(approve(a, partial), 409, "ADMIN_FOUR_EYES_REQUIRED")
		check(approve(stale, partial), 403, "ADMIN_FRESH_MFA_REQUIRED")
		check(approve(ng, partial), 404, "ADMIN_CHANGE_NOT_FOUND")
		adjustmentsEnabled = false
		check(approve(b, partial), 403, "ADMIN_OPERATION_FORBIDDEN")
		adjustmentsEnabled = true
		unknownOriginal := "change-" + strings.Repeat("f", 64)
		check(approve(b, submitAdjustment(unknownOriginal, "partial", adjustmentReason)), 409, "ADVERTISING_CASH_EVIDENCE_MISMATCH")
		if reader.lookups.Load() != before {
			t.Fatal("unauthorized or missing original adjustment accessed an authority")
		}
		check(approve(b, submitAdjustment(c.ID, "wrong-original", adjustmentReason)), 409, "ADVERTISING_CASH_EVIDENCE_MISMATCH")
		check(approve(b, submitAdjustment(c.ID, "mismatch", adjustmentReason)), 409, "ADVERTISING_CASH_EVIDENCE_MISMATCH")
		check(approve(b, partial), 200, `"status":"EXECUTED"`)
		reader.unavailable.Store(true)
		before = reader.lookups.Load()
		check(approve(b, partial), 200, `"status":"EXECUTED"`)
		if reader.lookups.Load() != before {
			t.Fatal("adjustment approval replay performed a source lookup")
		}
		reader.unavailable.Store(false)
		check(request("GET", path, b, nil), 200, `"net_amount_minor":"5000000000000000"`)
		debits := request("GET", history, b, nil)
		check(debits, 200, `"amount_minor":"4007199254740993"`)
		if debits.Header().Get("Cache-Control") != "no-store" || strings.Contains(debits.Body.String(), "debit:partial") || strings.Contains(debits.Body.String(), "adjust:partial") {
			t.Fatal("adjustment history leaked source references or permitted caching")
		}
		check(request("GET", history+"&before_change_id="+partial.ID, b, nil), 200, `"items":[]`)
		check(request("GET", history+"&before_change_id="+c.ID, b, nil), 422, "ADVERTISING_CASH_REQUEST_INVALID")
		check(approve(b, submitAdjustment(c.ID, "partial", "A separate request cannot reuse the debit")), 409, "ADVERTISING_CASH_ALREADY_RECONCILED")
		remainder := submitAdjustment(c.ID, "remainder", adjustmentReason)
		check(approve(b, remainder), 200, `"status":"EXECUTED"`)
		check(approve(b, submitAdjustment(c.ID, "overdraw", adjustmentReason)), 409, "ADVERTISING_CASH_EVIDENCE_MISMATCH")
		check(request("GET", path, b, nil), 200, `"net_amount_minor":"0"`)
		check(request("GET", path, b, nil), 200, `"adjusted_amount_minor":"9007199254740993"`)
		check(request("GET", history+"&before_change_id="+remainder.ID, b, nil), 200, partial.ID)

		pendingCredit := submit("pending-switch-off", reason)
		pendingDebit := submitAdjustment(c.ID, "pending-switch-off", adjustmentReason)
		before = reader.lookups.Load()
		readLedger := adreconciliation.NewService(pool, nil)
		if err := readLedger.ReadyRead(ctx); err != nil {
			t.Fatal(err)
		}
		if err := readLedger.Ready(ctx); err != adreconciliation.ErrUnavailable {
			t.Fatalf("write readiness without evidence bridge: %v", err)
		}
		auditService, _ := audit.NewService(audit.NewMemoryRepository(), clock)
		governanceService, _ := governance.NewService(governance.Configuration{TenantID: tenant,
			Countries: []governance.CountryControl{{Country: "IN"}}}, clock)
		activeHandler, err = NewHandler(Config{AdvertisingCash: readLedger, Policy: live, Sessions: store,
			Operations: makeOperations(false), Audit: auditService, Governance: governanceService,
			Clock: clock, AllowedOrigins: []string{origin}, RequireMFA: true})
		if err != nil {
			t.Fatal(err)
		}
		off := request("GET", path, b, nil)
		check(off, 200, `"configured":false`)
		check(off, 200, `"adjustments_configured":false`)
		check(off, 200, `"amount_minor":"9007199254740993"`)
		check(off, 200, `"net_amount_minor":"0"`)
		if off.Header().Get("Cache-Control") != "no-store" || strings.Contains(off.Body.String(), "bank:match") {
			t.Fatal("disabled workspace leaked internal evidence or permitted caching")
		}
		check(request("GET", history+"&before_change_id="+remainder.ID, b, nil), 200, partial.ID)
		check(request("GET", path, "", nil), 401, "ADMIN_AUTHENTICATION_REQUIRED")
		check(request("GET", path, viewer, nil), 403, "ADMIN_PERMISSION_FORBIDDEN")
		check(request("GET", path, ng, nil), 200, `"items":[]`)
		check(request("GET", path, other, nil), 200, `"items":[]`)
		check(request("GET", history, ng, nil), 404, "ADVERTISING_CASH_RECEIPT_NOT_FOUND")
		check(request("GET", history, other, nil), 404, "ADVERTISING_CASH_RECEIPT_NOT_FOUND")
		check(command(a, "disabled-credit", reason, false), 403, "ADMIN_OPERATION_FORBIDDEN")
		check(adjustmentCommand(a, c.ID, "disabled-debit", adjustmentReason, false), 403, "ADMIN_OPERATION_FORBIDDEN")
		check(approve(b, pendingCredit), 403, "ADMIN_OPERATION_FORBIDDEN")
		check(approve(b, pendingDebit), 403, "ADMIN_OPERATION_FORBIDDEN")
		if reader.lookups.Load() != before {
			t.Fatal("disabled cash reconciliation performed a provider lookup")
		}
		var credits, adjustments, audits int
		if err := root.QueryRow(ctx, `SELECT (SELECT count(*) FROM configuration.advertising_cash_receipts WHERE tenant_id=$1 AND amount_minor=9007199254740993),
			(SELECT count(*) FROM configuration.advertising_cash_adjustments WHERE tenant_id=$1),
			(SELECT count(*) FROM admin.operation_events WHERE tenant_id=$1 AND action='POLICY.RECONCILE_AD_CASH_ADJUSTMENT' AND reason='FOUR_EYES_APPROVED')`, tenant).Scan(&credits, &adjustments, &audits); err != nil || credits != 1 || adjustments != 2 || audits != 2 {
			t.Fatalf("original credit, adjustment and approval audit counts: %d %d %d %v", credits, adjustments, audits, err)
		}
		return
	}

	rejected := submit("rejected", reason)
	reader.beforeBank = func(_ context.Context, _ adcashevidence.Lookup) error {
		w := request("POST", "/admin/api/v1/operations/"+rejected.ID+"/reject", b, map[string]any{"expected_revision": 1, "reason": "Evidence was rejected before the owner write"})
		if w.Code != 200 {
			t.Errorf("reject during source lookup: %d %s", w.Code, w.Body.String())
			return adcashevidence.ErrUnavailable
		}
		return nil
	}
	check(approve(b, rejected), 409, "ADMIN_CHANGE_STALE")
	reader.beforeBank = nil

	revoked := submit("revoked", reason)
	reader.beforeBank = func(ctx context.Context, _ adcashevidence.Lookup) error {
		_, err := root.Exec(ctx, `INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at) VALUES ($1,'IN',$2,ARRAY['VIEWER'],1,clock_timestamp())`, tenant, requester.SubjectID)
		return err
	}
	check(approve(b, revoked), 403, "ADMIN_OPERATION_FORBIDDEN")
	reader.beforeBank = nil
	var receipts, audits int
	if err = root.QueryRow(ctx, `SELECT (SELECT count(*) FROM configuration.advertising_cash_receipts WHERE tenant_id=$1),
		(SELECT count(*) FROM admin.operation_events WHERE tenant_id=$1 AND action='POLICY.RECONCILE_AD_CASH_RECEIPT' AND reason='FOUR_EYES_APPROVED')`, tenant).Scan(&receipts, &audits); err != nil || receipts != 1 || audits != 1 {
		t.Fatalf("cash receipt and audit must commit exactly once: %d %d %v", receipts, audits, err)
	}
}
