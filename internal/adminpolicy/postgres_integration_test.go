//go:build integration

package adminpolicy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/adminshell"
	"github.com/yazhsab/planext4u-backend/internal/audit"
	"github.com/yazhsab/planext4u-backend/internal/configcms"
	"github.com/yazhsab/planext4u-backend/internal/governance"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

type fixture struct {
	t             *testing.T
	ctx           context.Context
	pool          *pgxpool.Pool
	policy        *adminpolicy.Service
	ops           *adminops.PostgresService
	now           time.Time
	tenant        string
	first, second adminops.Principal
}

func newFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) *fixture {
	t.Helper()
	f := &fixture{t: t, ctx: ctx, pool: pool, now: time.Now().UTC().Truncate(time.Second), tenant: uuid.NewString()}
	f.policy, _ = adminpolicy.NewService(pool, func() time.Time { return f.now })
	if err := f.policy.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	fallback, _ := adminops.NewPostgresDomainExecutor(pool, func() time.Time { return f.now })
	executor, _ := adminpolicy.NewExecutor(f.policy, fallback)
	f.ops, _ = adminops.NewPostgresService(pool, func() time.Time { return f.now }, executor)
	f.ops.SetAuthorizer(f.policy)
	f.first = f.actor(uuid.NewString(), adminpolicy.SuperAdmin)
	f.second = f.actor(uuid.NewString(), adminpolicy.SuperAdmin)
	return f
}
func (f *fixture) actor(subject, role string) adminops.Principal {
	return adminops.Principal{TenantID: f.tenant, Country: "IN", SubjectID: subject, Roles: []string{role}, Capabilities: adminpolicy.DefaultAccess([]string{role}, false).Capabilities, AuthenticatedAt: f.now, AuthMethods: []string{"webauthn"}}
}
func (f *fixture) command(action, target string, payload map[string]any) adminops.Command {
	return adminops.Command{Domain: adminops.DomainPolicy, Action: action, TargetID: target, Payload: payload, Reason: "Verified administrative policy acceptance", CorrelationID: "corr-" + uuid.NewString()}
}
func (f *fixture) govern(command adminops.Command) adminops.Change {
	f.t.Helper()
	pending, err := f.ops.Submit(f.first, command)
	if err != nil {
		f.t.Fatal(err)
	}
	if pending.Status != adminops.StatusPending {
		f.t.Fatal("policy did not require independent approval", pending)
	}
	done, err := f.ops.Approve(f.second, pending.ID, pending.Revision)
	if err != nil {
		f.t.Fatal(err)
	}
	if done.Status != adminops.StatusExecuted {
		f.t.Fatal("approved policy was not executed", done.Status)
	}
	return done
}
func (f *fixture) bind(subject string, roles []string, revision int64) adminops.Change {
	return f.govern(f.command(adminpolicy.SetAdminRoles, subject, map[string]any{"subject_id": subject, "roles": roles, "expected_revision": revision}))
}
func (f *fixture) cell(role, section, action string, allowed, global bool) adminops.Change {
	f.t.Helper()
	w, err := f.policy.Workspace(f.ctx, f.tenant, "IN")
	if err != nil {
		f.t.Fatal(err)
	}
	target := "matrix:IN"
	revision := w.Revision
	if global {
		target = "matrix:GLOBAL"
		revision = w.GlobalRevision
	}
	return f.govern(f.command(adminpolicy.SetPermission, target, map[string]any{"expected_revision": revision, "global": global, "role": role, "section": section, "action": action, "allowed": allowed}))
}

type intercept struct {
	inner  adminops.Authorizer
	change string
	once   sync.Once
	run    func()
}

func (i *intercept) Authorize(ctx context.Context, phase string, p adminops.Principal, c adminops.Change) (adminops.Principal, error) {
	current, err := i.inner.Authorize(ctx, phase, p, c)
	if err == nil && phase == "APPROVE" && c.ID == i.change {
		i.once.Do(i.run)
	}
	return current, err
}

