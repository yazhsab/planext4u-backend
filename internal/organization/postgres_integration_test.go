//go:build integration

package organization

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

func TestPostgresOrganizationHierarchyGeographyMembershipReplayAndIsolation(t *testing.T) {
	raw := os.Getenv("ORGANIZATION_DATABASE_TEST_URL")
	if raw == "" {
		t.Skip("ORGANIZATION_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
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
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	if err = runner.Up(ctx, all, "all"); err != nil {
		t.Fatal(err)
	}
	conn.Release()
	cfg, err := pgxpool.ParseConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, e := c.Exec(ctx, "SET ROLE planext4u_admin_runtime")
		return e
	}
	restricted, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer restricted.Close()
	now := time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)
	service, _ := NewService(restricted, func() time.Time { return now })
	if err = service.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	a := Authorization{TenantID: uuid.NewString(), Country: "IN", RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Verified organization acceptance fixture", GlobalAuthority: true}
	apply := func(auth Authorization, action, target string, input any) Authorization {
		t.Helper()
		auth.ChangeID = uuid.NewString()
		payload, _ := json.Marshal(input)
		if e := service.Apply(ctx, auth, action, target, payload); e != nil {
			t.Fatalf("%s: %v", action, e)
		}
		return auth
	}
	reject := func(auth Authorization, action, target string, input any, want error) {
		t.Helper()
		auth.ChangeID = uuid.NewString()
		payload, _ := json.Marshal(input)
		if e := service.Apply(ctx, auth, action, target, payload); !errors.Is(e, want) {
			t.Fatalf("%s expected %v, got %v", action, want, e)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, e := pool.Exec(ctx, query, args...); e != nil {
			t.Fatal(e)
		}
	}
	hq, country, tn, ka, city := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	local := a
	local.GlobalAuthority = false
	reject(local, CreateGeography, hq, GeographyInput{ID: hq, Kind: "HQ", Name: "Global headquarters"}, ErrForbidden)
	malicious := local
	malicious.ChangeID = uuid.NewString()
	if e := service.Apply(ctx, malicious, CreateGeography, hq, []byte(fmt.Sprintf(`{"id":%q,"kind":"HQ","name":"Injected root","global_authority":true}`, hq))); !errors.Is(e, ErrInvalid) {
		t.Fatalf("payload supplied global authority: %v", e)
	}
	hqInput := GeographyInput{ID: hq, Kind: "HQ", Name: "Global headquarters"}
	hqAuth := apply(a, CreateGeography, hq, hqInput)
	hqRaw, _ := json.Marshal(hqInput)
	// Durable receipts serialize concurrent retries without creating extra roots.
	var wg sync.WaitGroup
	failures := make(chan error, 10)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); failures <- service.Apply(ctx, hqAuth, CreateGeography, hq, hqRaw) }()
	}
	wg.Wait()
	close(failures)
	for e := range failures {
		if e != nil {
			t.Fatal(e)
		}
	}
	changed := hqInput
	changed.Name = "Changed replay"
	changedRaw, _ := json.Marshal(changed)
	if e := service.Apply(ctx, hqAuth, CreateGeography, hq, changedRaw); !errors.Is(e, ErrConflict) {
		t.Fatal("changed replay", e)
	}
	self := a
	self.ApprovedBy = self.RequestedBy
	reject(self, CreateGeography, country, GeographyInput{ID: country, Kind: "COUNTRY", ParentID: hq, Name: "India"}, ErrForbidden)
	reject(local, CreateGeography, country, GeographyInput{ID: country, Kind: "COUNTRY", ParentID: hq, Name: "India"}, ErrForbidden)
	apply(a, CreateGeography, country, GeographyInput{ID: country, Kind: "COUNTRY", ParentID: hq, Code: "IN", Name: "India"})
	apply(local, CreateGeography, tn, GeographyInput{ID: tn, ParentID: country, Kind: "STATE", Code: "TN", Name: "தமிழ்நாடு", ZoneCode: "SOUTH"})
	apply(local, CreateGeography, ka, GeographyInput{ID: ka, ParentID: country, Kind: "STATE", Code: "KA", Name: "Karnataka", ZoneCode: "SOUTH"})
	zero := int64(0)
	apply(local, CreateGeography, city, GeographyInput{ID: city, ParentID: tn, Kind: "CITY", Code: "CHENNAI", Name: "Chennai", PostalCodes: []string{"600001", "600-002"}, LatitudeMicrodegrees: &zero, LongitudeMicrodegrees: &zero, RadiusMeters: 5000})
	skip := uuid.NewString()
	reject(local, CreateGeography, skip, GeographyInput{ID: skip, ParentID: country, Kind: "CITY", Code: "SKIP", Name: "Skipped state"}, ErrConflict)
	duplicate := uuid.NewString()
	reject(local, CreateGeography, duplicate, GeographyInput{ID: duplicate, ParentID: ka, Kind: "CITY", Code: "DUPLICATE", Name: "Duplicate postal", PostalCodes: []string{"600001"}}, ErrConflict)
	geoUpdate := GeographyUpdate{NodeID: city, ExpectedRevision: 1, Name: "Chennai district", PostalCodes: []string{"600001"}}
	updateAuth := apply(local, UpdateGeography, city, geoUpdate)
	updateRaw, _ := json.Marshal(geoUpdate)
	if e := service.Apply(ctx, updateAuth, UpdateGeography, city, updateRaw); e != nil {
		t.Fatal("metadata replay", e)
	}
	reject(local, UpdateGeography, city, geoUpdate, ErrConflict)
	apply(local, ReparentGeography, city, ReparentInput{NodeID: city, ExpectedRevision: 2, ParentID: ka})
	reject(local, ReparentGeography, city, ReparentInput{NodeID: city, ExpectedRevision: 3, ParentID: city}, ErrInvalid)
	reject(local, ReparentGeography, tn, ReparentInput{NodeID: tn, ExpectedRevision: 1, ParentID: city}, ErrConflict)
	path, e := service.GeographyPath(ctx, a.TenantID, "IN", city)
	if e != nil || len(path) != 4 || path[2].ID != ka {
		t.Fatalf("wrong geographic path: %+v %v", path, e)
	}
	if ok, e := service.ContainsGeography(ctx, a.TenantID, "IN", tn, city); e != nil || ok {
		t.Fatalf("old parent retained city: %v %v", ok, e)
	}
	if ok, e := service.ContainsGeography(ctx, a.TenantID, "IN", ka, city); e != nil || !ok {
		t.Fatalf("new parent lost city: %v %v", ok, e)
	}
	resolved, e := service.GeographyForPostalCode(ctx, a.TenantID, "IN", "600-001")
	if e != nil || resolved.ID != city {
		t.Fatal("postal authority", resolved, e)
	}
	if _, e = service.GeographyForPostalCode(ctx, a.TenantID, "IN", "600002"); !errors.Is(e, ErrNotFound) {
		t.Fatal("removed postal remained assigned", e)
	}
	// Selected-country reads include shared HQ, not other-country data.
	ng := a
	ng.Country = "NG"
	ngCountry, ngState := uuid.NewString(), uuid.NewString()
	apply(ng, CreateGeography, ngCountry, GeographyInput{ID: ngCountry, ParentID: hq, Kind: "COUNTRY", Code: "NG", Name: "Nigeria"})
	apply(ng, CreateGeography, ngState, GeographyInput{ID: ngState, ParentID: ngCountry, Kind: "STATE", Code: "LA", Name: "Lagos", ZoneCode: "WEST"})
	reject(local, ReparentGeography, city, ReparentInput{NodeID: city, ExpectedRevision: 3, ParentID: ngState}, ErrNotFound)
	if _, e = restricted.Exec(ctx, `UPDATE configuration.geography_nodes SET parent_id=$2 WHERE id=$1`, city, ngState); e == nil {
		t.Fatal("database accepted cross-country parent")
	}
	if _, e = service.GeographyPath(ctx, a.TenantID, "IN", ngState); !errors.Is(e, ErrNotFound) {
		t.Fatal("other-country path exposed", e)
	}
	foreign := a
	foreign.TenantID = uuid.NewString()
	foreignID := uuid.NewString()
	reject(foreign, CreateGeography, foreignID, GeographyInput{ID: foreignID, ParentID: country, Kind: "STATE", Code: "XX", Name: "Wrong tenant"}, ErrNotFound)
	other, err := service.Workspace(ctx, foreign.TenantID, "IN")
	if err != nil || len(other.Geography) != 0 {
		t.Fatal("tenant data leaked", err)
	}
	// Follow the PRD ordered twelve-level flow. Reporting geographies are separate
	// same-country anchors, allowing a Regional node to cover a broader territory.
	nodes := make([]string, 12)
	for i := range nodes {
		nodes[i] = uuid.NewString()
		level := i + 1
		geo := city
		if level <= 2 {
			geo = country
		} else if level == 3 || level == 4 || level == 6 {
			geo = ka
		}
		v := ReportingInput{ID: nodes[i], Level: level, GeographyID: geo, Name: fmt.Sprintf("Operational level %d", level)}
		if i > 0 {
			v.ParentID = nodes[i-1]
		}
		if level == 2 || level == 6 {
			v.Direction = "S"
		}
		if level == 4 {
			v.DivisionNumber = 1
		}
		apply(local, CreateReportingNode, v.ID, v)
	}
	duplicateState := uuid.NewString()
	reject(local, CreateReportingNode, duplicateState, ReportingInput{ID: duplicateState, ParentID: nodes[1], Level: 3, GeographyID: ka, Name: "Duplicate State head"}, ErrConflict)
	badLevel := uuid.NewString()
	reject(local, CreateReportingNode, badLevel, ReportingInput{ID: badLevel, ParentID: nodes[1], Level: 4, GeographyID: ka, Name: "Skipped reporting level", DivisionNumber: 1}, ErrConflict)
	duplicateDirection := uuid.NewString()
	reject(local, CreateReportingNode, duplicateDirection, ReportingInput{ID: duplicateDirection, ParentID: nodes[0], Level: 2, GeographyID: country, Name: "Duplicate South zone", Direction: "S"}, ErrConflict)
	for n := 2; n <= 4; n++ {
		id := uuid.NewString()
		apply(local, CreateReportingNode, id, ReportingInput{ID: id, ParentID: nodes[2], Level: 4, GeographyID: ka, Name: fmt.Sprintf("Division %d", n), DivisionNumber: n})
	}
	badDivision := uuid.NewString()
	reject(local, CreateReportingNode, badDivision, ReportingInput{ID: badDivision, ParentID: nodes[2], Level: 4, GeographyID: ka, Name: "Fifth division", DivisionNumber: 5}, ErrInvalid)
	reportPath, e := service.ReportingPath(ctx, a.TenantID, "IN", nodes[11])
	if e != nil || len(reportPath) != 12 || reportPath[11].RoleCode != "END_USER" {
		t.Fatalf("incomplete PRD reporting flow: %d %v", len(reportPath), e)
	}
	areaUpdate := ReportingUpdate{NodeID: nodes[8], ExpectedRevision: 1, GeographyID: city, Name: "Area operations"}
	apply(local, UpdateReportingNode, nodes[8], areaUpdate)
	newMarketing := uuid.NewString()
	apply(local, CreateReportingNode, newMarketing, ReportingInput{ID: newMarketing, ParentID: nodes[6], Level: 8, GeographyID: city, Name: "New marketing branch"})
	apply(local, ReparentReportingNode, nodes[8], ReparentInput{NodeID: nodes[8], ExpectedRevision: 2, ParentID: newMarketing})
	if ok, e := service.ContainsReporting(ctx, a.TenantID, "IN", nodes[7], nodes[11]); e != nil || ok {
		t.Fatalf("old reporting branch retained descendants: %v %v", ok, e)
	}
	if ok, e := service.ContainsReporting(ctx, a.TenantID, "IN", newMarketing, nodes[11]); e != nil || !ok {
		t.Fatalf("new reporting branch missing descendants: %v %v", ok, e)
	}
	reject(local, ReparentReportingNode, nodes[6], ReparentInput{NodeID: nodes[6], ExpectedRevision: 1, ParentID: nodes[11]}, ErrConflict)
	if _, e = restricted.Exec(ctx, `UPDATE configuration.reporting_nodes SET role_code='SUPER_ADMIN' WHERE id=$1`, nodes[11]); e == nil {
		t.Fatal("operational data could become admin authority")
	}
	// Membership binds an existing live tenant identity; primary intervals cannot
	// overlap, and ending an interval never rewrites the identity or reporting ID.
	identity := func(tenant string, disabled *time.Time) string {
		id := uuid.NewString()
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at,disabled_at) VALUES($1,$2,'local',$3,$4,$5)`, id, tenant, "organization-"+id, now.Add(-24*time.Hour), disabled)
		return id
	}
	person := identity(a.TenantID, nil)
	primaryID, secondaryID := uuid.NewString(), uuid.NewString()
	secondary := false
	memberInput := MembershipInput{ID: primaryID, NodeID: nodes[9], IdentityID: person}
	memberAuth := apply(local, AssignReportingMember, primaryID, memberInput)
	memberRaw, _ := json.Marshal(memberInput)
	if e = service.Apply(ctx, memberAuth, AssignReportingMember, primaryID, memberRaw); e != nil {
		t.Fatal("membership replay", e)
	}
	apply(local, AssignReportingMember, secondaryID, MembershipInput{ID: secondaryID, NodeID: nodes[8], IdentityID: person, IsPrimary: &secondary})
	conflictID := uuid.NewString()
	reject(local, AssignReportingMember, conflictID, MembershipInput{ID: conflictID, NodeID: nodes[10], IdentityID: person}, ErrConflict)
	foreignPerson := identity(foreign.TenantID, nil)
	reject(local, AssignReportingMember, uuid.NewString(), MembershipInput{ID: uuid.NewString(), NodeID: nodes[9], IdentityID: foreignPerson}, ErrInvalid)
	foreignMember := uuid.NewString()
	reject(local, AssignReportingMember, foreignMember, MembershipInput{ID: foreignMember, NodeID: nodes[9], IdentityID: foreignPerson}, ErrNotFound)
	disabled := now
	disabledPerson := identity(a.TenantID, &disabled)
	disabledID := uuid.NewString()
	reject(local, AssignReportingMember, disabledID, MembershipInput{ID: disabledID, NodeID: nodes[9], IdentityID: disabledPerson}, ErrNotFound)
	now = now.Add(time.Hour)
	apply(local, EndReportingMember, primaryID, MembershipEnd{MembershipID: primaryID, ExpectedRevision: 1})
	reject(local, EndReportingMember, primaryID, MembershipEnd{MembershipID: primaryID, ExpectedRevision: 1}, ErrConflict)
	newPrimary := uuid.NewString()
	apply(local, AssignReportingMember, newPrimary, MembershipInput{ID: newPrimary, NodeID: nodes[10], IdentityID: person})
	plannedPerson := identity(a.TenantID, nil)
	plannedID := uuid.NewString()
	future := now.Add(24 * time.Hour)
	apply(local, AssignReportingMember, plannedID, MembershipInput{ID: plannedID, NodeID: nodes[11], IdentityID: plannedPerson, ValidFrom: future})
	apply(local, EndReportingMember, plannedID, MembershipEnd{MembershipID: plannedID, ExpectedRevision: 1, ValidUntil: future})
	newPlanned := uuid.NewString()
	apply(local, AssignReportingMember, newPlanned, MembershipInput{ID: newPlanned, NodeID: nodes[11], IdentityID: plannedPerson, ValidFrom: future})
	exec(`UPDATE identity.identities SET disabled_at=$2 WHERE id=$1`, person, now)
	// Add three active identities so keyset pagination traverses an actual subtree.
	for i := 0; i < 3; i++ {
		id := uuid.NewString()
		apply(local, AssignReportingMember, id, MembershipInput{ID: id, NodeID: nodes[9+i], IdentityID: identity(a.TenantID, nil)})
	}
	seen := map[string]bool{}
	cursor := ""
	for {
		page, e := service.MembersInReportingSubtree(ctx, a.TenantID, "IN", nodes[8], time.Time{}, cursor, 1)
		if e != nil {
			t.Fatal(e)
		}
		if len(page.Items) != 1 {
			t.Fatalf("wrong effective page size: %d", len(page.Items))
		}
		m := page.Items[0]
		if !m.Active || m.IdentityID == person || seen[m.ID] {
			t.Fatalf("invalid effective member: %+v", m)
		}
		seen[m.ID] = true
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if len(seen) != 3 {
		t.Fatalf("lost subtree members: %d", len(seen))
	}
	restarted, _ := NewService(restricted, func() time.Time { return now })
	w, e := restarted.Workspace(ctx, a.TenantID, "IN")
	if e != nil || len(w.RoleDefinitions) != 12 || len(w.Geography) != 5 || w.HasMore {
		t.Fatalf("restart workspace: geographies %d roles %d %v", len(w.Geography), len(w.RoleDefinitions), e)
	}
	for _, g := range w.Geography {
		if g.Country != "" && g.Country != "IN" {
			t.Fatal("country leaked", g.Country)
		}
	}
	for _, m := range w.Members {
		if m.IdentityID == person && m.Active {
			t.Fatal("disabled identity remained active")
		}
		if m.ID == plannedID && m.Active {
			t.Fatal("cancelled planned membership active")
		}
	}
	ngView, e := service.Workspace(ctx, a.TenantID, "NG")
	if e != nil || len(ngView.Geography) != 3 || len(ngView.ReportingNodes) != 0 || len(ngView.Members) != 0 {
		t.Fatalf("country isolation: %d %d %d %v", len(ngView.Geography), len(ngView.ReportingNodes), len(ngView.Members), e)
	}
	var historyCount, rootReceipts int
	if e = pool.QueryRow(ctx, `SELECT count(*) FROM configuration.organization_history WHERE tenant_id=$1`, a.TenantID).Scan(&historyCount); e != nil || historyCount < 5 {
		t.Fatalf("missing immutable history: %d %v", historyCount, e)
	}
	if e = pool.QueryRow(ctx, `SELECT count(*) FROM configuration.organization_commands WHERE change_id=$1`, hqAuth.ChangeID).Scan(&rootReceipts); e != nil || rootReceipts != 1 {
		t.Fatalf("non-idempotent root receipt: %d %v", rootReceipts, e)
	}
	for _, migration := range all {
		if !(migration.Service == "configuration" && migration.Version == 5 || migration.Service == "identity" && migration.Version == 6) {
			continue
		}
		tx, e := pool.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		if migration.Service == "configuration" {
			if _, e = tx.Exec(ctx, migration.Down); e == nil {
				_ = tx.Rollback(ctx)
				t.Fatal("schema rollback could discard organization audit history")
			}
			_ = tx.Rollback(ctx)
			tx, e = pool.Begin(ctx)
			if e != nil {
				t.Fatal(e)
			}
			var downstream bool
			if e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_constraint WHERE contype='f' AND confrelid='configuration.geography_nodes'::regclass AND conrelid NOT IN('configuration.geography_nodes'::regclass,'configuration.reporting_nodes'::regclass,'configuration.geography_postal_codes'::regclass))`).Scan(&downstream); e != nil {
				tx.Rollback(ctx)
				t.Fatal(e)
			}
			if _, e = tx.Exec(ctx, `TRUNCATE configuration.organization_history,configuration.reporting_memberships,configuration.reporting_nodes,configuration.geography_postal_codes,configuration.geography_nodes,configuration.organization_commands`); e != nil {
				_ = tx.Rollback(ctx)
				if downstream {
					var state interface{ SQLState() string }
					if errors.As(e, &state) && state.SQLState() == "0A000" {
						continue
					}
				}
				t.Fatal(e)
			}
			if downstream {
				tx.Rollback(ctx)
				t.Fatal("organization rollback preparation ignored a downstream geographic dependency")
			}
		}
		if _, e = tx.Exec(ctx, migration.Down); e == nil {
			_, e = tx.Exec(ctx, migration.Up)
		}
		_ = tx.Rollback(ctx)
		if e != nil {
			t.Fatalf("organization rollback/upgrade %s/%d: %v", migration.Service, migration.Version, e)
		}
	}
}
