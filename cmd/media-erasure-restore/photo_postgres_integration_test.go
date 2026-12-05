//go:build integration && (linux || darwin)

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

type photoCommandObserver func(context.Context, mediaerasurejournal.Status) (string, time.Time, error)

func (f photoCommandObserver) VerifyPhotoBundleRestore(ctx context.Context, s mediaerasurejournal.Status) (string, time.Time, error) {
	return f(ctx, s)
}

func TestPostgresPhotoRestoreCommandUsesDedicatedOwnerAndDurableQuarantine(t *testing.T) {
	dsn := os.Getenv("BOUND_PHOTO_RESTORE_COMMAND_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("requires local authority database")
	}
	uri, err := url.Parse(dsn)
	if err != nil || (uri.Hostname() != "127.0.0.1" && uri.Hostname() != "localhost") || !strings.HasPrefix(uri.Path, "/p4u_authority_") {
		t.Fatal("disposable authority database required")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	root, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("local test database unavailable")
	}
	defer root.Close(context.Background())
	all, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrations.NewRunner(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Up(ctx, all, "all"); err != nil {
		t.Fatal(err)
	}
	execute := func(sql string) {
		t.Helper()
		if _, err := root.Exec(ctx, sql); err != nil {
			t.Fatal("local fixture change failed", err)
		}
	}
	login := "p4u_photo_restore_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	password := uuid.NewString()
	quoted := pgx.Identifier{login}.Sanitize()
	execute("CREATE ROLE " + quoted + " LOGIN NOINHERIT NOSUPERUSER NOCREATEROLE NOCREATEDB NOREPLICATION NOBYPASSRLS PASSWORD '" + password + "'; GRANT planext4u_media_owner TO " + quoted + " WITH INHERIT FALSE, SET TRUE")
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := root.Exec(cleanup, "DROP OWNED BY "+quoted+"; DROP ROLE "+quoted); err != nil {
			t.Error("test login cleanup failed", err)
		}
	}()
	target := *uri
	target.User = url.UserPassword(login, password)
	configure := func(f photoSourceFixture) {
		t.Helper()
		f.env["DATABASE_NAME"] = strings.TrimPrefix(uri.Path, "/")
		f.env["DATABASE_LOGIN_ROLE"] = login
		if err := os.WriteFile(f.config.databaseURLFile, []byte(target.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		tx, err := root.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.Background())
		if _, err := tx.Exec(ctx, `SET LOCAL ROLE planext4u_media_owner`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO media.delivery_photo_storage_namespaces(id,tenant_id,country,descriptor_sha256)VALUES($1,$2,'IN',$3)`, f.pin.Scope.NamespaceID, f.pin.Scope.TenantID, f.pin.Scope.NamespaceSHA256); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO media.bound_delivery_photo_erasure_namespaces(namespace_id,journal_namespace_id,journal_descriptor_sha256,enabled)VALUES($1,$2,$3,true)`, f.pin.Scope.NamespaceID, f.pin.JournalID, f.pin.JournalSHA256); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	command := func(f photoSourceFixture, deps photoRestoreDependencies) (int, media.BoundPhotoRestoreResult) {
		t.Helper()
		var out, diag bytes.Buffer
		code := runPhotoRestore(ctx, "reconcile-photo", f.getenv, &out, &diag, deps)
		for _, private := range []string{login, password, f.pin.Scope.TenantID, f.pin.Scope.NamespaceID, f.pin.Checkpoint.SHA256, f.config.databaseURLFile} {
			if strings.Contains(out.String()+diag.String(), private) {
				t.Fatal("operator output exposed private configuration")
			}
		}
		var result media.BoundPhotoRestoreResult
		if out.Len() > 0 && json.Unmarshal(out.Bytes(), &result) != nil {
			t.Fatal("invalid aggregate output")
		}
		return code, result
	}
	noProvider := photoRestoreProduction
	noProvider.openProvider = func(context.Context, media.DeliveryPhotoStorageBinding, string, []byte) (media.BoundPhotoRestoreVerifier, error) {
		t.Error("empty or pending scope reached provider")
		return nil, errors.New("unexpected provider")
	}
	empty := photoFixtureSource(t, true, false)
	configure(empty)
	t.Run("exact dedicated owner releases empty photo scope", func(t *testing.T) {
		code, result := command(empty, noProvider)
		if code != 0 || result.Status != "RELEASED" {
			t.Fatal("exact empty owner release failed", code, result)
		}
	})
	t.Run("extra role is rejected", func(t *testing.T) {
		execute("GRANT planext4u_media_runtime TO " + quoted)
		defer execute("REVOKE planext4u_media_runtime FROM " + quoted)
		if code, _ := command(empty, noProvider); code != 1 {
			t.Fatal("excess membership admitted")
		}
	})
	t.Run("direct table authority is rejected", func(t *testing.T) {
		execute("GRANT USAGE ON SCHEMA media TO " + quoted + "; GRANT SELECT ON media.assets TO " + quoted)
		defer execute("REVOKE SELECT ON media.assets FROM " + quoted + "; REVOKE USAGE ON SCHEMA media FROM " + quoted)
		if code, _ := command(empty, noProvider); code != 1 {
			t.Fatal("direct table grant admitted")
		}
	})
	t.Run("missing restore guard is rejected", func(t *testing.T) {
		execute(`ALTER TABLE media.bound_delivery_photo_restore_items DISABLE TRIGGER bound_photo_restore_immutable`)
		defer execute(`ALTER TABLE media.bound_delivery_photo_restore_items ENABLE ALWAYS TRIGGER bound_photo_restore_immutable`)
		if code, _ := command(empty, noProvider); code != 1 {
			t.Fatal("missing guard admitted")
		}
	})
	t.Run("direct column authority is rejected", func(t *testing.T) {
		execute("GRANT USAGE ON SCHEMA media TO " + quoted + "; GRANT SELECT(id) ON media.assets TO " + quoted)
		defer execute("REVOKE SELECT(id) ON media.assets FROM " + quoted + "; REVOKE USAGE ON SCHEMA media FROM " + quoted)
		if code, _ := command(empty, noProvider); code != 1 {
			t.Fatal("direct column grant admitted")
		}
	})
	t.Run("pending receipt durably quarantines without provider", func(t *testing.T) {
		f := photoFixtureSource(t, false, false, uuid.NewString(), uuid.NewString())
		configure(f)
		f.env["PROVIDER_ENABLED"] = "true"
		code, result := command(f, noProvider)
		if code != 3 || result.Status != "QUARANTINED" || result.Pending != 1 {
			t.Fatal("pending receipt not quarantined", code, result)
		}
		var available bool
		if err := root.QueryRow(ctx, `SELECT media.bound_delivery_photo_restore_scope_available($1,'IN')`, f.pin.Scope.TenantID).Scan(&available); err != nil || available {
			t.Fatal("pending scope available", err)
		}
	})
	t.Run("provider opens only after durable exact quarantine", func(t *testing.T) {
		f := photoFixtureSource(t, false, true, uuid.NewString(), uuid.NewString())
		configure(f)
		f.env["PROVIDER_ENABLED"] = "true"
		calls, observations := 0, 0
		future := false
		deps := photoRestoreProduction
		deps.openProvider = func(ctx context.Context, b media.DeliveryPhotoStorageBinding, role string, seal []byte) (media.BoundPhotoRestoreVerifier, error) {
			calls++
			var quarantined bool
			if err := root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM media.bound_delivery_photo_restore_sessions WHERE tenant_id=$1 AND namespace_id=$2 AND restore_id=$3 AND checkpoint_sha256=$4 AND released_at IS NULL)`, f.pin.Scope.TenantID, f.pin.Scope.NamespaceID, f.pin.RestoreID, f.pin.Checkpoint.SHA256).Scan(&quarantined); err != nil || !quarantined {
				t.Fatal("provider initialized before committed quarantine", err)
			}
			if b != f.binding || role != f.env["READ_ROLE_ARN"] || len(seal) != 32 {
				t.Fatal("provider binding changed")
			}
			return photoCommandObserver(func(ctx context.Context, _ mediaerasurejournal.Status) (string, time.Time, error) {
				var at time.Time
				if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&at); err != nil {
					return "", time.Time{}, err
				}
				observations++
				if future {
					at = at.Add(time.Hour)
				}
				return strings.Repeat("a", 64), at.UTC(), nil
			}), nil
		}
		code, result := command(f, deps)
		if code != 3 || result.Status != "QUARANTINED" || calls != 1 || observations != 1 {
			t.Fatal("missing local provenance should retain quarantine", code, result, calls, observations)
		}
		future = true
		code, result = command(f, deps)
		if code != 1 || result.Status != "BLOCKED" || calls != 2 || observations != 2 {
			t.Fatal("future provider proof should block the attempt", code, result, calls, observations)
		}
	})
}
