//go:build integration

package adminshell

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/adreconciliation"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

type feeTaxHTTPReader struct{ *cashEvidenceFixture }

func (f feeTaxHTTPReader) original(scope adcashevidence.Scope) (adcashevidence.Remittance, adcashevidence.BankMovement) {
	p := adcashevidence.Remittance{Scope: scope, AuthorityID: "remittance-reader", Reference: "remit:match", Currency: "INR", AmountMinor: 1000000, FinalizedAt: f.now.Add(-24 * time.Hour), ObservedAt: f.now}
	p.EvidenceSHA256, _ = adcashevidence.RemittanceFingerprint(p)
	a := adcashevidence.BankMovement{Scope: scope, AuthorityID: "bank-reader", Reference: "bank:match", RemittanceAuthorityID: p.AuthorityID, RemittanceReference: p.Reference, Currency: "INR", AmountMinor: p.AmountMinor, SettledAt: f.now.Add(-time.Hour), ObservedAt: f.now}
	a.EvidenceSHA256, _ = adcashevidence.BankMovementFingerprint(a)
	return p, a
}
func (f feeTaxHTTPReader) ReadRemittance(_ context.Context, l adcashevidence.Lookup) (adcashevidence.Remittance, error) {
	f.lookups.Add(1)
	if f.unavailable.Load() {
		return adcashevidence.Remittance{}, adcashevidence.ErrUnavailable
	}
	p, _ := f.original(l.Scope)
	return p, nil
}
func (f feeTaxHTTPReader) ReadBankMovement(_ context.Context, l adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
	f.lookups.Add(1)
	if f.unavailable.Load() {
		return adcashevidence.BankMovement{}, adcashevidence.ErrUnavailable
	}
	_, a := f.original(l.Scope)
	return a, nil
}
func (f feeTaxHTTPReader) statement(l adcashevidence.Lookup) adcashevidence.FeeTaxStatementClaims {
	p, a := f.original(l.Scope)
	return adcashevidence.FeeTaxStatementClaims{Scope: l.Scope, AuthorityID: p.AuthorityID, Reference: l.Reference, Currency: "INR", GrossAmountMinor: p.AmountMinor + 6360, FinalizedAt: f.now.Add(-30 * time.Minute),
		Original: adcashevidence.FeeTaxSource{Kind: "CASH_RECEIPT", PublisherAuthorityID: p.AuthorityID, PublisherReference: p.Reference, PublisherEvidenceSHA256: p.EvidenceSHA256, AccountAuthorityID: a.AuthorityID, AccountReference: a.Reference, AccountEvidenceSHA256: a.EvidenceSHA256, CashAmountMinor: p.AmountMinor, AccountingAmountMinor: p.AmountMinor, CreditCount: 1, PublisherFinalizedAt: p.FinalizedAt, AccountFinalizedAt: a.SettledAt},
		Charges: []adcashevidence.FeeTaxCharge{{Reference: "fee-private", Kind: "FEE", Treatment: "EXPENSE", DocumentReference: "document-fee-private", AmountMinor: 2000, AssessedAt: f.now.Add(-35 * time.Minute)},
			{Reference: "tax-private", Kind: "TAX", Treatment: "EXPENSE", DocumentReference: "document-tax-private", TaxJurisdiction: "IN", AmountMinor: 360, AssessedAt: f.now.Add(-35 * time.Minute)},
			{Reference: "asset-private", Kind: "TAX", Treatment: "RECOVERABLE_ASSET", DocumentReference: "document-asset-private", TaxJurisdiction: "IN", AmountMinor: 4000, AssessedAt: f.now.Add(-35 * time.Minute)}}}
}
func (f feeTaxHTTPReader) ReadFeeTaxStatement(_ context.Context, l adcashevidence.Lookup) (adcashevidence.FeeTaxStatement, error) {
	f.lookups.Add(1)
	if f.unavailable.Load() {
		return adcashevidence.FeeTaxStatement{}, adcashevidence.ErrUnavailable
	}
	p := f.statement(l)
	h, err := adcashevidence.FeeTaxStatementFingerprint(p)
	return adcashevidence.FeeTaxStatement{FeeTaxStatementClaims: p, ObservedAt: f.now, EvidenceSHA256: h}, err
}
func (f feeTaxHTTPReader) ReadFeeTaxConfirmation(c context.Context, l adcashevidence.Lookup) (adcashevidence.FeeTaxConfirmation, error) {
	f.lookups.Add(1)
	if f.beforeBank != nil {
		if err := f.beforeBank(c, l); err != nil {
			return adcashevidence.FeeTaxConfirmation{}, err
		}
	}
	if f.unavailable.Load() {
		return adcashevidence.FeeTaxConfirmation{}, adcashevidence.ErrUnavailable
	}
	p := f.statement(adcashevidence.Lookup{Scope: l.Scope, Reference: "statement:" + strings.TrimPrefix(l.Reference, "confirmation:")})
	ph, _ := adcashevidence.FeeTaxStatementFingerprint(p)
	a := adcashevidence.FeeTaxConfirmationClaims{Scope: l.Scope, AuthorityID: "bank-reader", Reference: l.Reference, PublisherAuthorityID: p.AuthorityID, StatementReference: p.Reference, StatementEvidenceSHA256: ph, AccountingPolicyReference: "private-india-accounting-policy", RecognitionBasis: adcashevidence.FeeTaxCashRecognitionBasis, Currency: "INR", ConfirmedAt: f.now.Add(-15 * time.Minute)}
	h, err := adcashevidence.FeeTaxConfirmationFingerprint(a)
	return adcashevidence.FeeTaxConfirmation{FeeTaxConfirmationClaims: a, ObservedAt: f.now, EvidenceSHA256: h}, err
}

