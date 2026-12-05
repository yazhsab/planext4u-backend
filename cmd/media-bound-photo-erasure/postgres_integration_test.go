//go:build integration && (linux || darwin)

package main

import (
	"context"
	"io"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

func TestPostgresPhotoWorkerRequiresDedicatedRoleAndExactRelease(t *testing.T) {
	dsn := os.Getenv("BOUND_PHOTO_WORKER_COMMAND_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("requires local authority database")
	}
	adminURL, err := url.Parse(dsn)
	if err != nil || (adminURL.Hostname() != "127.0.0.1" && adminURL.Hostname() != "localhost") || !strings.HasPrefix(adminURL.Path, "/p4u_authority_") {
		t.Fatal("disposable authority database required")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("local test database unavailable")
	}
	defer admin.Close(context.Background())
	all, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrations.NewRunner(admin)
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Up(ctx, all, "all"); err != nil {
		t.Fatal(err)
	}
	f := setup(t)
	execFixture := func(sql string) {
		t.Helper()
		if _, err := admin.Exec(ctx, sql); err != nil {
			t.Fatalf("could not prepare disposable role fixture: %v", err)
		}
	}
	login := "p4u_photo_worker_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	password := uuid.NewString()
	f.env["DATABASE_LOGIN_ROLE"] = login
	execFixture("CREATE ROLE " + pgx.Identifier{login}.Sanitize() + " LOGIN NOINHERIT NOSUPERUSER NOCREATEROLE NOCREATEDB NOREPLICATION NOBYPASSRLS PASSWORD '" + password + "'; GRANT planext4u_media_bound_photo_erasure_runtime TO " + pgx.Identifier{login}.Sanitize() + " WITH INHERIT FALSE, SET TRUE")
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := admin.Exec(cleanup, "DROP OWNED BY "+pgx.Identifier{login}.Sanitize()+"; DROP ROLE "+pgx.Identifier{login}.Sanitize())
		if err != nil {
			t.Error("owned test login cleanup failed", err)
		}
	}()
	workerURL := *adminURL
	workerURL.User = url.UserPassword(login, password)
	if err := os.WriteFile(f.env["DATABASE_URL_FILE"], []byte(workerURL.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	pin := f.pin
	ownerQuery := func(target *string, query string, args ...any) {
		t.Helper()
		tx, err := admin.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		if err != nil {
			t.Fatal("could not open disposable owner transaction")
		}
		defer tx.Rollback(context.Background())
		if _, err := tx.Exec(ctx, `SET LOCAL ROLE planext4u_media_owner`); err != nil {
			t.Fatal("could not assume fixture owner")
		}
		if target != nil {
			err = tx.QueryRow(ctx, query, args...).Scan(target)
		} else {
			_, err = tx.Exec(ctx, query, args...)
		}
		if err != nil || tx.Commit(ctx) != nil {
			t.Fatalf("disposable owner fixture query failed: %v", err)
		}
	}
	ownerQuery(nil, `INSERT INTO media.delivery_photo_storage_namespaces(id,tenant_id,country,descriptor_sha256)
		VALUES($1,$2,$3,$4)`, pin.Scope.NamespaceID, pin.Scope.TenantID, pin.Scope.Country, pin.Scope.NamespaceSHA256)
	ownerQuery(nil, `INSERT INTO media.bound_delivery_photo_erasure_namespaces
		(namespace_id,journal_namespace_id,journal_descriptor_sha256,enabled) VALUES($1,$2,$3,true)`,
		pin.Scope.NamespaceID, pin.JournalID, pin.JournalSHA256)
	begin := func(restoreID string) {
		t.Helper()
		var state string
		ownerQuery(&state, `SELECT media.begin_bound_delivery_photo_restore($1,$2,$3,$4,$5,$6,$7,$8,$9,'[]'::jsonb,$10)`,
			pin.Scope.TenantID, pin.Scope.Country, pin.Scope.NamespaceID, pin.Scope.NamespaceSHA256, pin.JournalID,
			pin.JournalSHA256, int64(pin.Checkpoint.Generation), pin.Checkpoint.SHA256, f.inventory, restoreID)
		if state != "QUARANTINED" {
			t.Fatal("fixture owner did not open exact quarantine")
		}
	}
	begin(pin.RestoreID)
	deps := production
	deps.openPurger = func(context.Context, *startupState, []byte) (media.BoundPhotoVersionPurger, error) {
		t.Fatal("read-only fixture check contacted AWS")
		return nil, errWorkerUnavailable
	}
	if code, _ := command(t, f, []string{"check"}, deps); code != 1 {
		t.Fatal("unreleased restore incident passed worker check")
	}

	var state string
	ownerQuery(&state, `SELECT media.finish_bound_delivery_photo_restore($1,$2,$3,$4,$5)`,
		pin.Scope.TenantID, pin.Scope.Country, pin.Scope.NamespaceID, pin.Checkpoint.SHA256, pin.RestoreID)
	if state != "RELEASED" {
		t.Fatal("fixture owner did not release its exact empty inventory")
	}
	if code, output := command(t, f, []string{"check"}, deps); code != 0 {
		// The direct role initialization test reveals a PostgreSQL dialect
		// mismatch without exposing DSN or identifiers in operator output.
		config, err := databaseConfig([]byte(workerURL.String()), login)
		if err == nil {
			conn, err := pgx.ConnectConfig(ctx, config.ConnConfig)
			if err == nil {
				defer conn.Close(ctx)
				t.Log("direct dedicated role readiness", initializeWorkerRole(ctx, conn, login))
			}
		}
		t.Fatalf("exact released worker role failed check: %d %s", code, output)
	}

	execFixture("GRANT planext4u_media_runtime TO " + pgx.Identifier{login}.Sanitize())
	if code, _ := command(t, f, []string{"check"}, deps); code != 1 {
		t.Fatal("extra runtime role accepted")
	}
	execFixture("REVOKE planext4u_media_runtime FROM " + pgx.Identifier{login}.Sanitize() + "; GRANT USAGE ON SCHEMA media TO " + pgx.Identifier{login}.Sanitize() + "; GRANT SELECT ON media.assets TO " + pgx.Identifier{login}.Sanitize())
	if code, _ := command(t, f, []string{"check"}, deps); code != 1 {
		t.Fatal("direct table authority accepted")
	}
	execFixture("REVOKE SELECT ON media.assets FROM " + pgx.Identifier{login}.Sanitize() + "; REVOKE USAGE ON SCHEMA media FROM " + pgx.Identifier{login}.Sanitize())
	execFixture("GRANT USAGE ON SCHEMA media TO " + pgx.Identifier{login}.Sanitize() + "; GRANT SELECT(id) ON media.assets TO " + pgx.Identifier{login}.Sanitize())
	if code, _ := command(t, f, []string{"check"}, deps); code != 1 {
		t.Fatal("direct column authority accepted")
	}
	execFixture("REVOKE SELECT(id) ON media.assets FROM " + pgx.Identifier{login}.Sanitize() + "; REVOKE USAGE ON SCHEMA media FROM " + pgx.Identifier{login}.Sanitize())
	if code, _ := command(t, f, []string{"check"}, deps); code != 0 {
		t.Fatal("repaired exact authority unavailable")
	}
	begin("88f236ce-470e-47ac-ac52-70ed9cb60058")
	if code := run(ctx, []string{"check"}, f.getenv, io.Discard, io.Discard, deps); code != 1 {
		t.Fatal("prior exact release remained valid after new restore quarantine")
	}
}
