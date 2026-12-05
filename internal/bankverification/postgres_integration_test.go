//go:build integration

package bankverification

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"os"
	"testing"
	"time"
)

func TestPostgresRestartScopeRevisionAndAppendOnlyEvents(t *testing.T) {
	databaseURL := os.Getenv("BANK_VERIFICATION_DATABASE_TEST_URL")
	if databaseURL == "" {
		t.Skip("BANK_VERIFICATION_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, databaseURL)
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
		conn.Release()
		t.Fatal(err)
	}
	conn.Release()
	repository, _ := NewPostgresRepository(pool)
	if err = repository.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	_, provider, _, now := bankFixture(t)
	service, _ := NewService(repository, provider, func() time.Time { return *now })
	provider.failStart = true
	if _, err = service.Start(ctx, bankScope(), "durable-retry-key-001", "Local Vendor"); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	provider.failStart = false
	restarted, _ := NewService(repository, provider, func() time.Time { return *now })
	current, err := restarted.Current(ctx, bankScope())
	if err != nil || current.Status != "PENDING" {
		t.Fatalf("resume: %+v %v", current, err)
	}
	record, err := repository.Get(ctx, bankScope(), current.ID)
	if err != nil {
		t.Fatal(err)
	}
	provider.status = "VERIFIED"
	if _, err = restarted.Resolve(ctx, bankScope(), record.Reference, "Local Vendor"); err != nil {
		t.Fatal(err)
	}
	if err = repository.Save(ctx, record, record.Revision); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale write: %v", err)
	}
	other := bankScope()
	other.Role = "RIDER"
	if _, err = repository.ByReference(ctx, other, record.Reference); !errors.Is(err, ErrNotFound) {
		t.Fatalf("role leak: %v", err)
	}
	var events int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM bankverification.events WHERE session_id=$1`, current.ID).Scan(&events); err != nil || events != 3 {
		t.Fatalf("events=%d err=%v", events, err)
	}
	var canUpdate, canDelete bool
	if err = pool.QueryRow(ctx, `SELECT has_table_privilege('planext4u_bankverification_runtime','bankverification.events','UPDATE'),has_table_privilege('planext4u_bankverification_runtime','bankverification.events','DELETE')`).Scan(&canUpdate, &canDelete); err != nil || canUpdate || canDelete {
		t.Fatalf("mutable audit: update=%v delete=%v err=%v", canUpdate, canDelete, err)
	}
}
