//go:build integration

package adminshell

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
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
	"github.com/yazhsab/planext4u-backend/internal/adgeography"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/adreconciliation"
	"github.com/yazhsab/planext4u-backend/internal/audit"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
	"github.com/yazhsab/planext4u-backend/internal/governance"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

func TestPostgresAdvertisingGeographicApprovalHTTPIsScopedAtomicAndPaginated(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "ADVERTISING_GEOGRAPHY_DATABASE_TEST_URL")
	cfg := root.Config()
	cfg.MaxConns = 1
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
	if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	clock := func() time.Time { return now }
	tenant := uuid.NewString()
	principal := func(role Role, country string, auth time.Time) Principal {
		return Principal{SessionID: uuid.NewString(), DisplayName: "Geographic accounting fixture", TenantID: tenant, SubjectID: uuid.NewString(), SelectedCountry: country, AllowedCountries: []string{"IN", "NG"}, Roles: []Role{role}, AuthMethods: []string{"webauthn"}, AuthenticatedAt: auth}
	}
	requester, approver := principal(RoleSuperAdmin, "IN", now), principal(RoleSuperAdmin, "IN", now)
	store, _ := NewMemorySessionStore(clock)
	a, b := issue(t, store, requester), issue(t, store, approver)
	viewer, ng, stale := issue(t, store, principal(RoleViewer, "IN", now)), issue(t, store, principal(RoleSuperAdmin, "NG", now)), issue(t, store, principal(RoleSuperAdmin, "IN", now.Add(-6*time.Minute)))
	proof := &adminGeographicEvidence{now: now}
	change := func(label string) string {
		sum := sha256.Sum256([]byte(tenant + label))
		return "change-" + hex.EncodeToString(sum[:])
	}
	cash := adreconciliation.NewService(pool, proof)
	guard := func(context.Context, pgx.Tx) error { return nil }
	cashReq := adreconciliation.ApplyRequest{ChangeID: change("original-credit"), TenantID: tenant, CountryCode: "IN", RequestedBy: requester.SubjectID, ApprovedBy: approver.SubjectID, Reason: "Synthetic independently verified cash", Provider: "ADMOB", PublisherID: "geographic-publisher", SettlementAccountID: "geographic-bank", RemittanceReference: "geographic-remittance", BankMovementReference: "geographic-credit"}
	original, err := cash.Apply(ctx, cashReq, guard, guard)
	if err != nil {
		t.Fatal(err)
	}
	proof.claims = adcashevidence.GeographicClaims{Scope: adcashevidence.Scope{TenantID: tenant, CountryCode: "IN", Provider: cashReq.Provider, PublisherID: cashReq.PublisherID, SettlementAccountID: cashReq.SettlementAccountID}, AuthorityID: "geographic-authority", Reference: "allocation-one", Basis: "VERIFIED_GEOGRAPHIC_REVENUE", BasisReference: "geographic-accounting-one", Currency: "INR", Original: adcashevidence.CashSource{RemittanceAuthorityID: original.RemittanceAuthorityID, RemittanceReference: original.RemittanceReference, BankAuthorityID: original.BankAuthorityID, BankMovementReference: original.BankMovementReference, AmountMinor: original.AmountMinor}, NetAmountMinor: 100000, FinalizedAt: now.Add(-time.Minute)}
	for i := 1; i <= 100; i++ {
		proof.claims.Lines = append(proof.claims.Lines, adcashevidence.GeographicLine{PostalCode: fmt.Sprintf("600%03d", i), AmountMinor: 1000})
	}
	geo, err := adgeography.NewService(pool, proof, proof.claims.AuthorityID)
	if err != nil {
		t.Fatal(err)
	}
	if err := geo.ReadyRead(ctx); err != nil {
		t.Fatal(err)
	}
	geographicAuthority := "geographic-authority"
	scopes := func(tid, country string) (adminops.AdvertisingCashBinding, bool) {
		return adminops.AdvertisingCashBinding{Scope: proof.claims.Scope, RemittanceAuthorityID: original.RemittanceAuthorityID, BankAuthorityID: original.BankAuthorityID, GeographicAuthorityID: geographicAuthority}, tid == tenant && country == "IN"
	}
	live, _ := adminpolicy.NewService(pool, clock)
	fallback, _ := adminops.NewPostgresDomainExecutor(pool, clock)
	registry, _ := erasurepolicy.NewService(pool)
	operations := func(enabled bool) *adminops.PostgresService {
		var owner adminops.Executor = fallback
		if enabled {
			cashOwner, e := adminops.NewAdvertisingCashExecutor(cash, scopes, live, owner, clock)
			if e != nil {
				t.Fatal(e)
			}
			if e = cashOwner.EnableGeography(geo); e != nil {
				t.Fatal(e)
			}
			owner = cashOwner
		}
		outer, _ := adminops.NewErasureExecutor(registry, live, owner, false, clock)
		router, _ := adminops.NewRoutingExecutor(fallback, map[adminops.Domain]adminops.Executor{adminops.DomainPolicy: outer})
		ops, _ := adminops.NewPostgresService(pool, clock, router)
		ops.SetAuthorizer(live)
		return ops
	}
	auditService, _ := audit.NewService(audit.NewMemoryRepository(), clock)
	governanceService, _ := governance.NewService(governance.Configuration{TenantID: tenant, Countries: []governance.CountryControl{{Country: "IN"}}}, clock)
	const origin = "https://admin.planext4u.net"
	makeHandler := func(enabled bool) http.Handler {
		var bindings adminops.AdvertisingCashScopeLookup
		if enabled {
			bindings = scopes
		}
		h, e := NewHandler(Config{AdvertisingGeography: geo, AdvertisingCash: cash, AdvertisingCashScopes: bindings, Policy: live, Sessions: store, Operations: operations(enabled), Audit: auditService, Governance: governanceService, Clock: clock, AllowedOrigins: []string{origin}, RequireMFA: true})
		if e != nil {
			t.Fatal(e)
		}
		return h
	}
	active := makeHandler(false)
	request := func(method, path, token string, input any) *httptest.ResponseRecorder {
		if method == "GET" {
			return serve(active, method, path, nil, token, "", "")
		}
		raw, _ := json.Marshal(input)
		return serve(active, method, path, raw, token, resolveCSRF(t, store, token), origin)
	}
	check := func(w *httptest.ResponseRecorder, code int, contains string) {
		t.Helper()
		if w.Code != code || !strings.Contains(w.Body.String(), contains) {
			t.Fatalf("wanted %d %q, got %d %s", code, contains, w.Code, w.Body.String())
		}
	}
	input := func(ref string, revision int64) map[string]any {
		return map[string]any{"domain": "POLICY", "action": adminops.ActionAttributeAdGeography, "target_id": original.ChangeID, "reason": "Attribute independently verified postal cash", "payload": map[string]any{"allocation_reference": ref, "expected_revision": revision}}
	}
	submit := func(ref string, revision int64) adminops.Change {
		t.Helper()
		w := request("POST", "/admin/api/v1/operations", a, input(ref, revision))
		check(w, 201, "PENDING_APPROVAL")
		var c adminops.Change
		if json.Unmarshal(w.Body.Bytes(), &c) != nil || len(c.ID) != 71 || c.Risk != adminops.RiskHigh {
			t.Fatal("invalid geographic proposal", w.Body.String())
		}
		return c
	}
	approve := func(token string, c adminops.Change) *httptest.ResponseRecorder {
		return request("POST", "/admin/api/v1/operations/"+c.ID+"/approve", token, map[string]any{"expected_revision": c.Revision})
	}
	history := "/admin/api/v1/advertising/geographic-allocations?original_change_id=" + original.ChangeID
	lines := func(change, after string) string {
		return "/admin/api/v1/advertising/geographic-sources?original_change_id=" + original.ChangeID + "&change_id=" + change + after
	}
	t.Run("disabled-untrusted-and-cross-country-requests", func(t *testing.T) {
		check(request("POST", "/admin/api/v1/operations", a, input("allocation-one", 0)), 403, "ADMIN_OPERATION_FORBIDDEN")
		check(request("GET", history, b, nil), 200, `"configured":false`)
		active = makeHandler(true)
		for _, token := range []string{viewer, ng, stale} {
			w := request("POST", "/admin/api/v1/operations", token, input("allocation-one", 0))
			if w.Code != 403 {
				t.Fatal("unauthorized proposal", w.Code, w.Body.String())
			}
		}
		bad := input("allocation-one", 0)
		bad["payload"].(map[string]any)["amount_minor"] = 100000
		check(request("POST", "/admin/api/v1/operations", a, bad), 422, "ADMIN_OPERATION_INVALID")
		check(request("GET", history+"&country=NG", b, nil), 422, "ADVERTISING_CASH_REQUEST_INVALID")
		check(request("GET", history, "", nil), 401, "ADMIN_AUTHENTICATION_REQUIRED")
		check(request("GET", history, ng, nil), 404, "ADVERTISING_CASH_RECEIPT_NOT_FOUND")
	})
	c := submit("allocation-one", 0)
	t.Run("independent-current-approval-and-exact-concurrent-recovery", func(t *testing.T) {
		check(approve(a, c), 409, "ADMIN_FOUR_EYES_REQUIRED")
		check(approve(stale, c), 403, "ADMIN_FRESH_MFA_REQUIRED")
		check(approve(ng, c), 404, "ADMIN_CHANGE_NOT_FOUND")
		geographicAuthority = "changed-geographic-authority"
		check(approve(b, c), 403, "ADMIN_OPERATION_FORBIDDEN")
		geographicAuthority = "geographic-authority"
		if proof.calls.Load() != 0 {
			t.Fatal("denied approval contacted evidence")
		}
		proof.before = func(ctx context.Context) error { return pool.Ping(ctx) }
		var wg sync.WaitGroup
		results := make(chan *httptest.ResponseRecorder, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); results <- approve(b, c) }()
		}
		wg.Wait()
		close(results)
		for w := range results {
			check(w, 200, `"status":"EXECUTED"`)
		}
		proof.before = nil
		before := proof.calls.Load()
		proof.offline = true
		check(approve(b, c), 200, `"status":"EXECUTED"`)
		proof.offline = false
		if proof.calls.Load() != before {
			t.Fatal("exact committed retry contacted source")
		}
	})
	t.Run("bounded-historical-lines-and-scoped-cursors", func(t *testing.T) {
		w := request("GET", history, b, nil)
		check(w, 200, `"cash_current":true`)
		if w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "geographic-remittance") || strings.Contains(w.Body.String(), "geographic-bank") {
			t.Fatal("private cash evidence leaked")
		}
		w = request("GET", lines(c.ID, ""), b, nil)
		check(w, 200, `"next_after_postal_code":"600050"`)
		var first advertisingGeographicSourcePage
		if json.Unmarshal(w.Body.Bytes(), &first) != nil || len(first.Items) != 50 || first.Items[0].AmountMinor != 1000 {
			t.Fatal("wrong first postal page", w.Body.String())
		}
		w = request("GET", lines(c.ID, "&after_postal_code=600050"), b, nil)
		check(w, 200, `"postal_code":"600100"`)
		var last advertisingGeographicSourcePage
		if json.Unmarshal(w.Body.Bytes(), &last) != nil || len(last.Items) != 50 || last.NextAfterPostalCode != "" || first.Items[0].SourceID == last.Items[0].SourceID {
			t.Fatal("duplicate/truncated postal pages")
		}
		check(request("GET", lines(c.ID, "&after_postal_code=999999"), b, nil), 422, "ADVERTISING_CASH_REQUEST_INVALID")
		check(request("GET", history+"&before_change_id="+change("foreign-cursor"), b, nil), 422, "ADVERTISING_CASH_REQUEST_INVALID")
		check(request("GET", lines(c.ID, "&tenant_id="+tenant), b, nil), 422, "ADVERTISING_CASH_REQUEST_INVALID")
		check(request("GET", lines(change("wrong-allocation"), ""), b, nil), 404, "ADVERTISING_CASH_RECEIPT_NOT_FOUND")
	})
	t.Run("outage-rejection-and-live-role-revocation-do-not-commit", func(t *testing.T) {
		proof.claims.Reference = "allocation-two"
		pending := submit("allocation-two", 1)
		proof.offline = true
		check(approve(b, pending), 503, "ADMIN_DOMAIN_EXECUTION_FAILED")
		proof.offline = false
		proof.before = func(context.Context) error {
			w := request("POST", "/admin/api/v1/operations/"+pending.ID+"/reject", b, map[string]any{"expected_revision": 1, "reason": "Independent reviewer rejected this attribution"})
			if w.Code != 200 {
				return fmt.Errorf("reject returned %d", w.Code)
			}
			return nil
		}
		check(approve(b, pending), 409, "ADMIN_CHANGE_STALE")
		proof.before = nil
		proof.claims.Reference = "allocation-revoked"
		revoked := submit(proof.claims.Reference, 1)
		proof.before = func(ctx context.Context) error {
			_, err := root.Exec(ctx, `INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at) VALUES($1,'IN',$2,ARRAY['VIEWER'],1,clock_timestamp())`, tenant, requester.SubjectID)
			return err
		}
		check(approve(b, revoked), 403, "ADMIN_OPERATION_FORBIDDEN")
		proof.before = nil
		if _, err := root.Exec(ctx, `DELETE FROM configuration.admin_role_bindings WHERE tenant_id=$1 AND subject_id=$2`, tenant, requester.SubjectID); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("missing-history-grant-fails-readiness-and-source-reads", func(t *testing.T) {
		if _, err := root.Exec(ctx, `REVOKE SELECT ON configuration.advertising_geographic_allocation_lines FROM planext4u_admin_runtime`); err != nil {
			t.Fatal(err)
		}
		probe := geo.ReadyRead(ctx)
		response := request("GET", lines(c.ID, ""), b, nil)
		if _, err := root.Exec(ctx, `GRANT SELECT ON configuration.advertising_geographic_allocation_lines TO planext4u_admin_runtime`); err != nil {
			t.Fatal(err)
		}
		if probe == nil {
			t.Fatal("missing source grant passed readiness")
		}
		check(response, 503, "ADVERTISING_CASH_UNAVAILABLE")
	})
	t.Run("cash-changes-invalidate-proof-and-history-remains-readable-off", func(t *testing.T) {
		proof.claims.Reference = "allocation-after-debit"
		pending := submit(proof.claims.Reference, 1)
		debit := cashReq
		debit.ChangeID, debit.RemittanceReference, debit.BankMovementReference = change("debit"), "geographic-adjustment", "geographic-debit"
		if _, err := cash.ApplyAdjustment(ctx, adreconciliation.ApplyAdjustmentRequest{ApplyRequest: debit, OriginalChangeID: original.ChangeID}, guard, guard); err != nil {
			t.Fatal(err)
		}
		check(approve(b, pending), 409, "ADVERTISING_GEOGRAPHY_EVIDENCE_MISMATCH")
		check(request("GET", history, b, nil), 200, `"cash_current":false`)
		proof.claims.NetAmountMinor = 90000
		for i := range proof.claims.Lines {
			proof.claims.Lines[i].AmountMinor = 900
		}
		proof.claims.Adjustments = []adcashevidence.CashSource{{RemittanceAuthorityID: original.RemittanceAuthorityID, RemittanceReference: debit.RemittanceReference, BankAuthorityID: original.BankAuthorityID, BankMovementReference: debit.BankMovementReference, AmountMinor: 10000}}
		check(approve(b, pending), 200, `"status":"EXECUTED"`)
		check(request("GET", lines(c.ID, ""), b, nil), 200, `"amount_minor":"1000"`)
		check(request("GET", lines(pending.ID, ""), b, nil), 200, `"amount_minor":"900"`)
		check(request("GET", history+"&before_change_id="+pending.ID, b, nil), 200, c.ID)
		active = makeHandler(false)
		check(request("GET", history, b, nil), 200, `"configured":false`)
		check(request("GET", lines(c.ID, ""), b, nil), 200, `"amount_minor":"1000"`)
		var allocations, audits int
		if err := root.QueryRow(ctx, `SELECT (SELECT count(*) FROM configuration.advertising_geographic_allocations WHERE tenant_id=$1),(SELECT count(*) FROM admin.operation_events WHERE tenant_id=$1 AND action='POLICY.ATTRIBUTE_AD_GEOGRAPHIC_REVENUE' AND reason='FOUR_EYES_APPROVED')`, tenant).Scan(&allocations, &audits); err != nil || allocations != 2 || audits != 2 {
			t.Fatal("allocation and approval audit did not commit exactly once", allocations, audits, err)
		}
	})
}

type adminGeographicEvidence struct {
	now     time.Time
	claims  adcashevidence.GeographicClaims
	calls   atomic.Int32
	offline bool
	before  func(context.Context) error
}

func (f *adminGeographicEvidence) ReadRemittance(_ context.Context, l adcashevidence.Lookup) (adcashevidence.Remittance, error) {
	return adcashevidence.Remittance{Scope: l.Scope, AuthorityID: "geographic-remittance-source", Reference: l.Reference, Currency: "INR", AmountMinor: 100000, FinalizedAt: f.now.Add(-time.Hour), ObservedAt: time.Now(), EvidenceSHA256: strings.Repeat("a", 64)}, nil
}
func (f *adminGeographicEvidence) ReadBankMovement(_ context.Context, l adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
	return adcashevidence.BankMovement{Scope: l.Scope, AuthorityID: "geographic-bank-source", Reference: l.Reference, RemittanceAuthorityID: "geographic-remittance-source", RemittanceReference: "geographic-remittance", Currency: "INR", AmountMinor: 100000, SettledAt: f.now.Add(-30 * time.Minute), ObservedAt: time.Now(), EvidenceSHA256: strings.Repeat("b", 64)}, nil
}
func (f *adminGeographicEvidence) ReadPublisherAdjustment(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.PublisherAdjustment, error) {
	v, _ := f.ReadRemittance(ctx, l)
	v.AmountMinor, v.FinalizedAt = 10000, f.now.Add(-10*time.Minute)
	return adcashevidence.PublisherAdjustment{Remittance: v, OriginalRemittanceReference: "geographic-remittance"}, nil
}
func (f *adminGeographicEvidence) ReadBankDebit(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.BankDebit, error) {
	v, _ := f.ReadBankMovement(ctx, l)
	v.AmountMinor, v.RemittanceReference, v.SettledAt = 10000, "geographic-adjustment", f.now.Add(-10*time.Minute)
	return adcashevidence.BankDebit{BankMovement: v, OriginalBankMovementReference: "geographic-credit"}, nil
}
func (f *adminGeographicEvidence) ReadGeographicAllocation(ctx context.Context, _ adcashevidence.Lookup) (adcashevidence.GeographicAllocation, error) {
	f.calls.Add(1)
	if f.offline {
		return adcashevidence.GeographicAllocation{}, adcashevidence.ErrUnavailable
	}
	if f.before != nil {
		if err := f.before(ctx); err != nil {
			return adcashevidence.GeographicAllocation{}, err
		}
	}
	digest, err := adcashevidence.GeographicFingerprint(f.claims)
	return adcashevidence.GeographicAllocation{GeographicClaims: f.claims, ObservedAt: time.Now(), EvidenceSHA256: digest}, err
}
