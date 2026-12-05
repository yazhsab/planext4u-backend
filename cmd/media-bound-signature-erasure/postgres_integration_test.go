//go:build linux || darwin

package main

import (
	"context"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

func TestScratchPostgresWorkerCheckRequiresDedicatedRoleAndExactRelease(t *testing.T) {
	dsnFile := os.Getenv("P4U_BOUND_SIGNATURE_WORKER_TEST_DSN_FILE")
	if dsnFile == "" {
		t.Skip("requires a separate disposable PostgreSQL Unix socket")
	}
	data, err := os.ReadFile(dsnFile)
	if err != nil {
		t.Fatal("missing disposable fixture configuration")
	}
	adminConfig, err := pgx.ParseConfig(string(data))
	if err != nil || adminConfig.Database != "p4u_media_worker_command" || !filepath.IsAbs(adminConfig.Host) || len(adminConfig.Fallbacks) != 0 {
		t.Fatal("non-disposable owner database refused")
	}
	ctx := t.Context()
	admin, err := pgx.ConnectConfig(ctx, adminConfig)
	if err != nil {
		t.Fatal("could not connect isolated PostgreSQL fixture")
	}
	defer admin.Close(context.Background())

	f := setup(t)
	execFixture := func(sql string) {
		t.Helper()
		if _, err := admin.Exec(ctx, sql); err != nil {
			t.Fatalf("could not prepare disposable role fixture: %v", err)
		}
	}
	execFixture(`CREATE ROLE fixture_worker LOGIN NOINHERIT NOSUPERUSER NOCREATEROLE NOCREATEDB NOREPLICATION NOBYPASSRLS;
		GRANT planext4u_media_bound_erasure_runtime TO fixture_worker`)
	workerURL := url.URL{
		Scheme: "postgresql", User: url.User(f.env["DATABASE_LOGIN_ROLE"]), Host: "localhost",
		Path:     "/" + adminConfig.Database,
		RawQuery: url.Values{"host": {adminConfig.Host}, "port": {strconv.Itoa(int(adminConfig.Port))}, "sslmode": {"disable"}}.Encode(),
	}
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
	ownerQuery(nil, `INSERT INTO media.delivery_signature_storage_namespaces(id,tenant_id,country,descriptor_sha256)
		VALUES($1,$2,$3,$4)`, pin.Scope.NamespaceID, pin.Scope.TenantID, pin.Scope.Country, pin.Scope.NamespaceSHA256)
	ownerQuery(nil, `INSERT INTO media.bound_delivery_signature_erasure_namespaces
		(namespace_id,journal_namespace_id,journal_descriptor_sha256,enabled) VALUES($1,$2,$3,true)`,
		pin.Scope.NamespaceID, pin.JournalID, pin.JournalSHA256)
	begin := func(restoreID string) {
		t.Helper()
		var state string
		ownerQuery(&state, `SELECT media.begin_bound_delivery_signature_restore($1,$2,$3,$4,$5,$6,$7,$8,$9,'[]'::jsonb,$10)`,
			pin.Scope.TenantID, pin.Scope.Country, pin.Scope.NamespaceID, pin.Scope.NamespaceSHA256, pin.JournalID,
			pin.JournalSHA256, int64(pin.Checkpoint.Generation), pin.Checkpoint.SHA256, f.inventory, restoreID)
		if state != "QUARANTINED" {
			t.Fatal("fixture owner did not open exact quarantine")
		}
	}
	begin(pin.RestoreID)
	deps := production
	deps.openPurger = func(context.Context, *startupState, []byte) (media.BoundSignatureVersionPurger, error) {
		t.Fatal("read-only fixture check contacted AWS")
		return nil, errWorkerUnavailable
	}
	if code, _ := command(t, f, []string{"check"}, deps); code != 1 {
		t.Fatal("unreleased restore incident passed worker check")
	}

	var state string
	ownerQuery(&state, `SELECT media.finish_bound_delivery_signature_restore($1,$2,$3,$4,$5)`,
		pin.Scope.TenantID, pin.Scope.Country, pin.Scope.NamespaceID, pin.Checkpoint.SHA256, pin.RestoreID)
	if state != "RELEASED" {
		t.Fatal("fixture owner did not release its exact empty inventory")
	}
	if code, output := command(t, f, []string{"check"}, deps); code != 0 {
		// The direct role initialization test reveals a PostgreSQL dialect
		// mismatch without exposing DSN or identifiers in operator output.
		config, err := databaseConfig([]byte(workerURL.String()), "fixture_worker")
		if err == nil {
			conn, err := pgx.ConnectConfig(ctx, config.ConnConfig)
			if err == nil {
				defer conn.Close(ctx)
				t.Log("direct dedicated role readiness", initializeWorkerRole(ctx, conn, "fixture_worker"))
			}
		}
		t.Fatalf("exact released worker role failed check: %d %s", code, output)
	}

	execFixture(`GRANT planext4u_media_runtime TO fixture_worker`)
	if code, _ := command(t, f, []string{"check"}, deps); code != 1 {
		t.Fatal("login with ordinary Media role membership passed check")
	}
	execFixture(`REVOKE planext4u_media_runtime FROM fixture_worker; GRANT USAGE ON SCHEMA media TO fixture_worker;
		GRANT SELECT ON media.assets TO fixture_worker`)
	if code, _ := command(t, f, []string{"check"}, deps); code != 1 {
		t.Fatal("login with direct Media table privileges passed check")
	}
	execFixture(`REVOKE SELECT ON media.assets FROM fixture_worker; REVOKE USAGE ON SCHEMA media FROM fixture_worker`)
	begin("88f236ce-470e-47ac-ac52-70ed9cb60058")
	if code := run(ctx, []string{"check"}, f.getenv, io.Discard, io.Discard, deps); code != 1 {
		t.Fatal("prior exact release remained valid after new restore quarantine")
	}
}
