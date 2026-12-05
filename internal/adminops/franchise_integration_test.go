//go:build integration

package adminops

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/franchise"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"os"
	"testing"
	"time"
)

func TestPostgresFranchiseGovernedApprovalRequiresIndependentFreshMFA(t *testing.T) {
	url := os.Getenv("FRANCHISE_ADMIN_DATABASE_TEST_URL")
	if url == "" {
		t.Skip("FRANCHISE_ADMIN_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	all, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	if err = runner.Up(ctx, all, "all"); err != nil {
		t.Fatal(err)
	}
	conn.Release()
	config, _ := pgxpool.ParseConfig(url)
	config.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, e := c.Exec(ctx, "SET ROLE planext4u_admin_runtime")
		return e
	}
	runtime, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	now := time.Now().UTC()
	clock := func() time.Time { return now }
	domain, _ := franchise.NewService(runtime, clock)
	fallback, _ := NewMemoryDomainExecutor(clock)
	executor, _ := NewFranchiseExecutor(domain, fallback, clock)
	operations, _ := NewPostgresService(runtime, clock, executor)
	requester := Principal{TenantID: uuid.NewString(), Country: "IN", SubjectID: uuid.NewString(), Capabilities: map[string]bool{CapabilityFranchise: true}, AuthMethods: []string{"mfa"}, AuthenticatedAt: now}
	approver := requester
	approver.SubjectID = uuid.NewString()
	command := Command{Domain: DomainFranchise, Action: franchise.PublishRules, TargetID: financial.Version, Reason: "Independent financial baseline verification", CorrelationID: uuid.NewString(), Payload: map[string]any{"version": financial.Version}}
	change, err := operations.Submit(requester, command)
	if err != nil || change.Status != StatusPending || change.Risk != RiskHigh {
		t.Fatalf("submit: %+v %v", change, err)
	}
	var count int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM fulfillment.franchise_rules WHERE tenant_id=$1`, requester.TenantID).Scan(&count); err != nil || count != 0 {
		t.Fatal("proposal published before approval", err)
	}
	if _, err = operations.Approve(requester, change.ID, change.Revision); !errors.Is(err, ErrFourEyesRequired) {
		t.Fatalf("self approval %v", err)
	}
	stale := approver
	stale.AuthenticatedAt = now.Add(-10 * time.Minute)
	if _, err = operations.Approve(stale, change.ID, change.Revision); !errors.Is(err, ErrFreshMFARequired) {
		t.Fatalf("stale approval %v", err)
	}
	wrong := approver
	wrong.Country = "NG"
	if _, err = operations.Approve(wrong, change.ID, change.Revision); !errors.Is(err, ErrChangeNotFound) {
		t.Fatalf("country authority %v", err)
	}
	operations, _ = NewPostgresService(runtime, clock, executor)
	result, err := operations.Approve(approver, change.ID, change.Revision)
	if err != nil || result.Status != StatusExecuted {
		t.Fatalf("approve after restart: %+v %v", result, err)
	}
	if _, err = operations.Approve(approver, change.ID, change.Revision); err == nil {
		t.Fatal("duplicate approval accepted")
	}
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM fulfillment.franchise_rules WHERE tenant_id=$1`, requester.TenantID).Scan(&count); err != nil || count != 1 {
		t.Fatal("publication was not exactly once", count, err)
	}
}