func TestPostgresAdvertisingFeeTaxApprovalHTTPIsScopedAtomicAndRedacted(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "ADVERTISING_FEE_TAX_HTTP_DATABASE_TEST_URL")
	cfg := root.Config()
	cfg.MaxConns, cfg.MinConns = 1, 0
	cfg.AfterConnect = func(c context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(c, `SET ROLE planext4u_admin_runtime`)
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
	principal := func(tenant, country string, role Role, at time.Time) Principal {
		return Principal{SessionID: uuid.NewString(), TenantID: tenant, SubjectID: uuid.NewString(), DisplayName: "Synthetic fee reviewer", SelectedCountry: country, AllowedCountries: []string{"IN", "NG"}, Roles: []Role{role}, AuthMethods: []string{"webauthn"}, AuthenticatedAt: at}
	}
	requester, approver := principal(tenant, "IN", RoleSuperAdmin, now), principal(tenant, "IN", RoleSuperAdmin, now)
	store, _ := NewMemorySessionStore(clock)
	a, b := issue(t, store, requester), issue(t, store, approver)
	other := issue(t, store, principal(uuid.NewString(), "IN", RoleSuperAdmin, now))
	foreign := issue(t, store, principal(tenant, "NG", RoleSuperAdmin, now))
	viewer := issue(t, store, principal(tenant, "IN", RoleViewer, now))
	stale := issue(t, store, principal(tenant, "IN", RoleSuperAdmin, now.Add(-6*time.Minute)))
	enabled := false
	publisher := "p4u-publisher"
	scopes := func(tenantID, country string) (adminops.AdvertisingCashBinding, bool) {
		return adminops.AdvertisingCashBinding{Scope: adcashevidence.Scope{TenantID: tenantID, CountryCode: country, Provider: "ADMOB", PublisherID: publisher, SettlementAccountID: "receiving-account-alias"}, RemittanceAuthorityID: "remittance-reader", BankAuthorityID: "bank-reader", FeeTaxEnabled: enabled}, tenantID == tenant && country == "IN"
	}
	live, _ := adminpolicy.NewService(pool, clock)
	fallback, _ := adminops.NewPostgresDomainExecutor(pool, clock)
	reader := feeTaxHTTPReader{&cashEvidenceFixture{now: now}}
	ledger := adreconciliation.NewService(pool, reader)
	executor, _ := adminops.NewAdvertisingCashExecutor(ledger, scopes, live, fallback, clock)
	ops, _ := adminops.NewPostgresService(pool, clock, executor)
	ops.SetAuthorizer(live)
	const origin = "https://admin.planext4u.net"
	h := &Handler{sessions: store, clock: clock, policy: live, operations: ops, requireMFA: true, allowedOrigins: map[string]bool{origin: true}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /admin/api/v1/operations", h.submitOperation)
	mux.HandleFunc("POST /admin/api/v1/operations/{change_id}/approve", h.approveOperation)
	mux.HandleFunc("POST /admin/api/v1/operations/{change_id}/reject", h.rejectOperation)
	const path = "/admin/api/v1/advertising/fee-tax-statements"
	mux.HandleFunc("GET "+path, h.advertisingFeeTax(ledger, scopes, live))
	mux.HandleFunc("GET "+path+"/{change_id}/charges", h.advertisingFeeTaxCharges(ledger, live))
	request := func(method, path, token string, payload any) *httptest.ResponseRecorder {
		t.Helper()
		if payload == nil {
			return serve(mux, method, path, nil, token, "", "")
		}
		raw, _ := json.Marshal(payload)
		return serve(mux, method, path, raw, token, resolveCSRF(t, store, token), origin)
	}
	check := func(w *httptest.ResponseRecorder, code int, body string) {
		t.Helper()
		if w.Code != code || !strings.Contains(w.Body.String(), body) {
			t.Fatalf("wanted %d %q; got %d %s", code, body, w.Code, w.Body.String())
		}
	}
	post := func(token, action, target, reason string, payload map[string]any) *httptest.ResponseRecorder {
		return request("POST", "/admin/api/v1/operations", token, map[string]any{"domain": "POLICY", "action": action, "target_id": target, "reason": reason, "payload": payload})
	}
	decode := func(w *httptest.ResponseRecorder) adminops.Change {
		t.Helper()
		var c adminops.Change
		if err := json.Unmarshal(w.Body.Bytes(), &c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	approve := func(token string, c adminops.Change) *httptest.ResponseRecorder {
		return request("POST", "/admin/api/v1/operations/"+c.ID+"/approve", token, map[string]any{"expected_revision": c.Revision})
	}
	originalResponse := post(a, adminops.ActionReconcileAdCash, adminops.AdCashTarget, "Reconcile the original settled India credit", map[string]any{"remittance_reference": "remit:match", "bank_movement_reference": "bank:match"})
	check(originalResponse, 201, "PENDING_APPROVAL")
	original := decode(originalResponse)
	check(approve(b, original), 200, `"status":"EXECUTED"`)
	history := path + "?original_change_id=" + original.ID
	command := func(token, name string, revision int64, extra bool) *httptest.ResponseRecorder {
		payload := map[string]any{"statement_reference": "statement:" + name, "account_confirmation_reference": "confirmation:" + name, "expected_revision": revision}
		if extra {
			payload["amount_minor"] = "1000000"
		}
		return post(token, adminops.ActionReconcileAdFeeTax, original.ID, "Review complete source fee and tax classification", payload)
	}
	submit := func(name string, revision int64) adminops.Change {
		t.Helper()
		w := command(a, name, revision, false)
		check(w, 201, "PENDING_APPROVAL")
		c := decode(w)
		if c.Risk != adminops.RiskHigh || c.Command.Action != adminops.ActionReconcileAdFeeTax || c.Command.TargetID != original.ID {
			t.Fatal("invalid fee proposal", c)
		}
		return c
	}
	t.Run("explicit activation current permissions and MFA", func(t *testing.T) {
		before := reader.lookups.Load()
		check(command(a, "disabled", 0, false), 403, "ADMIN_OPERATION_FORBIDDEN")
		check(request("GET", history, b, nil), 200, `"configured":false`)
		enabled = true
		check(command(viewer, "viewer", 0, false), 403, "ADMIN_OPERATION_FORBIDDEN")
		check(command(foreign, "foreign", 0, false), 403, "ADMIN_OPERATION_FORBIDDEN")
		check(command(stale, "stale", 0, false), 403, "ADMIN_FRESH_MFA_REQUIRED")
		check(command(a, "caller-money", 0, true), 422, "ADMIN_OPERATION_INVALID")
		if reader.lookups.Load() != before {
			t.Fatal("denied proposal contacted sources")
		}
	})
	pending := submit("first", 0)
	check(command(a, "first", 0, false), 201, pending.ID)
	t.Run("independent approver and immutable account binding", func(t *testing.T) {
		before := reader.lookups.Load()
		check(approve(a, pending), 409, "ADMIN_FOUR_EYES_REQUIRED")
		check(approve(stale, pending), 403, "ADMIN_FRESH_MFA_REQUIRED")
		check(approve(other, pending), 404, "ADMIN_CHANGE_NOT_FOUND")
		enabled = false
		check(approve(b, pending), 403, "ADMIN_OPERATION_FORBIDDEN")
		enabled = true
		publisher = "other-publisher"
		check(approve(b, pending), 403, "ADMIN_OPERATION_FORBIDDEN")
		publisher = "p4u-publisher"
		if reader.lookups.Load() != before {
			t.Fatal("invalid approval contacted sources")
		}
	})
	for _, subject := range []string{"reject", requester.SubjectID, approver.SubjectID} {
		t.Run("withdrawal during source lookup/"+subject, func(t *testing.T) {
			c := submit("blocked-"+subject, 0)
			reader.beforeBank = func(cctx context.Context, _ adcashevidence.Lookup) error {
				if subject == "reject" {
					w := request("POST", "/admin/api/v1/operations/"+c.ID+"/reject", b, map[string]any{"expected_revision": 1, "reason": "Reject fee statement during source verification"})
					if w.Code != 200 {
						t.Errorf("reject during lookup: %s", w.Body.String())
						return adcashevidence.ErrUnavailable
					}
					return nil
				}
				_, err := root.Exec(cctx, `INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at) VALUES($1,'IN',$2,ARRAY['VIEWER'],1,clock_timestamp())`, tenant, subject)
				return err
			}
			if subject == "reject" {
				check(approve(b, c), 409, "ADMIN_CHANGE_STALE")
			} else {
				check(approve(b, c), 403, "ADMIN_OPERATION_FORBIDDEN")
				if _, err := root.Exec(ctx, `DELETE FROM configuration.admin_role_bindings WHERE tenant_id=$1 AND country='IN' AND subject_id=$2`, tenant, subject); err != nil {
					t.Fatal(err)
				}
			}
			reader.beforeBank = nil
			var effects int
			if err := root.QueryRow(ctx, `SELECT count(*) FROM configuration.advertising_fee_tax_statements WHERE change_id=$1`, c.ID).Scan(&effects); err != nil || effects != 0 {
				t.Fatal("rejected proposal left fee effects", effects, err)
			}
		})
	}
	t.Run("parallel approval and lost response recover one effect", func(t *testing.T) {
		var wg sync.WaitGroup
		responses := make(chan *httptest.ResponseRecorder, 4)
		for range 4 {
			wg.Go(func() { responses <- approve(b, pending) })
		}
		wg.Wait()
		close(responses)
		for w := range responses {
			check(w, 200, `"status":"EXECUTED"`)
		}
		before := reader.lookups.Load()
		reader.unavailable.Store(true)
		enabled = false
		check(approve(b, pending), 200, `"status":"EXECUTED"`)
		if reader.lookups.Load() != before {
			t.Fatal("exact recovery contacted unavailable sources")
		}
		reader.unavailable.Store(false)
		enabled = true
	})
	second := submit("second", 1)
	check(approve(b, second), 200, `"status":"EXECUTED"`)
	t.Run("redacted histories survive paused execution", func(t *testing.T) {
		enabled = false
		w := request("GET", history, b, nil)
		check(w, 200, `"current_revision":2`)
		check(w, 200, `"configured":false`)
		for _, raw := range []string{"document-fee-private", "document-tax-private", "document-asset-private", "statement:first", "confirmation:first", "private-india-accounting-policy", "remit:match", "bank:match"} {
			if strings.Contains(w.Body.String(), raw) {
				t.Fatal("raw source details escaped history", raw)
			}
		}
		charges := request("GET", path+"/"+pending.ID+"/charges", b, nil)
		check(charges, 200, `"treatment":"RECOVERABLE_ASSET"`)
		check(charges, 200, `"amount_minor":"4000"`)
		if strings.Contains(charges.Body.String(), "-private") {
			t.Fatal("raw document or charge reference escaped")
		}
		check(request("GET", history, other, nil), 404, "ADVERTISING_CASH_RECEIPT_NOT_FOUND")
		check(request("GET", history, viewer, nil), 403, "ADMIN_PERMISSION_FORBIDDEN")
		check(request("GET", history+"&country=NG", b, nil), 422, "ADVERTISING_CASH_REQUEST_INVALID")
		check(request("GET", path+"/"+pending.ID+"/charges", other, nil), 404, "ADVERTISING_CASH_RECEIPT_NOT_FOUND")
		check(request("GET", path+"/"+pending.ID+"/charges?tenant_id="+tenant, b, nil), 422, "ADVERTISING_CASH_REQUEST_INVALID")
	})
	t.Run("cursor and end guard are scoped", func(t *testing.T) {
		guard := func(context.Context, pgx.Tx) error { return nil }
		p, err := ledger.ListFeeTax(ctx, adreconciliation.FeeTaxHistoryRequest{TenantID: tenant, CountryCode: "IN", OriginalChangeID: original.ID, Limit: 1}, guard)
		if err != nil || len(p.Items) != 1 || p.Items[0].ChangeID != second.ID || p.CurrentRevision != 2 {
			t.Fatal("first history page", p, err)
		}
		p, err = ledger.ListFeeTax(ctx, adreconciliation.FeeTaxHistoryRequest{TenantID: tenant, CountryCode: "IN", OriginalChangeID: original.ID, BeforeChangeID: second.ID, Limit: 1}, guard)
		if err != nil || len(p.Items) != 1 || p.Items[0].ChangeID != pending.ID {
			t.Fatal("older history page", p, err)
		}
		check(request("GET", history+"&before_change_id="+original.ID, b, nil), 422, "ADVERTISING_CASH_REQUEST_INVALID")
		calls := 0
		p, err = ledger.ListFeeTax(ctx, adreconciliation.FeeTaxHistoryRequest{TenantID: tenant, CountryCode: "IN", OriginalChangeID: original.ID, Limit: 1}, func(context.Context, pgx.Tx) error {
			calls++
			if calls > 1 {
				return adreconciliation.ErrForbidden
			}
			return nil
		})
		if err == nil || len(p.Items) != 0 {
			t.Fatal("end guard exposed revoked history", p, err)
		}
	})
	var receipts, claims, audits int
	var capacity int64
	if err := root.QueryRow(ctx, `SELECT (SELECT count(*) FROM configuration.advertising_fee_tax_statements),(SELECT count(*) FROM configuration.advertising_fee_tax_claims),(SELECT count(*) FROM admin.operation_events WHERE action=$1 AND reason='FOUR_EYES_APPROVED'),(SELECT unadjusted_minor FROM configuration.advertising_cash_change_claims WHERE change_id=$2)`, "POLICY."+adminops.ActionReconcileAdFeeTax, original.ID).Scan(&receipts, &claims, &audits, &capacity); err != nil || receipts != 2 || claims != 2 || audits != 2 || capacity != 1000000 {
		t.Fatal("fee/audit effects were not atomic or changed cash", receipts, claims, audits, capacity, err)
	}
}
