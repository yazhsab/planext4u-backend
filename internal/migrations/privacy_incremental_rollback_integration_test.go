//go:build integration

package migrations

import (
	"context"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// A from-zero rollback drops the whole Media schema and can hide a leaked
// worker grant. A paired release must also reverse while that schema survives.
func TestPostgresPrivacyIncrementalRollbackPreservesInstalledMediaSchema(t *testing.T) {
	dsn := os.Getenv("PRIVACY_INCREMENTAL_ROLLBACK_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("requires a disposable local authority database")
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") || !strings.HasPrefix(u.Path, "/p4u_authority_") {
		t.Fatal("incremental rollback requires an isolated authority database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("local authority database unavailable")
	}
	defer c.Close(context.Background())
	all, err := Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	// These are the installed schema352 boundaries for this privacy release.
	boundary := map[string]int64{"platform": 24, "commerce": 29, "ordering": 31, "fulfillment": 42,
		"configuration": 34, "admin": 11, "media": 20, "notification": 6}
	var prior, pending []Migration
	for _, m := range all {
		if version, covered := boundary[m.Service]; covered && m.Version > version {
			pending = append(pending, m)
		} else {
			prior = append(prior, m)
		}
	}
	runner, err := NewRunner(c)
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Up(ctx, prior, "all"); err != nil {
		t.Fatal("installed baseline failed", err)
	}
	ledger := func() []string {
		t.Helper()
		var rows []string
		if err := c.QueryRow(ctx, `SELECT array_agg(concat_ws(':',service,version::text,name,checksum::text,applied_at::text) ORDER BY service,version) FROM platform_migrations.applied`).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	before := ledger()
	schemaACL := func() string {
		t.Helper()
		var value string
		if err := c.QueryRow(ctx, `SELECT jsonb_object_agg(n.nspname,jsonb_build_array(pg_get_userbyid(n.nspowner),
			COALESCE((SELECT jsonb_agg(x::text ORDER BY x::text) FROM unnest(n.nspacl) x),'[]'::jsonb)))::text
			FROM pg_namespace n WHERE n.nspname !~ '^pg_' AND n.nspname<>'information_schema'`).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	beforeACL := schemaACL()
	if err := runner.Up(ctx, pending, "all"); err != nil {
		t.Fatal("privacy upgrade failed", err)
	}
	if err := runner.Down(ctx, pending, "all", len(pending)); err != nil {
		t.Fatal("incremental privacy rollback failed", err)
	}
	if !reflect.DeepEqual(before, ledger()) {
		t.Fatal("incremental rollback changed the installed ledger")
	}
	if schemaACL() != beforeACL {
		t.Fatal("incremental rollback changed installed schema owners or permissions")
	}
	var schemaRetained, workerRemoved bool
	if err := c.QueryRow(ctx, `SELECT to_regnamespace('media') IS NOT NULL, NOT EXISTS(SELECT 1 FROM pg_roles WHERE rolname='planext4u_media_bound_photo_erasure_runtime')`).Scan(&schemaRetained, &workerRemoved); err != nil || !schemaRetained || !workerRemoved {
		t.Fatal("rollback dropped Media or retained the new worker role", err)
	}
	if err := runner.Up(ctx, pending, "all"); err != nil {
		t.Fatal("privacy re-upgrade failed", err)
	}
	var ready bool
	if err := c.QueryRow(ctx, `SELECT has_schema_privilege('planext4u_media_bound_photo_erasure_runtime','media','USAGE') AND notification.india_preference_erasure_ready()`).Scan(&ready); err != nil || !ready {
		t.Fatal("re-upgrade did not restore the exact worker/owner authority", err)
	}
}
