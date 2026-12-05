//go:build integration

package advertising

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/gateway"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPostgresAdvertisingHTTPRuntimeSessionAndScope(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "ADVERTISING_HTTP_DATABASE_TEST_URL")
	cfg := root.Config().Copy()
	cfg.MaxConns = 1
	owner, e := OpenRuntime(ctx, cfg, "planext4u_admin_runtime", RuntimeConfig{}, true)
	if e != nil {
		t.Fatal(e)
	}
	defer owner.Close()
	runtime, e := OpenRuntime(ctx, cfg, "planext4u_commerce_runtime", RuntimeConfig{}, true)
	if e != nil {
		t.Fatal(e)
	}
	defer runtime.Close()
	for _, r := range []*Runtime{owner, runtime} {
		if e = r.Ready(ctx); e != nil {
			t.Fatal(e)
		}
	}
	if _, e = OpenRuntime(ctx, cfg, "planext4u_food_runtime", RuntimeConfig{}, true); !errors.Is(e, ErrInvalid) {
		t.Fatal("wrong owner accepted", e)
	}
	for _, c := range []RuntimeConfig{{PublisherID: "pub-1234567890123456"}, {AdmissionKeyFile: "missing"}} {
		if _, e = OpenRuntime(ctx, cfg, "planext4u_commerce_runtime", c, true); !errors.Is(e, ErrInvalid) {
			t.Fatal("partial options accepted", e)
		}
	}
	scope := Scope{TenantID: uuid.NewString(), Country: "IN", ApplicationScope: "CUSTOMER", SubjectID: uuid.NewString(), SessionID: uuid.NewString()}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, e := root.Exec(ctx, sql, args...); e != nil {
			t.Fatal(e)
		}
	}
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)VALUES($1,$2,'fixture',$1,clock_timestamp())`, scope.SubjectID, scope.TenantID)
	exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at)VALUES($1,'CUSTOMER',clock_timestamp())`, scope.SubjectID)
	session := func(id string) {
		exec(`INSERT INTO identity.sessions(id,identity_id,tenant_id,country,device_id,device_reference,authenticated_at,last_seen_at,refresh_expires_at)VALUES($1,$2,$3,$4,'synthetic-device','synthetic-device-ref',clock_timestamp(),clock_timestamp(),clock_timestamp()+interval '1 day')`, id, scope.SubjectID, scope.TenantID, scope.Country)
	}
	session(scope.SessionID)
	for _, p := range []string{"ADVERTISING", "ANALYTICS"} {
		version := strings.ToLower(p) + "-v1"
		exec(`INSERT INTO identity.consent_evidence(evidence_id,identity_id,purpose,granted,policy_version,recorded_at,version)VALUES($1,$2,$3,true,$4,clock_timestamp(),1)`, uuid.NewString(), scope.SubjectID, p, version)
	}
	provider := &advertisingFixtureProvider{owner: owner.pool, t: t, body: exampleReport()}
	owner.Service.options.Provider = provider
	terms := examplePolicy()
	id := uuid.NewString()
	raw, _ := json.Marshal(terms)
	auth := Authorization{TenantID: scope.TenantID, Country: "IN", RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), ChangeID: uuid.NewString(), Reason: "Synthetic independent HTTP runtime acceptance"}
	if e = owner.Service.Apply(ctx, auth, PublishPlacement, id, raw); e != nil {
		t.Fatal(e)
	}
	runtime.Service.options = Options{AdmissionKey: []byte("synthetic-http-admission-signing-key-32"), DiagnosticLimiter: gateway.UnlimitedLimiter{}}
	h, e := NewHandler(runtime.Service, HandlerOptions{TenantID: scope.TenantID, Countries: []string{"IN"}})
	if e != nil {
		t.Fatal(e)
	}
	request := func(method, path string, body []byte, change func(*http.Request)) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, bytes.NewReader(body))
		for k, v := range map[string]string{"Tenant": scope.TenantID, "Country": scope.Country, "Subject": scope.SubjectID, "Session": scope.SessionID, "Roles": "CUSTOMER"} {
			r.Header.Set("X-Planext4u-"+k, v)
		}
		if change != nil {
			change(r)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	path := "/v1/advertising/placements/HOME_BANNER?platform=Android"
	get := func() Placement {
		t.Helper()
		w := request("GET", path, nil, nil)
		var v Placement
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &v) != nil || !v.Enabled || v.ValidUntil == nil || v.AdmissionToken == "" {
			t.Fatal(w.Code, w.Body.String())
		}
		return v
	}
	first, second := get(), get()
	if first.AdmissionToken == second.AdmissionToken {
		t.Fatal("admissions reused across intended loads")
	}
	for _, mutate := range []func(*http.Request){func(r *http.Request) { r.Header.Set("X-Planext4u-Roles", "GUEST,CUSTOMER") }, func(r *http.Request) { r.Header.Set("X-Planext4u-Roles", "VENDOR") }, func(r *http.Request) { r.Header.Set("X-Planext4u-Country", "NG") }, func(r *http.Request) { r.Header.Set("X-Planext4u-Session", uuid.NewString()) }} {
		if w := request("GET", path, nil, mutate); w.Code != 403 {
			t.Fatal("scope accepted", w.Code, w.Body.String())
		}
	}
	for _, q := range []string{"&platform=iOS", "&application_scope=VENDOR", "&subject_id=" + scope.SubjectID} {
		if w := request("GET", path+q, nil, nil); w.Code != 422 {
			t.Fatal("untrusted query accepted", w.Code)
		}
	}
	body, _ := json.Marshal(DiagnosticInput{first.AdmissionToken, "IMPRESSION"})
	for i := 0; i < 2; i++ {
		w := request("POST", "/v1/advertising/diagnostics", body, nil)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"replay":`+[]string{"false", "true"}[i]) {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if w := request("POST", "/v1/advertising/diagnostics", []byte(`{"admission_token":"x","event_kind":"IMPRESSION","points":100}`), nil); w.Code != 422 {
		t.Fatal("client metric admitted", w.Code)
	}
	originalSession := scope.SessionID
	scope.SessionID = uuid.NewString()
	session(scope.SessionID)
	if w := request("POST", "/v1/advertising/diagnostics", body, nil); w.Code != 403 {
		t.Fatal("new session adopted original admission", w.Code, w.Body.String())
	}
	scope.SessionID = originalSession
	for _, admitted := range []bool{true, false} {
		runtime.Service.options.DiagnosticLimiter = advertisingCallbackLimiter{allow: admitted, callback: func() { exec(`UPDATE identity.sessions SET revoked_at=clock_timestamp() WHERE id=$1`, scope.SessionID) }}
		if w := request("GET", path, nil, nil); w.Code != 403 {
			t.Fatal("session revocation during limiter accepted", admitted, w.Code, w.Body.String())
		}
		exec(`UPDATE identity.sessions SET revoked_at=NULL WHERE id=$1`, scope.SessionID)
	}
	exec(`UPDATE identity.sessions SET revoked_at=clock_timestamp() WHERE id=$1`, scope.SessionID)
	runtime.Service.options.DiagnosticLimiter = gateway.UnlimitedLimiter{}
	if w := request("POST", "/v1/advertising/diagnostics", body, nil); w.Code != 403 {
		t.Fatal("revoked original session replay accepted", w.Code, w.Body.String())
	}
	if _, e = owner.pool.Exec(ctx, `SELECT identity.advertising_session_allowed($1,$2,$3,$4)`, scope.TenantID, "IN", scope.SubjectID, scope.SessionID); e == nil {
		t.Fatal("admin exposed current session authority")
	}
	// Anonymous retention is bounded across persisted scopes and owns no reader while deleting.
	exec(`UPDATE configuration.advertising_client_diagnostics SET received_at=clock_timestamp()-interval '2 days',retain_until=clock_timestamp()-interval '1 day'`)
	if n, e := owner.Service.PurgeExpiredDiagnostics(context.Background(), 1); e != nil || n != 1 {
		t.Fatal(n, e)
	}
	if owner.pool.Stat().AcquiredConns() != 0 || runtime.pool.Stat().AcquiredConns() != 0 {
		t.Fatal("owner connection retained")
	}
}
