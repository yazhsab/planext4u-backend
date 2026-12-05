//go:build integration

package adminpolicy_test

import (
	"context"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"testing"
	"time"
)

func TestPostgresBoundPhotoCurrentAdministratorsMatchManagedPermissions(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "BOUND_PHOTO_ADMIN_AUTHORITY_DATABASE_TEST_URL")
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	owner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_owner")
	service, err := adminpolicy.NewService(admin, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	tenant, requester, approver := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO configuration.admin_policy_revisions VALUES('GLOBAL','*',1),($1,'IN',1)`, tenant)
	for _, subject := range []string{requester, approver} {
		exec(`INSERT INTO configuration.admin_role_bindings VALUES($1,'IN',$2,ARRAY['SUPER_ADMIN'],1,clock_timestamp())`, tenant, subject)
	}
	sqlAllowed := func(country, one, two string) bool {
		t.Helper()
		var allowed bool
		if err := owner.QueryRow(ctx, `SELECT configuration.bound_photo_erasure_admins_current($1,$2,$3,$4)`, tenant, country, one, two).Scan(&allowed); err != nil {
			t.Fatal(err)
		}
		return allowed
	}
	for _, global := range []int{-1, 0, 1} {
		for _, local := range []int{-1, 0, 1} {
			exec(`DELETE FROM configuration.admin_permission_cells`)
			for _, scope := range []struct {
				tenant, country string
				allow           int
			}{{"GLOBAL", "*", global}, {tenant, "IN", local}} {
				if scope.allow < 0 {
					continue
				}
				for _, role := range adminpolicy.Roles {
					if role == adminpolicy.SuperAdmin || role == adminpolicy.Viewer {
						continue
					}
					exec(`INSERT INTO configuration.admin_permission_cells VALUES($1,$2,$3,'PROGRAM_SETUP','PUBLISH',$4,1,'synthetic-matrix')`, scope.tenant, scope.country, role, scope.allow == 1)
				}
			}
			roleSets := [][]string{{}, {adminpolicy.SuperAdmin}, {adminpolicy.PlatformAdmin}, {adminpolicy.TenantAdmin}, {adminpolicy.ProgramAdmin}, {adminpolicy.ContentAdmin}, {adminpolicy.PromotionManager}, {adminpolicy.ParticipantAdmin}, {adminpolicy.Viewer}, {"COUNTRY_ADMIN"}, {"SUPPORT_ADMIN"}, {"AUDITOR"}, {adminpolicy.Viewer, adminpolicy.ContentAdmin}, {"SUPPORT_ADMIN", adminpolicy.ProgramAdmin}}
			for _, roles := range roleSets {
				exec(`UPDATE configuration.admin_role_bindings SET roles=$2 WHERE subject_id=$1`, requester, roles)
				access, err := service.Evaluate(ctx, tenant, "IN", requester, []string{adminpolicy.SuperAdmin})
				if err != nil {
					t.Fatal(err)
				}
				want := access.Managed && access.Allows(adminpolicy.ProgramSetup, adminpolicy.Publish) && access.Capabilities["admin.policy.manage"]
				if got := sqlAllowed("IN", requester, approver); got != want {
					t.Fatalf("global=%d local=%d roles=%v SQL=%t Go=%t", global, local, roles, got, want)
				}
				if got := sqlAllowed("IN", approver, requester); got != want {
					t.Fatal("requester and approver composition differs")
				}
			}
		}
	}
	exec(`UPDATE configuration.admin_role_bindings SET roles=ARRAY['SUPER_ADMIN'] WHERE subject_id=$1`, requester)
	for _, pair := range [][3]string{{"IN", requester, requester}, {"NG", requester, approver}, {"IN", "unmanaged", approver}} {
		if sqlAllowed(pair[0], pair[1], pair[2]) {
			t.Fatal("unmanaged, foreign or self-approved authority accepted")
		}
	}
	exec(`UPDATE configuration.admin_role_bindings SET roles=ARRAY['SUPER_ADMIN','SUPER_ADMIN'] WHERE subject_id=$1`, requester)
	if sqlAllowed("IN", requester, approver) {
		t.Fatal("duplicate role assignment accepted")
	}
	exec(`UPDATE configuration.admin_role_bindings SET roles=ARRAY['UNKNOWN_ROLE'] WHERE subject_id=$1`, requester)
	if sqlAllowed("IN", requester, approver) {
		t.Fatal("unknown role assignment accepted")
	}
	exec(`UPDATE configuration.admin_role_bindings SET roles=ARRAY['SUPER_ADMIN'] WHERE subject_id=$1`, requester)
	tx, err := owner.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	var stale bool
	err = tx.QueryRow(ctx, `SELECT configuration.bound_photo_erasure_admins_current($1,'IN',$2,$3)`, tenant, requester, approver).Scan(&stale)
	rollbackErr := tx.Rollback(ctx)
	if err != nil || rollbackErr != nil || stale {
		t.Fatal("stale snapshot retained authority", err, rollbackErr)
	}
	lockTx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lockTx.Rollback(context.WithoutCancel(ctx))
	var locked bool
	if err := lockTx.QueryRow(ctx, `SELECT configuration.bound_photo_erasure_admins_current($1,'IN',$2,$3)`, tenant, requester, approver).Scan(&locked); err != nil || !locked {
		t.Fatal("current administrator check failed", err)
	}
	edit, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = edit.Exec(ctx, `SET LOCAL lock_timeout='100ms'`)
	if err == nil {
		_, err = edit.Exec(ctx, `UPDATE configuration.admin_role_bindings SET roles='{}' WHERE subject_id=$1`, approver)
	}
	rollbackErr = edit.Rollback(ctx)
	if err == nil || rollbackErr != nil {
		t.Fatal("authority did not lock both independent actors", err, rollbackErr)
	}
	var forbidden bool
	if err := admin.QueryRow(ctx, `SELECT configuration.bound_photo_erasure_admins_current($1,'IN',$2,$3)`, tenant, requester, approver).Scan(&forbidden); err == nil {
		t.Fatal("admin runtime executed owner-only current authority")
	}
}
