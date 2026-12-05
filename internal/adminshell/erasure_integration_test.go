//go:build integration

package adminshell

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/erasureassessment"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

type assessmentReaderFunc func(context.Context, erasureassessment.Scope) (erasureassessment.Result, error)

func (f assessmentReaderFunc) Assess(ctx context.Context, scope erasureassessment.Scope) (erasureassessment.Result, error) {
	return f(ctx, scope)
}

type mediaAssessmentReaderFunc func(context.Context, erasureassessment.Scope) (erasureassessment.MediaResult, error)

func (f mediaAssessmentReaderFunc) AssessMedia(ctx context.Context, scope erasureassessment.Scope) (erasureassessment.MediaResult, error) {
	return f(ctx, scope)
}

func TestPostgresErasureRegistryGovernanceScopeAndAtomicApproval(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "ERASURE_REGISTRY_DATABASE_TEST_URL")
	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	newPool := func(name string) *pgxpool.Pool {
		t.Helper()
		cfg := root.Config()
		cfg.MaxConns, cfg.MinConns = 1, 0
		cfg.ConnConfig.RuntimeParams["application_name"] = name
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
			_, err := c.Exec(ctx, `SET ROLE planext4u_admin_runtime`)
			return err
		}
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		return pool
	}
	pool := newPool("erasure-registry-test-approver")
	var now time.Time
	if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	var advance atomic.Int64
	clock := func() time.Time { return now.Add(time.Duration(advance.Load())) }
	tenant, subject := uuid.NewString(), uuid.NewString()
	makePrincipal := func(country string, role Role) Principal {
		return Principal{SessionID: uuid.NewString(), DisplayName: "Synthetic administrator", TenantID: tenant, SubjectID: uuid.NewString(),
			SelectedCountry: country, AllowedCountries: []string{"IN", "NG"}, Roles: []Role{role}, AuthMethods: []string{"webauthn"}, AuthenticatedAt: now}
	}
	requester, approver, viewer := makePrincipal("IN", RoleSuperAdmin), makePrincipal("IN", RoleSuperAdmin), makePrincipal("IN", RoleViewer)
	makeServices := func(pool *pgxpool.Pool, enabled bool) (*adminops.PostgresService, *adminpolicy.Service, *erasurepolicy.Service) {
		t.Helper()
		registry, err := erasurepolicy.NewService(pool)
		if err != nil {
			t.Fatal(err)
		}
		if err = registry.Ready(ctx); err != nil {
			t.Fatal("registry least-privilege readiness", err)
		}
		live, _ := adminpolicy.NewService(pool, clock)
		live.SetErasureRegistryEnabled(enabled)
		fallback, _ := adminops.NewPostgresDomainExecutor(pool, clock)
		executor, _ := adminops.NewErasureExecutor(registry, live, fallback, enabled, clock)
		router, _ := adminops.NewRoutingExecutor(fallback, map[adminops.Domain]adminops.Executor{adminops.DomainPolicy: executor})
		ops, _ := adminops.NewPostgresService(pool, clock, router)
		ops.SetAuthorizer(live)
		return ops, live, registry
	}
	ops, live, registry := makeServices(pool, false)
	store, _ := NewMemorySessionStore(clock)
	origin := "https://admin.planext4u.net"
	h := &Handler{sessions: store, clock: clock, policy: live, erasureRegistry: registry, erasureRead: live, operations: ops, requireMFA: true, allowedOrigins: map[string]bool{origin: true}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin/api/v1/session", h.session)
	mux.HandleFunc("GET /admin/api/v1/policies/data-erasure", h.erasureWorkspace)
	mux.HandleFunc("POST /admin/api/v1/policies/data-erasure/preview", h.erasurePreview)
	mux.HandleFunc("POST /admin/api/v1/operations", h.submitOperation)
	mux.HandleFunc("POST /admin/api/v1/operations/{change_id}/approve", h.approveOperation)
	const workspacePath = "/admin/api/v1/policies/data-erasure"
	tokenA, tokenB := issue(t, store, requester), issue(t, store, approver)
	request := func(method, path, token string, payload any, csrf bool) *httptest.ResponseRecorder {
		t.Helper()
		var body []byte
		if payload != nil {
			body, _ = json.Marshal(payload)
		}
		if csrf {
			return serve(mux, method, path, body, token, resolveCSRF(t, store, token), origin)
		}
		return serve(mux, method, path, body, token, "", "")
	}
	command := func(token, action, id string, payload map[string]any) *httptest.ResponseRecorder {
		return request("POST", "/admin/api/v1/operations", token, map[string]any{"domain": "POLICY", "action": action, "target_id": id, "reason": "Synthetic registry control validation", "payload": payload}, true)
	}
	submit := func(action, id string, payload map[string]any) adminops.Change {
		t.Helper()
		w := command(tokenA, action, id, payload)
		var c adminops.Change
		if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &c) != nil || c.Status != adminops.StatusPending || c.Risk != adminops.RiskHigh {
			t.Fatalf("pending independent approval for %s: %d %s", action, w.Code, w.Body.String())
		}
		return c
	}
	approve := func(token string, c adminops.Change) *httptest.ResponseRecorder {
		return request("POST", "/admin/api/v1/operations/"+c.ID+"/approve", token, map[string]any{"expected_revision": c.Revision}, true)
	}
	check := func(w *httptest.ResponseRecorder, code int) {
		t.Helper()
		if w.Code != code {
			t.Fatalf("want %d, got %d: %s", code, w.Code, w.Body.String())
		}
	}
	apply := func(action, id string, input map[string]any) adminops.Change {
		t.Helper()
		c := submit(action, id, input)
		check(approve(tokenB, c), 200)
		return c
	}
	evidence := func(jurisdiction string) map[string]any {
		return map[string]any{"jurisdiction": jurisdiction, "expected_revision": 0, "reference": uuid.NewString(), "sha256": strings.Repeat("1", 64)}
	}
	check(command(tokenA, erasurepolicy.RegisterEvidence, uuid.NewString(), evidence("IN")), 403)
	ops, live, registry = makeServices(pool, true)
	h.operations, h.policy, h.erasureRegistry, h.erasureRead = ops, live, registry, live
	initial := request("GET", workspacePath, tokenB, nil, false)
	check(initial, 200)
	var empty erasurepolicy.Workspace
	if initial.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(initial.Body.Bytes(), &empty) != nil || empty.ExecutionEnabled || empty.Revision != 0 {
		t.Fatal("new registry must be empty with no execution")
	}
	check(request("GET", workspacePath+"?jurisdiction=GLOBAL", tokenB, nil, false), 403)
	check(request("GET", workspacePath+"?jurisdiction=NG", tokenB, nil, false), 422)
	check(command(issue(t, store, viewer), erasurepolicy.RegisterEvidence, uuid.NewString(), evidence("IN")), 403)

	inEvidence, releaseEvidence, globalEvidence := uuid.NewString(), uuid.NewString(), uuid.NewString()
	first := submit(erasurepolicy.RegisterEvidence, inEvidence, evidence("IN"))
	check(approve(tokenA, first), 409)
	check(approve(tokenB, first), 200)
	check(approve(tokenB, first), 200) // acknowledgement loss
	apply(erasurepolicy.RegisterEvidence, releaseEvidence, evidence("IN"))
	policy := func(jurisdiction, id, field, decision string, rev int) map[string]any {
		return map[string]any{"jurisdiction": jurisdiction, "expected_revision": rev, "catalog_fingerprint": empty.CatalogFingerprint, "evidence_id": id,
			"rules": []erasurepolicy.Rule{{FieldID: field, Trigger: "EFFECTIVE_ACCOUNT_DELETION", Decision: decision}}}
	}
	const addr = "transaction.saved_addresses"
	check(command(tokenA, erasurepolicy.PublishPolicy, erasurepolicy.PolicyID, policy("IN", inEvidence, "identity.profile", "RETAIN", 0)), 422)
	check(command(tokenA, erasurepolicy.PublishPolicy, erasurepolicy.PolicyID, policy("IN", inEvidence, addr, "ERASE", 0)), 422)
	apply(erasurepolicy.PublishPolicy, erasurepolicy.PolicyID, policy("IN", inEvidence, addr, "RETAIN", 0))
	stale := submit(erasurepolicy.PublishPolicy, erasurepolicy.PolicyID, policy("IN", inEvidence, addr, "REVIEW", 0))
	check(approve(tokenB, stale), 409)

	previewBody := func(country, owner string) map[string]any {
		return map[string]any{"jurisdiction": country, "subject_id": owner}
	}
	find := func(token, country, owner, field, decision, reason string) {
		t.Helper()
		w := request("POST", workspacePath+"/preview", token, previewBody(country, owner), true)
		check(w, 200)
		var p erasurepolicy.Preview
		if w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &p) != nil || p.SourceFacts != "NOT_CHECKED" || p.ExecutionEnabled || strings.Contains(w.Body.String(), owner) {
			t.Fatal("preview must be metadata-only and not echo the subject")
		}
		for _, f := range p.Findings {
			if f.FieldID == field {
				if f.Decision != decision || f.Reason != reason {
					t.Fatalf("preview %s/%s: want %s/%s, got %+v", country, field, decision, reason, f)
				}
				return
			}
		}
		t.Fatalf("missing scoped field %s", field)
	}
	check(request("POST", workspacePath+"/preview", tokenB, previewBody("IN", subject), false), 403)
	staleMFA := approver
	staleMFA.AuthenticatedAt = now.Add(-6 * time.Minute)
	check(request("POST", workspacePath+"/preview", issue(t, store, staleMFA), previewBody("IN", subject), true), 403)
	find(tokenB, "IN", subject, addr, "RETAIN", "REGISTERED_RETAIN_RULE")
	hold := func(jurisdiction, field, id string) map[string]any {
		return map[string]any{"jurisdiction": jurisdiction, "expected_revision": 0, "subject_id": subject, "field_id": field, "evidence_id": id, "reason_code": "LEGAL_REVIEW"}
	}
	countryHold := uuid.NewString()
	apply(erasurepolicy.PlaceHold, countryHold, hold("IN", addr, inEvidence))
	ng := approver
	ng.SelectedCountry = "NG"
	tokenNG := issue(t, store, ng)
	find(tokenNG, "NG", subject, addr, "REVIEW", "NO_ACTIVE_RULE")
	find(tokenB, "IN", subject, addr, "HELD", "CURRENT_HOLD")
	sameEvidence := submit(erasurepolicy.ReleaseHold, countryHold, map[string]any{"jurisdiction": "IN", "expected_revision": 1, "evidence_id": inEvidence})
	check(approve(tokenB, sameEvidence), 409)
	apply(erasurepolicy.RevokeEvidence, inEvidence, map[string]any{"jurisdiction": "IN", "expected_revision": 1})
	find(tokenB, "IN", subject, addr, "HELD", "CURRENT_HOLD")
	apply(erasurepolicy.ReleaseHold, countryHold, map[string]any{"jurisdiction": "IN", "expected_revision": 1, "evidence_id": releaseEvidence})
	find(tokenB, "IN", subject, addr, "REVIEW", "EVIDENCE_REFERENCE_UNAVAILABLE")
	check(approve(tokenB, first), 200) // old receipt does not restore revoked evidence
	find(tokenB, "IN", subject, addr, "REVIEW", "EVIDENCE_REFERENCE_UNAVAILABLE")

	bind := func(country, who string, roles []string) {
		mustExec(`INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at)
			VALUES($1,$2,$3,$4,1,clock_timestamp()) ON CONFLICT (tenant_id,country,subject_id)
			DO UPDATE SET roles=EXCLUDED.roles,revision=configuration.admin_role_bindings.revision+1,updated_at=clock_timestamp()`, tenant, country, who, roles)
	}
	super := []string{adminpolicy.SuperAdmin}
	for _, country := range []string{"IN", "NG"} {
		bind(country, requester.SubjectID, super)
	}
	bind("IN", approver.SubjectID, super)
	globalRegistration := submit(erasurepolicy.RegisterEvidence, globalEvidence, evidence("GLOBAL"))
	bind("IN", approver.SubjectID, []string{})
	check(approve(tokenB, globalRegistration), 403)
	bind("IN", approver.SubjectID, super)
	check(approve(tokenB, globalRegistration), 200)
	apply(erasurepolicy.PublishPolicy, erasurepolicy.PolicyID, policy("GLOBAL", globalEvidence, "identity.profile", "REVIEW", 0))
	globalHold := uuid.NewString()
	apply(erasurepolicy.PlaceHold, globalHold, hold("GLOBAL", "*", globalEvidence))
	find(tokenNG, "NG", subject, addr, "HELD", "CURRENT_HOLD")
	find(tokenB, "IN", subject, addr, "HELD", "CURRENT_HOLD")
	find(tokenB, "GLOBAL", subject, "identity.profile", "HELD", "CURRENT_HOLD")
	foreign := approver
	foreign.TenantID = uuid.NewString()
	find(issue(t, store, foreign), "IN", subject, addr, "REVIEW", "NO_ACTIVE_RULE")
	check(request("GET", workspacePath+"?jurisdiction=GLOBAL", tokenNG, nil, false), 403)

	// The admin_runtime cannot change or remove registry history. Simulate a
	// failure in the existing audit sink to prove the owner revision, command
	// state and audit outcome share one transaction.
	if _, err := pool.Exec(ctx, `DELETE FROM configuration.erasure_registry_versions WHERE false`); err == nil {
		t.Fatal("restricted runtime can delete immutable registry history")
	}
	mustExec(`CREATE FUNCTION admin.test_erasure_audit_failure() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.action='POLICY.REGISTER_ERASURE_EVIDENCE' AND NEW.outcome='SUCCEEDED' AND NEW.reason='FOUR_EYES_APPROVED'
		THEN RAISE EXCEPTION 'synthetic audit failure'; END IF; RETURN NEW; END $$`)
	mustExec(`CREATE TRIGGER test_erasure_audit_failure BEFORE INSERT ON admin.operation_events
		FOR EACH ROW EXECUTE FUNCTION admin.test_erasure_audit_failure()`)
	auditFailure := submit(erasurepolicy.RegisterEvidence, uuid.NewString(), evidence("IN"))
	check(approve(tokenB, auditFailure), 503)
	var pending bool
	if err := root.QueryRow(ctx, `SELECT c.status='PENDING_APPROVAL' AND NOT EXISTS (
		SELECT 1 FROM configuration.erasure_registry_versions WHERE change_id=c.id)
		FROM admin.changes c WHERE c.id=$1`, auditFailure.ID).Scan(&pending); err != nil || !pending {
		t.Fatal("failed audit left a committed registry event", pending, err)
	}
	mustExec(`DROP TRIGGER test_erasure_audit_failure ON admin.operation_events`)
	mustExec(`DROP FUNCTION admin.test_erasure_audit_failure()`)
	check(approve(tokenB, auditFailure), 200)

	// Wait until approval actually blocks on the registry lock. The lock
	// wait must not carry old MFA, old roles or an already rejected command
	// into a committed owner mutation.
	other, _, _ := makeServices(newPool("erasure-registry-test-reviewer"), true)
	for _, mode := range []string{"mfa", "requester-revoked", "rejected"} {
		c := submit(erasurepolicy.RegisterEvidence, uuid.NewString(), evidence("IN"))
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "erasure-registry:"+tenant); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		p := operationPrincipal(approver, nil)
		go func() { _, err := ops.Approve(p, c.ID, c.Revision); done <- err }()
		waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		blocked := false
		for !blocked && waitCtx.Err() == nil {
			err = root.QueryRow(waitCtx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
				WHERE application_name='erasure-registry-test-approver' AND wait_event_type='Lock' AND wait_event='advisory')`).Scan(&blocked)
			if err != nil {
				break
			}
			if !blocked {
				time.Sleep(5 * time.Millisecond)
			}
		}
		cancel()
		if !blocked {
			_ = tx.Rollback(ctx)
			t.Fatalf("approval did not reach lock in %s: %v", mode, err)
		}
		want := adminops.ErrForbidden
		switch mode {
		case "mfa":
			advance.Store(int64(6 * time.Minute))
			want = adminops.ErrFreshMFARequired
		case "requester-revoked":
			bind("IN", requester.SubjectID, []string{})
		case "rejected":
			if _, err = other.Reject(p, c.ID, c.Revision, "Synthetic competing rejection"); err != nil {
				_ = tx.Rollback(ctx)
				t.Fatal(err)
			}
			want = adminops.ErrRevisionConflict
		}
		if err = tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err = <-done; !errors.Is(err, want) {
			t.Fatalf("held %s: want %v, got %v", mode, want, err)
		}
		advance.Store(0)
		if mode == "requester-revoked" {
			bind("IN", requester.SubjectID, super)
		}
		var count int
		if err = root.QueryRow(ctx, `SELECT count(*) FROM configuration.erasure_registry_versions WHERE change_id=$1`, c.ID).Scan(&count); err != nil || count != 0 {
			t.Fatal("blocked operation changed owner registry", mode, count, err)
		}
	}

	t.Run("owner observation uses current administrator authority", func(t *testing.T) {
		previewPath := workspacePath + "/preview"
		facts := erasureassessment.Result{
			Jurisdiction: erasureassessment.Global, ObservedAt: now,
			Lifecycle: &erasureassessment.Lifecycle{State: erasureassessment.NotRequested},
			Fields: []erasureassessment.FieldEvidence{
				{FieldID: erasureassessment.ProfileField, Present: true, Blockers: []string{}},
				{FieldID: erasureassessment.ProviderBindingField, Present: true, Blockers: []string{}},
				{FieldID: erasureassessment.ConsentsField, Blockers: []string{}},
			},
		}
		calls := 0
		revokeAfterOwner := false
		sourceUnavailable := false
		h.identityErasureAssessment = assessmentReaderFunc(func(_ context.Context, got erasureassessment.Scope) (erasureassessment.Result, error) {
			calls++
			if got.TenantID != tenant || got.SubjectID != subject {
				t.Fatalf("unexpected owner request scope: %+v", got)
			}
			if pool.Stat().AcquiredConns() != 0 {
				t.Fatal("administrator connection held across owner request")
			}
			if revokeAfterOwner {
				bind("IN", approver.SubjectID, []string{})
			}
			if sourceUnavailable {
				return erasureassessment.Result{}, erasureassessment.ErrUnavailable
			}
			return facts, nil
		})
		defer func() { h.identityErasureAssessment = nil }()
		bind("IN", approver.SubjectID, []string{})
		check(request("POST", previewPath, tokenB, previewBody("GLOBAL", subject), true), 403)
		if calls != 0 {
			t.Fatal("owner called before global authority")
		}
		bind("IN", approver.SubjectID, super)

		w := request("POST", previewPath, tokenB, previewBody("GLOBAL", subject), true)
		check(w, 200)
		var response struct {
			erasurepolicy.Preview
			Observation identitySourceAssessment `json:"identity_source_assessment"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.ExecutionEnabled || response.SourceFacts != "PARTIAL" ||
			response.Observation.State != "OBSERVED" || response.Observation.Facts == nil || strings.Contains(w.Body.String(), subject) {
			t.Fatal("missing scoped owner facts or unexpected disclosure", err)
		}
		w = request("POST", previewPath, tokenB, previewBody("IN", subject), true)
		check(w, 200)
		if strings.Contains(w.Body.String(), "deletion_lifecycle") || !strings.Contains(w.Body.String(), `"state":"UNAVAILABLE"`) {
			t.Fatal("country response accepted an account-wide observation")
		}
		sourceUnavailable = true
		w = request("POST", previewPath, tokenB, previewBody("GLOBAL", subject), true)
		check(w, 200)
		if !strings.Contains(w.Body.String(), `"source_facts":"NOT_CHECKED"`) || !strings.Contains(w.Body.String(), `"state":"UNAVAILABLE"`) {
			t.Fatal("owner outage obscured registry-only preview")
		}
		sourceUnavailable = false
		revokeAfterOwner = true
		w = request("POST", previewPath, tokenB, previewBody("GLOBAL", subject), true)
		check(w, 403)
		if strings.Contains(w.Body.String(), "identity_source_assessment") {
			t.Fatal("owner facts disclosed after global authority was revoked")
		}
	})

	t.Run("country media facts are independent, partial and reauthorized", func(t *testing.T) {
		bind("IN", approver.SubjectID, super)
		bind("NG", approver.SubjectID, super)
		withRegistry := request("GET", "/admin/api/v1/session", tokenB, nil, false)
		check(withRegistry, 200)
		if !strings.Contains(withRegistry.Body.String(), `"path":"/data-erasure"`) {
			t.Fatal("active erasure registry is missing from authorized navigation")
		}
		h.erasureRegistry = nil
		withoutRegistry := request("GET", "/admin/api/v1/session", tokenB, nil, false)
		h.erasureRegistry = registry
		check(withoutRegistry, 200)
		if strings.Contains(withoutRegistry.Body.String(), `"path":"/data-erasure"`) {
			t.Fatal("disabled erasure registry was advertised")
		}
		previewPath := workspacePath + "/preview"
		identityEntered, mediaEntered := make(chan struct{}, 1), make(chan struct{}, 1)
		concurrent, mediaUnavailable, foreignResponse, revoke := true, false, false, false
		invalidVersions := false
		var mediaCalls atomic.Int32
		await := func(ctx context.Context, entered chan struct{}) error {
			select {
			case <-entered:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		h.identityErasureAssessment = assessmentReaderFunc(func(ctx context.Context, scope erasureassessment.Scope) (erasureassessment.Result, error) {
			if concurrent && scope.Jurisdiction == "IN" {
				identityEntered <- struct{}{}
				if err := await(ctx, mediaEntered); err != nil {
					return erasureassessment.Result{}, err
				}
			}
			if scope.Jurisdiction == "GLOBAL" {
				return erasureassessment.Result{}, erasureassessment.ErrNotFound
			}
			return erasureassessment.Result{Jurisdiction: "IN", ObservedAt: now,
				Fields: []erasureassessment.FieldEvidence{{FieldID: erasureassessment.SessionHistoryField, Present: true, Blockers: []string{erasureassessment.LiveSessionBlocker}}}}, nil
		})
		h.mediaErasureAssessment = mediaAssessmentReaderFunc(func(ctx context.Context, scope erasureassessment.Scope) (erasureassessment.MediaResult, error) {
			mediaCalls.Add(1)
			if scope.TenantID != tenant || scope.Jurisdiction != "IN" || scope.SubjectID != subject || pool.Stat().AcquiredConns() != 0 {
				t.Error("media request escaped the tenant/country/subject or held an administrator connection")
				return erasureassessment.MediaResult{}, erasureassessment.ErrDenied
			}
			if concurrent {
				mediaEntered <- struct{}{}
				if err := await(ctx, identityEntered); err != nil {
					return erasureassessment.MediaResult{}, err
				}
			}
			if mediaUnavailable {
				return erasureassessment.MediaResult{}, erasureassessment.ErrUnavailable
			}
			if revoke {
				bind("IN", approver.SubjectID, []string{})
			}
			country := "IN"
			if foreignResponse {
				country = "NG"
			}
			versions := &erasureassessment.MediaVersionStorage{SampledRows: 2, WithData: 1, MarkersOnly: 1}
			if invalidVersions {
				versions.MarkersOnly++
			}
			return erasureassessment.MediaResult{Jurisdiction: country, ObservedAt: now,
				Inventory:      erasureassessment.MediaInventory{AssetRows: 2, Ready: 1, Tombstoned: 1, CleanupPending: 1},
				Storage:        erasureassessment.MediaStorage{SampledRows: 2, Present: 1, Unverified: 1, RetentionUnverified: 1, LegalHoldOn: 1},
				VersionStorage: versions}, nil
		})
		defer func() { h.identityErasureAssessment, h.mediaErasureAssessment = nil, nil }()
		check(request("POST", previewPath, tokenB, previewBody("IN", subject), false), 403)
		advance.Store(int64(6 * time.Minute))
		check(request("POST", previewPath, tokenB, previewBody("IN", subject), true), 403)
		advance.Store(0)
		if mediaCalls.Load() != 0 {
			t.Fatal("a request without CSRF or fresh MFA reached the media owner")
		}
		w := request("POST", previewPath, tokenB, previewBody("IN", subject), true)
		check(w, 200)
		var response erasurePreviewResponse
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.SourceFacts != "PARTIAL" || response.ExecutionEnabled ||
			response.Identity == nil || response.Identity.State != "OBSERVED" || response.Media == nil || response.Media.State != "OBSERVED" ||
			response.Media.Facts == nil || response.Media.Facts.Inventory.CleanupPending != 1 || response.Media.Facts.Storage.LegalHoldOn != 1 ||
			response.Media.Facts.VersionStorage == nil || response.Media.Facts.VersionStorage.MarkersOnly != 1 ||
			strings.Contains(w.Body.String(), subject) {
			t.Fatal("the country preview failed to return only the two scoped owner observations", err)
		}
		concurrent = false
		w = request("POST", previewPath, tokenB, previewBody("GLOBAL", subject), true)
		check(w, 200)
		if mediaCalls.Load() != 1 || strings.Contains(w.Body.String(), "media_source_assessment") {
			t.Fatal("global preview queried or returned country media")
		}
		for scenario := range 3 {
			mediaUnavailable, foreignResponse, invalidVersions = scenario == 0, scenario == 1, scenario == 2
			w = request("POST", previewPath, tokenB, previewBody("IN", subject), true)
			check(w, 200)
			response = erasurePreviewResponse{}
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.SourceFacts != "PARTIAL" || response.Media == nil || response.Media.State != "UNAVAILABLE" || response.Media.Facts != nil || response.Identity == nil || response.Identity.State != "OBSERVED" {
				t.Fatal("a failed or foreign media response obscured identity or exposed media facts", err)
			}
		}
		mediaUnavailable, foreignResponse, invalidVersions, revoke = false, false, false, true
		w = request("POST", previewPath, tokenB, previewBody("IN", subject), true)
		check(w, 403)
		if strings.Contains(w.Body.String(), "source_assessment") {
			t.Fatal("source observations returned after the administrator lost authority")
		}
	})
}
