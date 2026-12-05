//go:build integration

package adminshell

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/promotions"
)

func TestPostgresGovernedPromotionAdminHTTPRequiresIndependentLiveAuthority(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "PROMOTIONS_ADMIN_DATABASE_TEST_URL")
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
	defer pool.Close()
	var now time.Time
	if err = root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	clock := func() time.Time { return now }
	service, _ := promotions.NewService(pool, clock)
	live, _ := adminpolicy.NewService(pool, clock)
	fallback, _ := adminops.NewPostgresDomainExecutor(pool, clock)
	policyExecutor, _ := adminpolicy.NewExecutor(live, fallback)
	promotionExecutor, _ := adminops.NewPromotionsExecutor(service, live, true, clock)
	router, _ := adminops.NewRoutingExecutor(policyExecutor, map[adminops.Domain]adminops.Executor{adminops.DomainCampaign: promotionExecutor})
	ops, _ := adminops.NewPostgresService(pool, clock, router)
	ops.SetAuthorizer(live)
	tenant := uuid.NewString()
	principal := func() Principal {
		return Principal{SessionID: uuid.NewString(), DisplayName: "Synthetic promotion administrator", TenantID: tenant, SubjectID: uuid.NewString(), SelectedCountry: "IN", AllowedCountries: []string{"IN", "NG"}, Roles: []Role{RoleSuperAdmin}, AuthMethods: []string{"webauthn"}, AuthenticatedAt: now}
	}
	requester, reviewer, alternate := principal(), principal(), principal()
	store, _ := NewMemorySessionStore(clock)
	h := &Handler{sessions: store, clock: clock, policy: live, promotions: service, promotionsEnabled: true, operations: ops, allowedOrigins: map[string]bool{"https://admin.planext4u.net": true}, requireMFA: true}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin/api/v1/promotions", h.promotionWorkspace)
	mux.HandleFunc("GET /admin/api/v1/promotions/{promotion_id}", h.getPromotion)
	mux.HandleFunc("POST /admin/api/v1/operations", h.submitOperation)
	mux.HandleFunc("POST /admin/api/v1/operations/{change_id}/approve", h.approveOperation)
	tokenA, tokenB, tokenC := issue(t, store, requester), issue(t, store, reviewer), issue(t, store, alternate)
	post := func(path, token string, body any, safe bool) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		r := httptest.NewRequest("POST", path, bytes.NewReader(raw))
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
		r.Header.Set("X-Correlation-ID", uuid.NewString())
		if safe {
			r.Header.Set("Origin", "https://admin.planext4u.net")
			r.Header.Set("X-CSRF-Token", resolveCSRF(t, store, token))
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	submit := func(token, action, id string, payload any) adminops.Change {
		t.Helper()
		w := post("/admin/api/v1/operations", token, map[string]any{"domain": "CAMPAIGN", "action": action, "target_id": id, "reason": "Explicit synthetic governed discount acceptance", "payload": payload}, true)
		var c adminops.Change
		if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &c) != nil {
			t.Fatal(w.Code, w.Body.String())
		}
		return c
	}
	approve := func(token string, c adminops.Change) *httptest.ResponseRecorder {
		return post("/admin/api/v1/operations/"+c.ID+"/approve", token, map[string]any{"expected_revision": c.Revision}, true)
	}
	read := func(token, suffix string) *httptest.ResponseRecorder {
		return serve(mux, "GET", "/admin/api/v1/promotions"+suffix, nil, token, "", "")
	}
	terms := promotions.Terms{Code: "REVIEW10", Title: "Synthetic published discount", Currency: "INR", MinimumSubtotalMinor: 10000, DiscountBasisPoints: 1000, MaximumDiscountMinor: 3000, StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour)}
	id := uuid.NewString()
	unsafe := post("/admin/api/v1/operations", tokenA, map[string]any{"domain": "CAMPAIGN", "action": "UPSERT", "target_id": id, "reason": "Missing actual CSRF authority", "payload": promotions.DraftInput{ExpectedRevision: 0, Terms: terms}}, false)
	if unsafe.Code != 403 {
		t.Fatal("missing CSRF reached mutation", unsafe.Code)
	}
	draft := submit(tokenA, "UPSERT", id, promotions.DraftInput{ExpectedRevision: 0, Terms: terms})
	if draft.Status != adminops.StatusExecuted {
		t.Fatal("draft should not require publication", draft)
	}
	scope := promotions.Scope{TenantID: tenant, Country: "IN"}
	if _, err = service.Published(ctx, scope, terms.Code); !errors.Is(err, promotions.ErrInactive) {
		t.Fatal("draft already discounted", err)
	}
	var workspace PromotionWorkspace
	w := read(tokenB, "?limit=1")
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &workspace) != nil || len(workspace.Items) != 1 {
		t.Fatal(w.Code, w.Body.String())
	}
	row := workspace.Items[0]
	getOne := func(token, id string) *httptest.ResponseRecorder {
		return serve(mux, "GET", "/admin/api/v1/promotions/"+id, nil, token, "", "")
	}
	w = getOne(tokenB, id)
	var exact promotions.Campaign
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &exact) != nil || exact.ID != id || exact.DraftFingerprint != row.DraftFingerprint || exact.Revision != row.Revision {
		t.Fatal("exact saved campaign read", w.Code, w.Body.String())
	}
	if w = getOne(tokenB, uuid.NewString()); w.Code != 404 {
		t.Fatal("missing campaign", w.Code)
	}
	foreign := reviewer
	foreign.SelectedCountry = "NG"
	if w = getOne(issue(t, store, foreign), id); w.Code != 404 {
		t.Fatal("cross country campaign leaked", w.Code, w.Body.String())
	}
	pending := submit(tokenA, "ACTIVATE", id, promotions.PublishInput{ExpectedRevision: row.Revision, ExpectedDraftRevision: row.DraftRevision, DraftFingerprint: row.DraftFingerprint})
	if pending.Status != adminops.StatusPending || pending.Risk != adminops.RiskHigh {
		t.Fatal(pending)
	}
	if w = approve(tokenA, pending); w.Code != 409 {
		t.Fatal("self approval", w.Code, w.Body.String())
	}
	stale := reviewer
	stale.AuthenticatedAt = now.Add(-10 * time.Minute)
	if w = approve(issue(t, store, stale), pending); w.Code != 403 {
		t.Fatal("stale MFA", w.Code)
	}
	password := reviewer
	password.AuthMethods = []string{"password"}
	if w = approve(issue(t, store, password), pending); w.Code != 403 {
		t.Fatal("missing MFA", w.Code)
	}
	if w = approve(tokenB, pending); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	active, err := service.Published(ctx, scope, terms.Code)
	if err != nil || active.Revision != 2 {
		t.Fatal(active, err)
	}
	// Editing a draft cannot alter the already independently published terms.
	terms.DiscountBasisPoints = 2000
	submit(tokenA, "UPSERT", id, promotions.DraftInput{ExpectedRevision: 2, Terms: terms})
	if current, err := service.Published(ctx, scope, terms.Code); err != nil || current != active {
		t.Fatal("draft changed active terms", current, err)
	}
	if w = read(tokenA, "?limit=0"); w.Code != 422 {
		t.Fatal("unbounded query", w.Code)
	}
	other := reviewer
	other.SelectedCountry = "NG"
	w = read(issue(t, store, other), "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"items":[]`) {
		t.Fatal("country scope leak", w.Code, w.Body.String())
	}
	for _, key := range []string{"requested_by", "approved_by", "reason", "customer_identity_id", "subject_id"} {
		if strings.Contains(read(tokenA, "").Body.String(), key) {
			t.Fatal("private publication actor leaked", key)
		}
	}
	page, _ := service.List(ctx, scope, "", 10)
	pause := submit(tokenA, "PAUSE", id, promotions.PauseInput{ExpectedRevision: page.Items[0].Revision})
	// Revoke a real current role through the existing independent policy path.
	p := func(v Principal) adminops.Principal {
		roles := roleStrings(v.Roles)
		return adminops.Principal{TenantID: v.TenantID, Country: v.SelectedCountry, SubjectID: v.SubjectID, Roles: roles, AuthMethods: v.AuthMethods, AuthenticatedAt: v.AuthenticatedAt, Capabilities: adminpolicy.DefaultAccess(roles, false).Capabilities}
	}
	change, err := ops.Submit(p(requester), adminops.Command{Domain: adminops.DomainPolicy, Action: adminpolicy.SetAdminRoles, TargetID: reviewer.SubjectID, Reason: "Revoke publisher before executing pending promotion", CorrelationID: uuid.NewString(), Payload: map[string]any{"subject_id": reviewer.SubjectID, "roles": []string{adminpolicy.Viewer}, "expected_revision": 0}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ops.Approve(p(alternate), change.ID, change.Revision); err != nil {
		t.Fatal(err)
	}
	if w = approve(tokenB, pause); w.Code != 403 {
		t.Fatal("revoked signed role remained publisher", w.Code, w.Body.String())
	}
	if w = approve(tokenC, pause); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if _, err = service.Published(ctx, scope, terms.Code); !errors.Is(err, promotions.ErrInactive) {
		t.Fatal("pause left discount active", err)
	}
	if err = service.LegacyReady(ctx); err == nil {
		t.Fatal("OFF revived governed publication history")
	}
	for _, revoked := range []string{"requester", "approver", "MFA deadline"} {
		t.Run("held policy authority rechecks "+revoked, func(t *testing.T) {
			rq, ap := principal(), principal()
			var expiry time.Time
			if revoked == "MFA deadline" {
				if e := root.QueryRow(ctx, `SELECT clock_timestamp()+interval '2 seconds'`).Scan(&expiry); e != nil {
					t.Fatal(e)
				}
				ap.AuthenticatedAt = expiry.Add(-5 * time.Minute)
			}
			campaign := uuid.NewString()
			rqToken := issue(t, store, rq)
			caseTerms := terms
			caseTerms.Code = "LOCK_" + strings.ToUpper(strings.ReplaceAll(revoked, " ", "_"))
			submit(rqToken, "UPSERT", campaign, promotions.DraftInput{ExpectedRevision: 0, Terms: caseTerms})
			v, e := service.Get(ctx, scope, campaign)
			if e != nil {
				t.Fatal(e)
			}
			proposal := submit(rqToken, "ACTIVATE", campaign, promotions.PublishInput{ExpectedRevision: v.Revision, ExpectedDraftRevision: v.DraftRevision, DraftFingerprint: v.DraftFingerprint})
			held, e := root.Begin(ctx)
			if e != nil {
				t.Fatal(e)
			}
			defer held.Rollback(ctx)
			if _, e = held.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "admin-policy:"+tenant+":IN"); e != nil {
				t.Fatal(e)
			}
			var blocker int32
			if e = held.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blocker); e != nil {
				t.Fatal(e)
			}
			done := make(chan error, 1)
			go func() { _, e := ops.Approve(p(ap), proposal.ID, proposal.Revision); done <- e }()
			blocked := false
			until := time.Now().Add(5 * time.Second)
			for time.Now().Before(until) {
				if e = root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity a WHERE a.datname=current_database() AND $1=ANY(pg_blocking_pids(a.pid)) AND a.query LIKE '%pg_advisory_xact_lock_shared%')`, blocker).Scan(&blocked); e != nil {
					t.Fatal(e)
				}
				if blocked {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			if !blocked {
				t.Fatal("publisher did not reach real final live-policy lock")
			}
			if revoked == "MFA deadline" {
				var n time.Time
				until = time.Now().Add(5 * time.Second)
				for time.Now().Before(until) {
					if e = root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&n); e != nil {
						t.Fatal(e)
					}
					if !n.Before(expiry.Add(40 * time.Millisecond)) {
						break
					}
					time.Sleep(5 * time.Millisecond)
				}
				if n.Before(expiry.Add(40 * time.Millisecond)) {
					t.Fatal("database MFA deadline was not crossed")
				}
			} else {
				subject := rq.SubjectID
				if revoked == "approver" {
					subject = ap.SubjectID
				}
				// Synthetic source writer holds the same exclusive policy lock.
				if _, e = held.Exec(ctx, `INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at)VALUES($1,'IN',$2,'{}',1,clock_timestamp())`, tenant, subject); e != nil {
					t.Fatal(e)
				}
			}
			if e = held.Commit(ctx); e != nil {
				t.Fatal(e)
			}
			if e = <-done; !errors.Is(e, adminops.ErrExecutionFailed) {
				t.Fatal("revoked authority published after wait", e)
			}
			v, e = service.Get(ctx, scope, campaign)
			if e != nil || v.Published != nil || v.Revision != 1 {
				t.Fatal("denied publication changed draft", v, e)
			}
			var count int
			if e = root.QueryRow(ctx, `SELECT count(*)FROM commerce.promotion_campaign_commands WHERE change_id=$1`, proposal.ID).Scan(&count); e != nil || count != 0 {
				t.Fatal("revoked command receipt persisted", count, e)
			}
		})
	}
	if _, err = root.Exec(ctx, `REVOKE SELECT ON commerce.promotion_campaign_versions FROM planext4u_admin_runtime`); err != nil {
		t.Fatal(err)
	}
	w = read(tokenA, "")
	_, restore := root.Exec(ctx, `GRANT SELECT ON commerce.promotion_campaign_versions TO planext4u_admin_runtime`)
	if restore != nil {
		t.Fatal(restore)
	}
	if w.Code != 503 {
		t.Fatal("source outage became empty workspace", w.Code, w.Body.String())
	}
	h.promotionsEnabled = false
	w = read(tokenA, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"enabled":false`) || !strings.Contains(w.Body.String(), `"items":[]`) {
		t.Fatal("disabled workspace queried unavailable authority", w.Code, w.Body.String())
	}
}
