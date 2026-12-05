//go:build integration

package adminshell

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/advertising"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type advertisingAdminProvider struct{ reports atomic.Int64 }

func (p *advertisingAdminProvider) VerifyPlacement(_ context.Context, v advertising.PlacementPolicyInput) (advertising.PlacementVerification, error) {
	return advertising.PlacementVerification{PublisherID: v.PublisherID, AppID: v.AppID, AdUnitID: v.AdUnitID, Platform: v.Platform, Format: v.Format, Currency: v.Currency, ReportingTimeZone: v.ReportingTimeZone, EvidenceSHA256: strings.Repeat("a", 64)}, nil
}
func (p *advertisingAdminProvider) Report(_ context.Context, r advertising.ReportRequest) (advertising.ProviderReport, error) {
	p.reports.Add(1)
	return advertising.ParseNetworkReport([]byte(`[{"header":{"dateRange":{"startDate":{"year":2026,"month":10,"day":1},"endDate":{"year":2026,"month":10,"day":2}},"localizationSettings":{"currencyCode":"INR","languageCode":"en-US"},"reportingTimeZone":"America/Los_Angeles"}},{"row":{"dimensionValues":{"DATE":{"value":"20261001"},"APP":{"value":"ca-app-pub-1234567890123456~1234567890"},"PLATFORM":{"value":"Android"},"COUNTRY":{"value":"IN"}},"metricValues":{"IMPRESSIONS":{"integerValue":"2"},"CLICKS":{"integerValue":"1"},"ESTIMATED_EARNINGS":{"microsValue":"1234567"}}}},{"footer":{"matchingRowCount":"1"}}]`), r, "America/Los_Angeles")
}
func TestPostgresAdvertisingAdminHTTPAndIndependentPublish(t *testing.T) {
	ctx, owner := integrationfixture.Database(t, "ADVERTISING_ADMIN_DATABASE_TEST_URL")
	pool := integrationfixture.RuntimePool(t, ctx, owner, "planext4u_admin_runtime")
	provider := &advertisingAdminProvider{}
	now := time.Now().UTC()
	clock := func() time.Time { return now }
	ads, e := advertising.NewService(pool, clock, advertising.Options{Provider: provider})
	if e != nil {
		t.Fatal(e)
	}
	live, _ := adminpolicy.NewService(pool, clock)
	fallback, _ := adminops.NewPostgresDomainExecutor(pool, clock)
	policyExec, _ := adminpolicy.NewExecutor(live, fallback)
	executor, _ := adminops.NewAdvertisingExecutor(ads, policyExec, clock)
	ops, _ := adminops.NewPostgresService(pool, clock, executor)
	ops.SetAuthorizer(live)
	tenant := uuid.NewString()
	actor := func() adminops.Principal {
		roles := []string{adminpolicy.SuperAdmin}
		return adminops.Principal{TenantID: tenant, Country: "IN", SubjectID: uuid.NewString(), Roles: roles, Capabilities: adminpolicy.DefaultAccess(roles, false).Capabilities, AuthMethods: []string{"webauthn"}, AuthenticatedAt: now}
	}
	requester, reviewer, alternate := actor(), actor(), actor()
	terms := advertising.PlacementPolicyInput{Platform: "Android", ApplicationScope: "CUSTOMER", Placement: "HOME_BANNER", Enabled: true, PublisherID: "pub-1234567890123456", AppID: "ca-app-pub-1234567890123456~1234567890", AdUnitID: "ca-app-pub-1234567890123456/1234567891", Format: "BANNER", Currency: "INR", ReportingTimeZone: "America/Los_Angeles", AdvertisingConsentPolicyVersion: "ads-v1", DiagnosticRetentionDays: 7}
	raw, _ := json.Marshal(terms)
	payload := map[string]any{}
	_ = json.Unmarshal(raw, &payload)
	id := uuid.NewString()
	command := adminops.Command{Domain: adminops.DomainPolicy, Action: advertising.PublishPlacement, TargetID: id, Reason: "Independent synthetic advertising source acceptance", CorrelationID: uuid.NewString(), Payload: payload}
	pending, e := ops.Submit(requester, command)
	if e != nil || pending.Status != adminops.StatusPending || pending.Risk != adminops.RiskHigh {
		t.Fatal(pending, e)
	}
	if _, e = ops.Approve(requester, pending.ID, pending.Revision); !errors.Is(e, adminops.ErrFourEyesRequired) {
		t.Fatal("self approval", e)
	}
	stale := reviewer
	stale.AuthenticatedAt = now.Add(-10 * time.Minute)
	if _, e = ops.Approve(stale, pending.ID, pending.Revision); !errors.Is(e, adminops.ErrFreshMFARequired) {
		t.Fatal("stale approval", e)
	}
	// Current role revocation defeats the signed session's former role/capability.
	binding, e := ops.Submit(requester, adminops.Command{Domain: adminops.DomainPolicy, Action: adminpolicy.SetAdminRoles, TargetID: reviewer.SubjectID, Reason: "Revoke advertising reviewer before independent execution", CorrelationID: uuid.NewString(), Payload: map[string]any{"subject_id": reviewer.SubjectID, "roles": []string{adminpolicy.Viewer}, "expected_revision": 0}})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = ops.Approve(alternate, binding.ID, binding.Revision); e != nil {
		t.Fatal(e)
	}
	if _, e = ops.Approve(reviewer, pending.ID, pending.Revision); !errors.Is(e, adminops.ErrForbidden) {
		t.Fatal("revoked publisher", e)
	}
	ops, _ = adminops.NewPostgresService(pool, clock, executor)
	ops.SetAuthorizer(live)
	done, e := ops.Approve(alternate, pending.ID, pending.Revision)
	if e != nil || done.Status != adminops.StatusExecuted {
		t.Fatal(done, e)
	}
	duplicate, e := ops.Submit(requester, command)
	if e != nil || duplicate.ID != pending.ID || duplicate.Status != adminops.StatusExecuted {
		t.Fatal("proposal replay", duplicate, e)
	}
	store, _ := NewMemorySessionStore(clock)
	h := &Handler{sessions: store, clock: clock, policy: live, advertising: ads, allowedOrigins: map[string]bool{"https://admin.planext4u.net": true}, requireMFA: true}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin/api/v1/advertising", h.advertisingWorkspace)
	mux.HandleFunc("POST /admin/api/v1/advertising/reports/import", h.importAdvertisingReport)
	mux.HandleFunc("GET /admin/api/v1/advertising/scenario", h.advertisingScenario)
	principal := func(p adminops.Principal) Principal {
		return Principal{SessionID: uuid.NewString(), DisplayName: "Synthetic administrator", TenantID: p.TenantID, SubjectID: p.SubjectID, SelectedCountry: p.Country, AllowedCountries: []string{"IN", "NG"}, Roles: []Role{RoleSuperAdmin}, AuthMethods: p.AuthMethods, AuthenticatedAt: p.AuthenticatedAt}
	}
	token := issue(t, store, principal(alternate))
	csrf := resolveCSRF(t, store, token)
	input := advertising.ImportInput{PolicyID: id, ExpectedRevision: 1, StartDate: "2026-10-01", EndDate: "2026-10-02"}
	body, _ := json.Marshal(input)
	path := "/admin/api/v1/advertising/reports/import"
	key := uuid.NewString()
	request := func(token, csrf, origin, key string, body []byte) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", path, bytes.NewReader(body))
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
		r.Header.Set("X-CSRF-Token", csrf)
		r.Header.Set("Origin", origin)
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	for _, v := range [][4]string{{token, "", "https://admin.planext4u.net", key}, {token, csrf, "https://outside.example", key}, {token, csrf, "https://admin.planext4u.net", ""}, {issue(t, store, principal(reviewer)), csrf, "https://admin.planext4u.net", key}} {
		if w := request(v[0], v[1], v[2], v[3], body); w.Code != 403 && w.Code != 422 {
			t.Fatal("unsafe import", w.Code, w.Body.String())
		}
	}
	if provider.reports.Load() != 0 {
		t.Fatal("unauthorized import reached provider")
	}
	for i := 0; i < 2; i++ {
		w := request(token, csrf, "https://admin.planext4u.net", key, body)
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || i == 1 && w.Header().Get("Idempotency-Replayed") != "true" {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if provider.reports.Load() != 1 {
		t.Fatal("lost ACK performed another provider observation")
	}
	permission, e := ops.Submit(requester, adminops.Command{Domain: adminops.DomainPolicy, Action: adminpolicy.SetPermission, TargetID: "matrix:IN", Reason: "Allow advertising estimate viewing without publication rights", CorrelationID: uuid.NewString(), Payload: map[string]any{"expected_revision": 0, "role": adminpolicy.Viewer, "section": adminpolicy.ProgramSetup, "action": adminpolicy.Read, "allowed": true}})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = ops.Approve(alternate, permission.ID, permission.Revision); e != nil {
		t.Fatal(e)
	}
	viewerToken := issue(t, store, principal(reviewer))
	w := serve(mux, "GET", "/admin/api/v1/advertising", nil, viewerToken, "", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"estimated_earnings_micros":"1234567"`) {
		t.Fatal(w.Code, w.Body.String())
	}
	if denied := request(viewerToken, resolveCSRF(t, store, viewerToken), "https://admin.planext4u.net", uuid.NewString(), body); denied.Code != 403 {
		t.Fatal("read-only viewer imported a report", denied.Code)
	}
	h.requireMFA = false
	old := principal(alternate)
	old.AuthenticatedAt = now.Add(-10 * time.Minute)
	old.AuthMethods = []string{"password"}
	oldToken := issue(t, store, old)
	if denied := request(oldToken, resolveCSRF(t, store, oldToken), "https://admin.planext4u.net", uuid.NewString(), body); denied.Code != 403 {
		t.Fatal("import accepted missing fresh MFA", denied.Code)
	}
	h.requireMFA = true
	scenario := "/admin/api/v1/advertising/scenario?impressions=100&ad_events=1&ctr_basis_points=100&ecpm_micros=2000000&cpc_micros=1000000&currency=INR"
	if w = serve(mux, "GET", scenario, nil, viewerToken, "", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"recognized_revenue":false`) {
		t.Fatal(w.Code, w.Body.String())
	}
	var money int
	if e = owner.QueryRow(ctx, `SELECT count(*)FROM wallet.ledger_entries WHERE tenant_id=$1`, tenant).Scan(&money); e != nil || money != 0 {
		t.Fatal("advertising evidence created earned money", money, e)
	}
	wrong := principal(alternate)
	wrong.SelectedCountry = "NG"
	wrongToken := issue(t, store, wrong)
	w = serve(mux, "GET", "/admin/api/v1/advertising", nil, wrongToken, "", "")
	if w.Code != 200 || strings.Contains(w.Body.String(), id) {
		t.Fatal("report crossed selected country", w.Code, w.Body.String())
	}
}