func TestPostgresAdminPolicyLiveRevocationScopeAndGovernedMatrix(t *testing.T) {
	ctx, owner := integrationfixture.Database(t, "ADMIN_POLICY_DATABASE_TEST_URL")
	pool := integrationfixture.RuntimePool(t, ctx, owner, "planext4u_admin_runtime")

	t.Run("compare-and-swap-concurrent-writers-replay-and-country-isolation", func(t *testing.T) {
		f := newFixture(t, ctx, pool)
		var pending []adminops.Change
		for _, section := range []string{adminpolicy.ExperienceStudio, adminpolicy.IntegrationHub} {
			c, err := f.ops.Submit(f.first, f.command(adminpolicy.SetPermission, "matrix:IN", map[string]any{"expected_revision": 0, "role": adminpolicy.Viewer, "section": section, "action": adminpolicy.Read, "allowed": true}))
			if err != nil {
				t.Fatal(err)
			}
			pending = append(pending, c)
		}
		type result struct {
			change adminops.Change
			err    error
		}
		start, results := make(chan struct{}), make(chan result, 2)
		for _, p := range pending {
			go func(p adminops.Change) {
				<-start
				c, e := f.ops.Approve(f.second, p.ID, p.Revision)
				results <- result{c, e}
			}(p)
		}
		close(start)
		var executed adminops.Change
		failures := 0
		for range pending {
			r := <-results
			if r.err == nil {
				executed = r.change
			} else if errors.Is(r.err, adminops.ErrExecutionFailed) {
				failures++
			} else {
				t.Fatal(r.err)
			}
		}
		if executed.ID == "" || failures != 1 {
			t.Fatal("concurrent stale revisions both changed policy", executed.ID, failures)
		}
		workspace, err := f.policy.Workspace(ctx, f.tenant, "IN")
		if err != nil || workspace.Revision != 1 {
			t.Fatal(workspace.Revision, err)
		}
		raw, _ := json.Marshal(executed.Command.Payload)
		a := adminpolicy.Authorization{TenantID: f.tenant, Country: "IN", ChangeID: executed.ID, RequestedBy: executed.RequestedBy, ApprovedBy: f.second.SubjectID, ApprovedRoles: f.second.Roles, Reason: executed.Command.Reason}
		if err = f.policy.Apply(ctx, a, executed.Command.Action, executed.Command.TargetID, raw); err != nil {
			t.Fatal("exact persisted command could not recover by replay", err)
		}
		changed := map[string]any{}
		json.Unmarshal(raw, &changed)
		changed["allowed"] = false
		otherRaw, _ := json.Marshal(changed)
		if err = f.policy.Apply(ctx, a, executed.Command.Action, executed.Command.TargetID, otherRaw); !errors.Is(err, adminpolicy.ErrConflict) {
			t.Fatal("changed receipt replay accepted", err)
		}
		staff := f.actor(uuid.NewString(), adminpolicy.SuperAdmin)
		f.bind(staff.SubjectID, []string{}, 0)
		local, err := f.policy.Evaluate(ctx, f.tenant, "IN", staff.SubjectID, staff.Roles)
		other, otherErr := f.policy.Evaluate(ctx, f.tenant, "NG", staff.SubjectID, staff.Roles)
		if err != nil || otherErr != nil || local.Super() || !other.Super() {
			t.Fatal("binding leaked across country scope", err, otherErr)
		}
		if _, err = pool.Exec(ctx, `DELETE FROM configuration.admin_role_bindings WHERE tenant_id=$1`, f.tenant); err == nil {
			t.Fatal("runtime can delete revocation tombstones")
		}
		if _, err = pool.Exec(ctx, `UPDATE configuration.admin_policy_commands SET reason='rewrite audit' WHERE change_id=$1`, executed.ID); err == nil {
			t.Fatal("runtime can rewrite immutable command receipts")
		}
	})

	t.Run("complete-grid-independent-approval-and-live-role-revocation", func(t *testing.T) {
		f := newFixture(t, ctx, pool)
		workspace, err := f.policy.Workspace(ctx, f.tenant, "IN")
		if err != nil || len(workspace.Cells) != 360 || len(workspace.Roles) != 8 {
			t.Fatal("incomplete 8x9x5 matrix", len(workspace.Cells), err)
		}
		staff := f.actor(uuid.NewString(), adminpolicy.Viewer)
		f.bind(staff.SubjectID, []string{adminpolicy.TenantAdmin}, 0)
		access, err := f.policy.Evaluate(ctx, f.tenant, "IN", staff.SubjectID, staff.Roles)
		if err != nil || !access.Managed || !access.Allows(adminpolicy.ProgramSetup, adminpolicy.Publish) || access.Capabilities[adminpolicy.CapabilityGlobal] {
			t.Fatal(access, err)
		}
		command := f.command("PUBLISH", "policy-"+uuid.NewString(), map[string]any{"version": "acceptance-001"})
		pending, err := f.ops.Submit(staff, command)
		if err != nil || pending.Status != adminops.StatusPending {
			t.Fatal(pending, err)
		}
		f.bind(staff.SubjectID, []string{}, 1)
		if _, err = f.ops.Approve(f.second, pending.ID, pending.Revision); !errors.Is(err, adminops.ErrForbidden) {
			t.Fatal("revoked requester executed a pending change", err)
		}
		if _, err = f.ops.Submit(staff, command); !errors.Is(err, adminops.ErrForbidden) {
			t.Fatal("stale session roles revived", err)
		}
		if _, err = f.ops.Reject(f.second, pending.ID, pending.Revision, "Requester access was revoked"); err != nil {
			t.Fatal("authorized rejection of revoked request failed", err)
		}
		var records int
		if err = owner.QueryRow(ctx, `SELECT count(*) FROM admin.domain_records WHERE tenant_id=$1 AND target_id=$2`, f.tenant, command.TargetID).Scan(&records); err != nil || records != 0 {
			t.Fatal("revoked mutation reached domain", records, err)
		}
	})

	t.Run("matrix-restrictions-and-global-grants-use-current-authority", func(t *testing.T) {
		f := newFixture(t, ctx, pool)
		staff := f.actor(uuid.NewString(), adminpolicy.TenantAdmin)
		f.cell(adminpolicy.TenantAdmin, adminpolicy.ProgramSetup, adminpolicy.Publish, false, false)
		command := f.command("PUBLISH", "blocked-"+uuid.NewString(), map[string]any{"version": "acceptance-001"})
		if _, err := f.ops.Submit(staff, command); !errors.Is(err, adminops.ErrForbidden) {
			t.Fatal("matrix publish denial ignored", err)
		}
		grant := f.command(adminpolicy.SetPermission, "matrix:GLOBAL", map[string]any{"expected_revision": 0, "global": true, "role": adminpolicy.Viewer, "section": adminpolicy.IntegrationHub, "action": adminpolicy.Read, "allowed": true})
		if _, err := f.ops.Submit(staff, grant); !errors.Is(err, adminops.ErrForbidden) {
			t.Fatal("tenant administrator gained global control", err)
		}
		f.cell(adminpolicy.Viewer, adminpolicy.IntegrationHub, adminpolicy.Read, true, true)
		other, err := f.policy.Evaluate(ctx, uuid.NewString(), "NG", uuid.NewString(), []string{adminpolicy.Viewer})
		if err != nil || !other.Allows(adminpolicy.IntegrationHub, adminpolicy.Read) || other.Capabilities[adminpolicy.CapabilityGlobal] {
			t.Fatal(other, err)
		}
		f.cell(adminpolicy.Viewer, adminpolicy.IntegrationHub, adminpolicy.Read, false, false)
		local, err := f.policy.Evaluate(ctx, f.tenant, "IN", uuid.NewString(), []string{adminpolicy.Viewer})
		if err != nil || local.Allows(adminpolicy.IntegrationHub, adminpolicy.Read) {
			t.Fatal("local override ignored", local, err)
		}
		bad := f.command(adminpolicy.SetPermission, "matrix:IN", map[string]any{"expected_revision": 2, "role": adminpolicy.Viewer, "section": adminpolicy.IntegrationHub, "action": adminpolicy.Create, "allowed": true})
		pending, err := f.ops.Submit(f.first, bad)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.ops.Approve(f.second, pending.ID, pending.Revision); !errors.Is(err, adminops.ErrExecutionFailed) {
			t.Fatal("Viewer mutation configuration accepted", err)
		}
		stale := f.first
		stale.AuthenticatedAt = f.now.Add(-time.Hour)
		if _, err = f.ops.Submit(stale, grant); !errors.Is(err, adminops.ErrFreshMFARequired) {
			t.Fatal("stale policy MFA accepted", err)
		}
		if _, err = f.ops.Approve(f.first, pending.ID, pending.Revision); !errors.Is(err, adminops.ErrFourEyesRequired) {
			t.Fatal("self approval accepted", err)
		}
	})

	t.Run("dispatch-reevaluates-approver-after-concurrent-revocation", func(t *testing.T) {
		f := newFixture(t, ctx, pool)
		staff := f.actor(uuid.NewString(), adminpolicy.Viewer)
		f.bind(staff.SubjectID, []string{adminpolicy.SuperAdmin}, 0)
		main := f.command("PUBLISH", "never-dispatch-"+uuid.NewString(), map[string]any{"version": "approval-race"})
		pending, err := f.ops.Submit(f.first, main)
		if err != nil {
			t.Fatal(err)
		}
		revocation := f.command(adminpolicy.SetAdminRoles, staff.SubjectID, map[string]any{"subject_id": staff.SubjectID, "roles": []string{}, "expected_revision": 1})
		revoke, err := f.ops.Submit(f.first, revocation)
		if err != nil {
			t.Fatal(err)
		}
		fallback, _ := adminops.NewPostgresDomainExecutor(pool, func() time.Time { return f.now })
		executor, _ := adminpolicy.NewExecutor(f.policy, fallback)
		second, _ := adminops.NewPostgresService(pool, func() time.Time { return f.now }, executor)
		second.SetAuthorizer(f.policy)
		f.ops.SetAuthorizer(&intercept{inner: f.policy, change: pending.ID, run: func() {
			if _, e := second.Approve(f.second, revoke.ID, revoke.Revision); e != nil {
				t.Fatal(e)
			}
		}})
		if _, err = f.ops.Approve(staff, pending.ID, pending.Revision); !errors.Is(err, adminops.ErrForbidden) {
			t.Fatal("dispatch used cached approver powers", err)
		}
		var records int
		if err = owner.QueryRow(ctx, `SELECT count(*) FROM admin.domain_records WHERE tenant_id=$1 AND target_id=$2`, f.tenant, main.TargetID).Scan(&records); err != nil || records != 0 {
			t.Fatal("revoked approver dispatched", records, err)
		}
	})

	t.Run("http-session-cms-governance-and-revocation-are-live", func(t *testing.T) {
		f := newFixture(t, ctx, pool)
		viewer := f.actor(uuid.NewString(), adminpolicy.Viewer)
		f.bind(viewer.SubjectID, []string{adminpolicy.Viewer}, 0)
		f.cell(adminpolicy.Viewer, adminpolicy.ExperienceStudio, adminpolicy.Read, true, false)
		store, _ := adminshell.NewMemorySessionStore(func() time.Time { return f.now })
		auditPool := integrationfixture.RuntimePool(t, ctx, owner, "planext4u_audit_runtime")
		auditRepository, _ := audit.NewPostgresRepository(auditPool)
		if err := auditRepository.Ready(ctx); err != nil {
			t.Fatal(err)
		}
		auditService, _ := audit.NewService(auditRepository, func() time.Time { return f.now })
		gov, _ := governance.NewService(governance.Configuration{TenantID: f.tenant, Countries: []governance.CountryControl{{Country: "IN", Currency: "INR", Locales: []string{"en"}, FeatureFlags: map[string]bool{}}}}, func() time.Time { return f.now })
		cms, _ := configcms.NewAuthoringService(configcms.NewMemoryDraftRepository(), func() time.Time { return f.now })
		h, err := adminshell.NewHandler(adminshell.Config{Sessions: store, Audit: auditService, Operations: f.ops, Governance: gov, CMS: cms, Policy: f.policy, Clock: func() time.Time { return f.now }, AllowedOrigins: []string{"https://admin.example.invalid"}, RequireMFA: true})
		if err != nil {
			t.Fatal(err)
		}
		principal := adminshell.Principal{SubjectID: viewer.SubjectID, SessionID: uuid.NewString(), TenantID: f.tenant, DisplayName: "Synthetic Viewer", Roles: []adminshell.Role{adminshell.RoleViewer}, AllowedCountries: []string{"IN"}, SelectedCountry: "IN", AuthenticatedAt: f.now, AuthMethods: []string{"webauthn"}}
		token, err := store.Issue(principal, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		base := httptest.NewRequest(http.MethodGet, "https://admin.example.invalid/admin/api/v1/session", nil)
		base.AddCookie(&http.Cookie{Name: "__Host-p4u_admin", Value: token})
		resolved, err := store.Resolve(base)
		if err != nil {
			t.Fatal(err)
		}
		request := func(method, path string, body []byte) *httptest.ResponseRecorder {
			r := httptest.NewRequest(method, "https://admin.example.invalid"+path, bytes.NewReader(body))
			r.AddCookie(&http.Cookie{Name: "__Host-p4u_admin", Value: token})
			r.Header.Set("Origin", "https://admin.example.invalid")
			r.Header.Set("X-CSRF-Token", resolved.CSRFToken)
			r.Header.Set("X-Correlation-ID", "corr-http-policy-001")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			return w
		}
		response := request(http.MethodGet, "/admin/api/v1/session", nil)
		if response.Code != 200 {
			t.Fatal(response.Code, response.Body.String())
		}
		var session adminshell.SessionView
		if json.Unmarshal(response.Body.Bytes(), &session) != nil || len(session.Permissions) != 45 {
			t.Fatal("live permissions missing from session")
		}
		if r := request(http.MethodGet, "/admin/api/v1/cms/pages", nil); r.Code != 200 {
			t.Fatal("authorized CMS read denied", r.Code, r.Body.String())
		}
		denials := []struct {
			method, path, body, section, actions string
		}{
			{http.MethodPut, "/admin/api/v1/cms/pages/private-page-fixture/draft", `{"value":"private-cms-fixture"}`, "ADMIN_API", ""},
			{http.MethodPost, "/admin/api/v1/operations", `{"domain":"POLICY","action":"SET_SOCIAL_REWARD_POLICY","target_id":"private-target-fixture","reason":"Verified private-reason-fixture","payload":{"note":"private-payload-fixture"}}`, adminpolicy.ProgramSetup, adminpolicy.Publish},
			{http.MethodPost, "/admin/api/v1/operations", `{"domain":"FRANCHISE","action":"CREATE_CENTER","target_id":"private-target-fixture","reason":"Verified private-reason-fixture","payload":{"note":"private-payload-fixture"}}`, adminpolicy.PartnerHub, adminpolicy.Create},
		}
		for _, denial := range denials {
			r := request(denial.method, denial.path, []byte(denial.body))
			if r.Code != http.StatusForbidden {
				t.Fatal("Viewer mutation was not denied", r.Code, r.Body.String())
			}
			var problem struct {
				Error struct {
					Correlation string `json:"correlation_id"`
				} `json:"error"`
			}
			if err := json.Unmarshal(r.Body.Bytes(), &problem); err != nil || uuid.Validate(problem.Error.Correlation) != nil ||
				r.Header().Get("X-Correlation-ID") != problem.Error.Correlation {
				t.Fatal("permission denial has no matching server audit correlation", err)
			}
			events, err := auditService.Search(ctx, audit.Principal{TenantID: f.tenant, Capabilities: map[string]bool{"audit.read": true}},
				audit.SearchFilter{Country: "IN", Action: "admin.access.denied", ActorID: viewer.SubjectID})
			if err != nil || len(events.Entries) == 0 {
				t.Fatal("denial was not persisted", err)
			}
			last := events.Entries[len(events.Entries)-1]
			if last.CorrelationID != problem.Error.Correlation || last.Outcome != audit.OutcomeDenied || last.Target.ID != denial.section ||
				denial.actions != "" && last.After["required_actions"] != denial.actions {
				t.Fatalf("incorrect scoped denial audit entry: %+v", last)
			}
		}
		r := request(http.MethodGet, "/admin/api/v1/audit/events?action=admin.access.denied", nil)
		var auditPage audit.Page
		if r.Code != http.StatusOK || json.Unmarshal(r.Body.Bytes(), &auditPage) != nil || len(auditPage.Entries) != len(denials) ||
			strings.Contains(r.Body.String(), "private-") || strings.Contains(r.Body.String(), "corr-http-policy-001") {
			t.Fatal("auditor received an incomplete or unsanitized denial history", r.Code)
		}
		var submitted int
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM admin.changes WHERE tenant_id=$1 AND requested_by=$2`, f.tenant, viewer.SubjectID).Scan(&submitted); err != nil || submitted != 0 {
			t.Fatal("denied Viewer command was persisted as an operation", submitted, err)
		}
		if r := request(http.MethodGet, "/admin/api/v1/governance", nil); r.Code != 200 {
			t.Fatal("new Viewer could not use authorized masked governance read", r.Code, r.Body.String())
		}
		f.bind(viewer.SubjectID, []string{}, 1)
		if r := request(http.MethodGet, "/admin/api/v1/session", nil); r.Code != 403 {
			t.Fatal("cookie survived live binding revocation", r.Code, r.Body.String())
		}
		if r := request(http.MethodDelete, "/admin/api/v1/session", nil); r.Code != 204 {
			t.Fatal("revoked user cannot clear own session", r.Code, r.Body.String())
		}
	})
}
