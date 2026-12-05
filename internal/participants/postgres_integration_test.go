//go:build integration

package participants

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/bankverification"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

func TestPostgresParticipantLifecycleRolesHistoryReplayAndSensitiveAuthority(t *testing.T) {
	raw := os.Getenv("PARTICIPANTS_DATABASE_TEST_URL")
	if raw == "" {
		t.Skip("PARTICIPANTS_DATABASE_TEST_URL is not set")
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
	restricted := func(role string) *pgxpool.Pool {
		c, e := pgxpool.ParseConfig(raw)
		if e != nil {
			t.Fatal(e)
		}
		c.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error { _, e := conn.Exec(ctx, "SET ROLE "+role); return e }
		p, e := pgxpool.NewWithConfig(ctx, c)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(p.Close)
		return p
	}
	admin := restricted("planext4u_admin_runtime")
	bank := restricted("planext4u_bankverification_runtime")
	now := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	service, _ := NewService(admin, func() time.Time { return now })
	if err = service.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	tenant, subject := uuid.NewString(), uuid.NewString()
	a := Authorization{TenantID: tenant, Country: "IN", RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Independently reviewed operational participant"}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, e := owner.Exec(ctx, sql, args...); e != nil {
			t.Fatal(e)
		}
	}
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'local',$1,$3)`, subject, tenant, now.Add(-30*24*time.Hour))
	eligible := func(want bool) {
		t.Helper()
		got, e := service.Eligible(ctx, tenant, "IN", subject)
		if e != nil || got != want {
			t.Fatal("operational eligibility", got, e)
		}
	}
	eligible(true) // Unmanaged legacy ONLINE default, not a fabricated registration.
	apply := func(action string, payload any) (Authorization, []byte, error) {
		auth := a
		auth.ChangeID = uuid.NewString()
		body, _ := json.Marshal(payload)
		return auth, body, service.Apply(ctx, auth, action, subject, body)
	}
	input := Input{IdentityID: subject, Roles: []string{Roles[0], Roles[1]}, PrimaryRole: Roles[0], Attributes: map[string]string{"region": "south"}, Metrics: map[string]int64{"monthly_sales_minor": 150000}}
	auth, body, err := apply(Register, input)
	if err != nil {
		t.Fatal(err)
	}
	eligible(false)
	if err = service.Apply(ctx, auth, Register, subject, body); err != nil {
		t.Fatal("exact registration replay failed", err)
	}
	input.PrimaryRole = Roles[1]
	different, _ := json.Marshal(input)
	if err = service.Apply(ctx, auth, Register, subject, different); !errors.Is(err, ErrConflict) {
		t.Fatal("changed replay accepted", err)
	}
	workspace, err := service.Workspace(ctx, tenant, "IN")
	if err != nil || len(workspace.Items) != 1 || workspace.Items[0].Status != Registered || workspace.Items[0].PrimaryRole != Roles[0] || len(workspace.Items[0].Roles) != 2 || workspace.Items[0].OperationalAllowed {
		t.Fatal(workspace, err)
	}
	other, err := service.Workspace(ctx, tenant, "NG")
	if err != nil || len(other.Items) != 0 {
		t.Fatal("profile leaked across country", other, err)
	}
	if got, e := service.Eligible(ctx, uuid.NewString(), "IN", subject); e != nil || got {
		t.Fatal("identity tenant mismatch allowed", got, e)
	}
	if _, _, err = apply(SetStatus, StatusInput{IdentityID: subject, ExpectedRevision: 1, Status: Online}); !errors.Is(err, ErrForbidden) {
		t.Fatal("unverified activation accepted", err)
	}
	// Two different revision-one commands cannot both update the same profile.
	results := make(chan error, 2)
	var start sync.WaitGroup
	start.Add(1)
	for _, role := range []string{Roles[0], Roles[1]} {
		go func(role string) {
			start.Wait()
			in := input
			in.PrimaryRole = role
			in.ExpectedRevision = 1
			_, _, e := apply(Update, in)
			results <- e
		}(role)
	}
	start.Done()
	success, conflict := 0, 0
	for range 2 {
		e := <-results
		if e == nil {
			success++
		} else if errors.Is(e, ErrConflict) {
			conflict++
		} else {
			t.Fatal(e)
		}
	}
	if success != 1 || conflict != 1 {
		t.Fatal("concurrent writers bypassed revision", success, conflict)
	}
	now = now.Add(time.Minute)
	if _, _, err = apply(SetStatus, StatusInput{IdentityID: subject, ExpectedRevision: 2, Status: Online, VerificationReference: "governed-document-review-001"}); err != nil {
		t.Fatal(err)
	}
	onlineAt := now
	eligible(true)
	center, license := uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO fulfillment.franchise_centers(id,tenant_id,country,tier,name,postal_codes,radius_meters,created_at) VALUES($1,$2,'IN','MASTER','Lifecycle fixture','{600001}',200000,$3)`, center, tenant, now)
	exec(`INSERT INTO fulfillment.franchise_licenses(id,tenant_id,country,center_id,holder_id,valid_from,verification_reference,approved_by,created_at) VALUES($1,$2,'IN',$3,$4,$5,'independent-license-review',$6,$5)`, license, tenant, center, subject, now, a.ApprovedBy)
	repository, _ := bankverification.NewPostgresRepository(bank)
	scope := bankverification.Scope{TenantID: tenant, Country: "IN", Subject: subject, Role: "FRANCHISE"}
	if got, e := repository.EligibleFranchiseHolder(ctx, scope); e != nil || !got {
		t.Fatal("eligible holder cannot onboard a bank", got, e)
	}
	now = now.Add(time.Minute)
	if _, _, err = apply(SetStatus, StatusInput{IdentityID: subject, ExpectedRevision: 3, Status: Rejected}); err != nil {
		t.Fatal(err)
	}
	rejectedAt := now
	eligible(false)
	if got, e := repository.EligibleFranchiseHolder(ctx, scope); e != nil || got {
		t.Fatal("rejected holder can onboard a bank", got, e)
	}
	if _, _, err = apply(SetStatus, StatusInput{IdentityID: subject, ExpectedRevision: 4, Status: Online, VerificationReference: "unreviewed-fast-reactivation"}); !errors.Is(err, ErrForbidden) {
		t.Fatal("rejected account skipped registered review", err)
	}
	// Status-at-end uses < end: a rejection at the exclusive boundary cannot
	// retrospectively remove the holder from the just-completed earning period.
	for _, test := range []struct {
		end  time.Time
		want string
	}{{onlineAt, Registered}, {rejectedAt, Online}, {rejectedAt.Add(time.Microsecond), Rejected}} {
		var status string
		e := admin.QueryRow(ctx, `SELECT status FROM identity.participant_status_history WHERE tenant_id=$1 AND country='IN' AND identity_id=$2 AND effective_at<$3 ORDER BY effective_at DESC,revision DESC LIMIT 1`, tenant, subject, test.end).Scan(&status)
		if e != nil || status != test.want {
			t.Fatal("historical eligibility changed", status, test.want, e)
		}
	}
	history, err := service.History(ctx, tenant, "IN", subject)
	if err != nil || len(history) != 3 || history[0].Status != Rejected || history[1].VerificationReference != "governed-document-review-001" {
		t.Fatal(history, err)
	}
	if _, err = admin.Exec(ctx, `DELETE FROM identity.participant_status_events WHERE tenant_id=$1`, tenant); err == nil {
		t.Fatal("runtime can delete status history")
	}
	if _, err = admin.Exec(ctx, `UPDATE identity.participant_commands SET reason='rewrite authority' WHERE change_id=$1`, auth.ChangeID); err == nil {
		t.Fatal("runtime can rewrite approval receipts")
	}
	if _, _, err = apply(SetStatus, StatusInput{IdentityID: subject, ExpectedRevision: 4, Status: Registered}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = apply(SetStatus, StatusInput{IdentityID: subject, ExpectedRevision: 5, Status: Online, VerificationReference: "independent-rereview-002"}); err != nil {
		t.Fatal(err)
	}
	eligible(true)
	exec(`UPDATE identity.identities SET disabled_at=$2 WHERE id=$1`, subject, now)
	eligible(false)
	// A role string is descriptive business data, never an identity/admin role.
	var roles int
	if err = owner.QueryRow(ctx, `SELECT count(*) FROM identity.identity_roles WHERE identity_id=$1`, subject).Scan(&roles); err != nil || roles != 0 {
		t.Fatal("participant job role granted authentication", roles, err)
	}
	// All migrations remain reversible inside a rolled-back owner transaction.
	var classifiedDependency, classifiedGrants *migrations.Migration
	for i := range all {
		if all[i].Service == "identity" && all[i].Version == 15 {
			classifiedDependency = &all[i]
		}
		if all[i].Service == "identity" && all[i].Version == 11 {
			classifiedGrants = &all[i]
		}
	}
	for _, m := range all {
		if m.Service == "identity" && m.Version == 8 {
			tx, e := owner.Begin(ctx)
			if e != nil {
				t.Fatal(e)
			}
			// Later classified readers depend on participant_profiles. Remove the
			// owned dependent first; never use CASCADE or skip the lower probe.
			if classifiedDependency != nil {
				_, e = tx.Exec(ctx, classifiedDependency.Down)
			}
			if e == nil {
				_, e = tx.Exec(ctx, m.Down)
			}
			if e == nil {
				_, e = tx.Exec(ctx, m.Up)
			}
			// Recreating the lower function also recreates its ACL. Restore the
			// existing classified grant contract before rebuilding the new reader.
			if e == nil && classifiedGrants != nil {
				_, e = tx.Exec(ctx, classifiedGrants.Up)
			}
			if e == nil && classifiedDependency != nil {
				_, e = tx.Exec(ctx, classifiedDependency.Up)
			}
			if e == nil && classifiedDependency != nil {
				_, e = tx.Exec(ctx, `SET LOCAL ROLE planext4u_local_verticals_runtime`)
				if e == nil {
					var rows pgx.Rows
					rows, e = tx.Query(ctx, `SELECT tenant_id,country,identity_id,status,operational_allowed FROM identity.classified_business_authority LIMIT 0`)
					if e == nil {
						rows.Close()
						e = rows.Err()
					}
				}
				if e == nil {
					var active, operational bool
					e = tx.QueryRow(ctx, `SELECT identity.classified_subject_is_active($1,'IN',$2),identity.participant_is_operational($1,'IN',$2)`, tenant, subject).Scan(&active, &operational)
					if e == nil && (active || operational) {
						e = errors.New("restored source readers accepted a disabled identity")
					}
				}
			}
			tx.Rollback(ctx)
			if e != nil {
				t.Fatal("participant migration reversibility", e)
			}
		}
	}
}
