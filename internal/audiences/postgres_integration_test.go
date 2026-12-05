//go:build integration

package audiences_test

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/audiences"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/organization"
	"github.com/yazhsab/planext4u-backend/internal/participants"
	"os"
	"sort"
	"testing"
	"time"
)

func TestPostgresAudienceStaticValidationDynamicCriteriaScheduleRecoveryAndRemoval(t *testing.T) {
	raw := os.Getenv("AUDIENCES_DATABASE_TEST_URL")
	if raw == "" {
		t.Skip("AUDIENCES_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	owner, err := pgxpool.New(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	all, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := owner.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	err = runner.Up(ctx, all, "all")
	conn.Release()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, e := c.Exec(ctx, "SET ROLE planext4u_admin_runtime")
		return e
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	now := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	service, _ := audiences.NewService(pool, func() time.Time { return now })
	if err = service.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	t.Run("actual-live-policy-and-two-person-executor", func(t *testing.T) {
		policy, _ := adminpolicy.NewService(pool, func() time.Time { return now })
		fallback, _ := adminops.NewPostgresDomainExecutor(pool, func() time.Time { return now })
		audienceExecutor, _ := adminops.NewAudiencesExecutor(service, fallback, func() time.Time { return now })
		executor, _ := adminpolicy.NewExecutor(policy, audienceExecutor)
		ops, _ := adminops.NewPostgresService(pool, func() time.Time { return now }, executor)
		ops.SetAuthorizer(policy)
		tenant := uuid.NewString()
		actor := func(role string) adminops.Principal {
			return adminops.Principal{TenantID: tenant, Country: "IN", SubjectID: uuid.NewString(), Roles: []string{role}, Capabilities: adminpolicy.DefaultAccess([]string{role}, true).Capabilities, AuthenticatedAt: now, AuthMethods: []string{"webauthn"}}
		}
		first, second := actor(adminpolicy.ProgramAdmin), actor(adminpolicy.ProgramAdmin)
		id := uuid.NewString()
		command := adminops.Command{Domain: adminops.DomainPolicy, Action: audiences.Create, TargetID: id, Payload: map[string]any{"id": id, "name": "Governed program audience", "kind": "STATIC", "enabled": true, "schedule_seconds": 0, "expected_revision": 0}, Reason: "Independent approved program review", CorrelationID: uuid.NewString()}
		stale := first
		stale.AuthenticatedAt = now.Add(-time.Hour)
		if _, err := ops.Submit(stale, command); !errors.Is(err, adminops.ErrFreshMFARequired) {
			t.Fatal("audience accepted stale MFA", err)
		}
		if _, err := ops.Submit(actor(adminpolicy.Viewer), command); !errors.Is(err, adminops.ErrForbidden) {
			t.Fatal("Viewer could create an audience", err)
		}
		pending, err := ops.Submit(first, command)
		if err != nil || pending.Status != adminops.StatusPending {
			t.Fatal(pending, err)
		}
		if _, err = ops.Approve(first, pending.ID, pending.Revision); !errors.Is(err, adminops.ErrFourEyesRequired) {
			t.Fatal("audience requester self approved", err)
		}
		if _, err = ops.Approve(second, pending.ID, pending.Revision); err != nil {
			t.Fatal("governed audience did not execute", err)
		}
		workspace, err := service.Workspace(ctx, tenant, "IN")
		if err != nil || len(workspace.Items) != 1 || workspace.Items[0].ID != id {
			t.Fatal("approved audience missing", workspace, err)
		}
	})
	tenant := uuid.NewString()
	requester, approver := uuid.NewString(), uuid.NewString()
	auth := audiences.Authorization{TenantID: tenant, Country: "IN", RequestedBy: requester, ApprovedBy: approver, Reason: "Independent participant audience acceptance"}
	apply := func(action, target string, payload any) (audiences.Authorization, []byte, error) {
		a := auth
		a.ChangeID = uuid.NewString()
		body, _ := json.Marshal(payload)
		return a, body, service.Apply(ctx, a, action, target, body)
	}
	must := func(action, target string, payload any) (audiences.Authorization, []byte) {
		t.Helper()
		a, b, e := apply(action, target, payload)
		if e != nil {
			t.Fatal(action, e)
		}
		return a, b
	}
	organizationService, _ := organization.NewService(pool, func() time.Time { return now })
	org := func(action, target string, payload any) {
		t.Helper()
		body, _ := json.Marshal(payload)
		a := organization.Authorization{TenantID: tenant, Country: "IN", ChangeID: uuid.NewString(), RequestedBy: requester, ApprovedBy: approver, Reason: auth.Reason, GlobalAuthority: true}
		if e := organizationService.Apply(ctx, a, action, target, body); e != nil {
			t.Fatal(action, e)
		}
	}
	hq, country, tn, ka, city := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	org(organization.CreateGeography, hq, organization.GeographyInput{ID: hq, Kind: "HQ", Name: "Headquarters"})
	org(organization.CreateGeography, country, organization.GeographyInput{ID: country, ParentID: hq, Kind: "COUNTRY", Code: "IN", Name: "India"})
	org(organization.CreateGeography, tn, organization.GeographyInput{ID: tn, ParentID: country, Kind: "STATE", Code: "TN", Name: "Tamil Nadu"})
	org(organization.CreateGeography, ka, organization.GeographyInput{ID: ka, ParentID: country, Kind: "STATE", Code: "KA", Name: "Karnataka"})
	org(organization.CreateGeography, city, organization.GeographyInput{ID: city, ParentID: tn, Kind: "CITY", Code: "CHENNAI", Name: "Chennai"})
	nodes := []string{uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()}
	for i, id := range nodes {
		input := organization.ReportingInput{ID: id, Level: i + 1, Name: "Audience reporting node", GeographyID: country}
		if i > 0 {
			input.ParentID = nodes[i-1]
		}
		if i == 1 {
			input.Direction = "S"
		}
		if i == 2 {
			input.GeographyID = tn
		}
		if i == 3 {
			input.GeographyID = city
			input.DivisionNumber = 1
		}
		org(organization.CreateReportingNode, id, input)
	}
	lifecycle, _ := participants.NewService(pool, func() time.Time { return now })
	participant := func(tenantID, region, primary, segment string, score int64, age int, online, primaryOrganization bool) (string, string) {
		t.Helper()
		id := uuid.NewString()
		if _, e := owner.Exec(ctx, `INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'local',$1,$3)`, id, tenantID, now.Add(-time.Duration(age)*24*time.Hour)); e != nil {
			t.Fatal(e)
		}
		a := participants.Authorization{TenantID: tenantID, Country: region, RequestedBy: requester, ApprovedBy: approver, Reason: auth.Reason}
		input := participants.Input{IdentityID: id, Roles: []string{"DISTRIBUTOR_SALES_REP", "PROGRAM_SUPPORT"}, PrimaryRole: primary, Attributes: map[string]string{"segment": segment}, Metrics: map[string]int64{"monthly_sales_minor": score}}
		body, _ := json.Marshal(input)
		a.ChangeID = uuid.NewString()
		if e := lifecycle.Apply(ctx, a, participants.Register, id, body); e != nil {
			t.Fatal(e)
		}
		if online {
			body, _ = json.Marshal(participants.StatusInput{IdentityID: id, ExpectedRevision: 1, Status: participants.Online, VerificationReference: "independent-document-review"})
			a.ChangeID = uuid.NewString()
			if e := lifecycle.Apply(ctx, a, participants.SetStatus, id, body); e != nil {
				t.Fatal(e)
			}
		}
		membership := ""
		if tenantID == tenant && region == "IN" {
			membership = uuid.NewString()
			org(organization.AssignReportingMember, membership, organization.MembershipInput{ID: membership, NodeID: nodes[3], IdentityID: id, IsPrimary: &primaryOrganization})
		}
		return id, membership
	}
	first, firstMembership := participant(tenant, "IN", "DISTRIBUTOR_SALES_REP", "gold", 1000, 100, true, true)
	secondary, _ := participant(tenant, "IN", "PROGRAM_SUPPORT", "gold", 1500, 100, true, false)
	silver, _ := participant(tenant, "IN", "DISTRIBUTOR_SALES_REP", "silver", 1000, 100, true, true)
	participant(tenant, "IN", "DISTRIBUTOR_SALES_REP", "gold", 500, 100, true, true)
	participant(tenant, "IN", "DISTRIBUTOR_SALES_REP", "gold", 1000, 2, true, true)
	registered, _ := participant(tenant, "IN", "DISTRIBUTOR_SALES_REP", "gold", 1000, 100, false, true)
	foreign, _ := participant(uuid.NewString(), "IN", "DISTRIBUTOR_SALES_REP", "gold", 1000, 100, true, true)
	wrongCountry, _ := participant(tenant, "NG", "DISTRIBUTOR_SALES_REP", "gold", 1000, 100, true, true)
	disabled, _ := participant(tenant, "IN", "DISTRIBUTOR_SALES_REP", "gold", 1000, 100, true, true)
	if _, err = owner.Exec(ctx, `UPDATE identity.identities SET disabled_at=$2 WHERE id=$1`, disabled, now); err != nil {
		t.Fatal(err)
	}
	yes := true
	staticID := uuid.NewString()
	must(audiences.Create, staticID, audiences.Input{ID: staticID, Name: "Support review list", Kind: audiences.Static, Enabled: &yes})
	if _, _, err = apply(audiences.SetMembers, staticID, audiences.MembersInput{AudienceID: staticID, ExpectedRevision: 1, IdentityIDs: []string{first, foreign}}); !errors.Is(err, audiences.ErrInvalid) {
		t.Fatal("cross-tenant batch partially accepted", err)
	}
	for _, id := range []string{wrongCountry, disabled} {
		if _, _, err = apply(audiences.SetMembers, staticID, audiences.MembersInput{AudienceID: staticID, ExpectedRevision: 1, IdentityIDs: []string{first, id}}); !errors.Is(err, audiences.ErrInvalid) {
			t.Fatal("unscoped/inactive member accepted", id, err)
		}
	}
	receipt, body := must(audiences.SetMembers, staticID, audiences.MembersInput{AudienceID: staticID, ExpectedRevision: 1, IdentityIDs: []string{first, registered}})
	failures := make(chan error, 8)
	for range 8 {
		go func() { failures <- service.Apply(ctx, receipt, audiences.SetMembers, staticID, body) }()
	}
	for range 8 {
		if e := <-failures; e != nil {
			t.Fatal("concurrent exact replay", e)
		}
	}
	changed, _ := json.Marshal(audiences.MembersInput{AudienceID: staticID, ExpectedRevision: 1, IdentityIDs: []string{first}})
	if err = service.Apply(ctx, receipt, audiences.SetMembers, staticID, changed); !errors.Is(err, audiences.ErrConflict) {
		t.Fatal("changed receipt replay accepted", err)
	}
	members := func(id string, expected ...string) {
		t.Helper()
		page, e := service.Members(ctx, tenant, "IN", id, "", 500)
		if e != nil {
			t.Fatal(e)
		}
		sort.Strings(expected)
		if len(page.Items) != len(expected) {
			t.Fatal("wrong audience members", page.Items, expected)
		}
		for i, id := range expected {
			if page.Items[i] != id {
				t.Fatal(page.Items, expected)
			}
		}
	}
	members(staticID, first, registered)
	page, err := service.Members(ctx, tenant, "IN", staticID, "", 1)
	if err != nil || len(page.Items) != 1 || page.NextCursor == "" {
		t.Fatal(page, err)
	}
	next, err := service.Members(ctx, tenant, "IN", staticID, page.NextCursor, 1)
	if err != nil || len(next.Items) != 1 || next.Items[0] == page.Items[0] || next.NextCursor != "" {
		t.Fatal(next, err)
	}
	must(audiences.SetMembers, staticID, audiences.MembersInput{AudienceID: staticID, ExpectedRevision: 2, IdentityIDs: []string{first, silver}})
	members(staticID, first, silver)
	var removed int
	if err = owner.QueryRow(ctx, `SELECT count(*) FROM configuration.audience_membership_events WHERE audience_id=$1 AND identity_id=$2 AND action='REMOVED'`, staticID, registered).Scan(&removed); err != nil || removed != 1 {
		t.Fatal("static removal audit missing", removed, err)
	}
	low, high := int64(1000), int64(2000)
	minAge, maxAge := 30, 365
	rule := audiences.Rule{Roles: []string{"DISTRIBUTOR_SALES_REP"}, PrimaryRoleOnly: true, Statuses: []string{"ONLINE"}, GeographyID: tn, ReportingNodeID: nodes[2], PrimaryOrganizationOnly: true, Attributes: map[string]string{"segment": "gold"}, Metrics: []audiences.Metric{{Key: "monthly_sales_minor", Min: &low, Max: &high}}, MinTenureDays: &minAge, MaxTenureDays: &maxAge}
	dynamicID := uuid.NewString()
	must(audiences.Create, dynamicID, audiences.Input{ID: dynamicID, Name: "Verified regional performers", Kind: audiences.Dynamic, Enabled: &yes, Rule: &rule, ScheduleSeconds: 60})
	if _, err = service.Members(ctx, tenant, "IN", dynamicID, "", 100); !errors.Is(err, audiences.ErrConflict) {
		t.Fatal("uncomputed rule exposed stale members", err)
	}
	// Eight workers compete for one due audience; exactly one commits generation1.
	start := make(chan struct{})
	type work struct {
		did bool
		err error
	}
	results := make(chan work, 8)
	for range 8 {
		go func() { <-start; did, e := service.RunOnce(ctx); results <- work{did, e} }()
	}
	close(start)
	worked := 0
	for range 8 {
		r := <-results
		if r.err != nil {
			t.Fatal(r.err)
		}
		if r.did {
			worked++
		}
	}
	if worked != 1 {
		t.Fatal("concurrent scheduler duplicated generation", worked)
	}
	members(dynamicID, first)
	// Disabling primary organization filtering includes a secondary membership
	// when the secondary job role is also explicitly permitted.
	broad := rule
	broad.PrimaryRoleOnly = false
	broad.PrimaryOrganizationOnly = false
	optionID := uuid.NewString()
	must(audiences.Create, optionID, audiences.Input{ID: optionID, Name: "All assigned roles and groups", Kind: audiences.Dynamic, Enabled: &yes, Rule: &broad, ScheduleSeconds: 60})
	must(audiences.Recompute, optionID, audiences.RevisionInput{AudienceID: optionID, ExpectedRevision: 1})
	members(optionID, first, secondary)
	broad.PrimaryRoleOnly = true
	must(audiences.Update, optionID, audiences.Input{ID: optionID, ExpectedRevision: 1, Name: "Primary job role only", Kind: audiences.Dynamic, Enabled: &yes, Rule: &broad, ScheduleSeconds: 60})
	if _, err = service.Members(ctx, tenant, "IN", optionID, "", 100); !errors.Is(err, audiences.ErrConflict) {
		t.Fatal("edited rule reused former generation", err)
	}
	must(audiences.Recompute, optionID, audiences.RevisionInput{AudienceID: optionID, ExpectedRevision: 2})
	members(optionID, first)
	must(audiences.Deactivate, optionID, audiences.RevisionInput{AudienceID: optionID, ExpectedRevision: 2})
	// Canonical geography reparenting removes members on the next durable run.
	org(organization.ReparentGeography, city, organization.ReparentInput{NodeID: city, ParentID: ka, ExpectedRevision: 1})
	now = now.Add(time.Minute)
	restarted, _ := audiences.NewService(pool, func() time.Time { return now })
	if did, e := restarted.RunOnce(ctx); e != nil || !did {
		t.Fatal("restart did not resume due recomputation", did, e)
	}
	members(dynamicID)
	org(organization.ReparentGeography, city, organization.ReparentInput{NodeID: city, ParentID: tn, ExpectedRevision: 2})
	now = now.Add(time.Minute)
	if did, e := restarted.RunOnce(ctx); e != nil || !did {
		t.Fatal(did, e)
	}
	members(dynamicID, first)
	org(organization.EndReportingMember, firstMembership, organization.MembershipEnd{MembershipID: firstMembership, ExpectedRevision: 1})
	now = now.Add(time.Minute)
	if did, e := restarted.RunOnce(ctx); e != nil || !did {
		t.Fatal(did, e)
	}
	members(dynamicID)
	// Source permission failure is not published as an empty successful segment.
	if _, err = owner.Exec(ctx, `REVOKE SELECT ON identity.participant_profiles FROM planext4u_admin_runtime`); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if did, e := restarted.RunOnce(ctx); !did || !errors.Is(e, audiences.ErrUnavailable) {
		t.Fatal("source outage silently succeeded", did, e)
	}
	if _, err = service.Members(ctx, tenant, "IN", dynamicID, "", 100); !errors.Is(err, audiences.ErrUnavailable) {
		t.Fatal("failed generation exposed stale members", err)
	}
	if did, e := restarted.RunOnce(ctx); e != nil || did {
		t.Fatal("failed generation had no durable retry backoff", did, e)
	}
	if _, err = owner.Exec(ctx, `GRANT SELECT ON identity.participant_profiles TO planext4u_admin_runtime`); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if did, e := restarted.RunOnce(ctx); e != nil || !did {
		t.Fatal("authority recovery did not resume", did, e)
	}
	members(dynamicID)
	if _, err = pool.Exec(ctx, `DELETE FROM configuration.audience_membership_events WHERE audience_id=$1`, dynamicID); err == nil {
		t.Fatal("runtime can erase membership removal audit")
	}
	if _, err = pool.Exec(ctx, `UPDATE configuration.audience_commands SET reason='rewrite audit' WHERE change_id=$1`, receipt.ChangeID); err == nil {
		t.Fatal("runtime can rewrite audience approvals")
	}
	if _, err = service.Members(ctx, uuid.NewString(), "IN", staticID, "", 100); !errors.Is(err, audiences.ErrNotFound) {
		t.Fatal("member read crossed tenant", err)
	}
	if _, err = service.Members(ctx, tenant, "NG", staticID, "", 100); !errors.Is(err, audiences.ErrNotFound) {
		t.Fatal("member read crossed country", err)
	}
	workspace, err := service.Workspace(ctx, tenant, "IN")
	if err != nil || len(workspace.Items) != 3 {
		t.Fatal(workspace, err)
	}
	for _, migration := range all {
		if migration.Service == "configuration" && migration.Version == 8 {
			tx, e := owner.Begin(ctx)
			if e != nil {
				t.Fatal(e)
			}
			_, e = tx.Exec(ctx, migration.Down)
			if e == nil {
				_, e = tx.Exec(ctx, migration.Up)
			}
			tx.Rollback(ctx)
			if e != nil {
				t.Fatal("audience rollback/upgrade", e)
			}
		}
	}
}
