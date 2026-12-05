//go:build integration

package main

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adgeography"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/adreconciliation"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

func TestPostgresAdvertisingGeographyUsesDedicatedRoleForInheritedLogin(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "ADVERTISING_GEOGRAPHY_STARTUP_DATABASE_TEST_URL")
	login := "geo_login_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	const password = "synthetic-geographic-startup-password"
	if _, err := root.Exec(ctx, "CREATE ROLE "+pgx.Identifier{login}.Sanitize()+" LOGIN INHERIT PASSWORD '"+password+"'"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := root.Exec(context.Background(), "DROP ROLE "+pgx.Identifier{login}.Sanitize()); err != nil {
			t.Error(err)
		}
	})
	if _, err := root.Exec(ctx, "GRANT planext4u_admin_runtime,planext4u_audit_runtime TO "+pgx.Identifier{login}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	base := root.Config()
	base.ConnConfig.User, base.ConnConfig.Password = login, password
	base.MinConns, base.MaxConns = 1, 6
	var priorConnections atomic.Int32
	base.AfterConnect = func(context.Context, *pgx.Conn) error {
		priorConnections.Add(1)
		return nil
	}
	ordinary, err := pgxpool.NewWithConfig(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ordinary.Close)
	unrestrictedRole, err := adgeography.NewReadService(ordinary)
	if err != nil {
		t.Fatal(err)
	}
	if err = unrestrictedRole.ReadyRead(ctx); !errors.Is(err, adgeography.ErrForbidden) {
		t.Fatalf("ordinary inherited login bypassed exact runtime-role check: %v", err)
	}
	pool, err := openAdvertisingGeographyPool(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if base.MinConns != 1 || base.MaxConns != 6 || pool.Config().MinConns != 0 || pool.Config().MaxConns != 4 {
		t.Fatal("dedicated pool modified the shared pool configuration or exceeded its bounds")
	}
	service, err := adgeography.NewReadService(pool)
	if err != nil {
		t.Fatal(err)
	}
	if err = service.ReadyRead(ctx); err != nil {
		t.Fatal("disabled attribution history failed startup for an inherited login", err)
	}
	env := advertisingCashTestEnvironment(t)
	env["ADVERTISING_CASH_NETTING_ENABLED"] = "true"
	evidence, _, err := configureAdvertisingCash(env.lookup, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(evidence.CloseIdleConnections)
	if err := adreconciliation.NewService(ordinary, evidence).ReadyNetting(ctx); !errors.Is(err, adreconciliation.ErrForbidden) {
		t.Fatal("ordinary inherited login bypassed exact cash-netting runtime role", err)
	}
	if err := adreconciliation.NewService(pool, evidence).ReadyNetting(ctx); err != nil {
		t.Fatal("dedicated cash-netting runtime failed for inherited login", err)
	}
	executor, err := adminops.NewPostgresDomainExecutor(ordinary, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	operations, err := adminops.NewPostgresService(ordinary, time.Now, executor)
	if err != nil {
		t.Fatal(err)
	}
	if operations.CarrierConsignmentApprovalsReady(ctx) == nil {
		t.Fatal("ordinary inherited login bypassed carrier approval role isolation")
	}
	policy, err := adminpolicy.NewService(ordinary, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := operations.EnableCarrierConsignmentApprovals(policy, pool); err != nil {
		t.Fatal(err)
	}
	if err := operations.CarrierConsignmentApprovalsReady(ctx); err != nil {
		t.Fatal("restricted carrier approval pool failed for inherited login", err)
	}
	var role, session string
	var inheritedAudit bool
	if err = pool.QueryRow(ctx, `SELECT current_user,session_user,pg_has_role(current_user,'planext4u_audit_runtime','USAGE')`).Scan(&role, &session, &inheritedAudit); err != nil ||
		role != "planext4u_admin_runtime" || session != login || inheritedAudit || priorConnections.Load() < 2 {
		t.Fatalf("dedicated role, login or prior initialization changed: role=%q session=%q audit=%t hooks=%d error=%v", role, session, inheritedAudit, priorConnections.Load(), err)
	}
	if err = service.Ready(ctx); !errors.Is(err, adgeography.ErrUnavailable) {
		t.Fatalf("read-only startup unexpectedly enabled attribution: %v", err)
	}
	if _, err = root.Exec(ctx, "REVOKE planext4u_admin_runtime FROM "+pgx.Identifier{login}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	pool.Close()
	denied, err := openAdvertisingGeographyPool(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(denied.Close)
	if err = denied.Ping(ctx); err == nil {
		t.Fatal("an unprivileged login selected the financial runtime role")
	}
}
