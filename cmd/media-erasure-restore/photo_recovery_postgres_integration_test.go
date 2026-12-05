//go:build integration && (linux || darwin)

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

type photoPendingCommandObserver struct {
	pending func(context.Context, mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error)
}

func (o photoPendingCommandObserver) VerifyPendingPhotoBundleRestore(ctx context.Context, p mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error) {
	return o.pending(ctx, p)
}
func (photoPendingCommandObserver) VerifyPhotoBundleRestore(context.Context, mediaerasurejournal.Status) (string, time.Time, error) {
	return "", time.Time{}, errors.New("ordinary restore must not observe this pending receipt")
}

type lostPhotoRecoveryOutput struct{}

func (lostPhotoRecoveryOutput) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestPostgresPhotoPendingRecoveryCommandRequiresHeldOwnerAndExactProof(t *testing.T) {
	dsn := os.Getenv("BOUND_PHOTO_PENDING_RECOVERY_COMMAND_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("requires local authority database")
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1") || !strings.HasPrefix(u.Path, "/p4u_authority_") {
		t.Fatal("disposable local authority database required")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	root, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("fixture database unavailable")
	}
	defer root.Close(context.Background())
	all, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrations.NewRunner(root)
	if err != nil || runner.Up(ctx, all, "all") != nil {
		t.Fatal("fixture migrations unavailable", err)
	}
	execute := func(query string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, query, args...); err != nil {
			t.Fatal("fixture statement failed", err)
		}
	}
	login, password := "photo_pending_"+strings.ReplaceAll(uuid.NewString(), "-", ""), uuid.NewString()
	quoted := pgx.Identifier{login}.Sanitize()
	execute("CREATE ROLE " + quoted + " LOGIN NOINHERIT NOSUPERUSER NOCREATEROLE NOCREATEDB NOREPLICATION NOBYPASSRLS PASSWORD '" + password + "'; GRANT planext4u_media_owner TO " + quoted + " WITH INHERIT FALSE, SET TRUE")
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if _, err := root.Exec(cleanup, "DROP OWNED BY "+quoted+"; DROP ROLE "+quoted); err != nil {
			t.Error("fixture login cleanup failed", err)
		}
	}()
	f := photoFixtureSource(t, true, false, uuid.NewString(), uuid.NewString())
	f.config.databaseName = strings.TrimPrefix(u.Path, "/")
	f.env["DATABASE_NAME"], f.env["DATABASE_LOGIN_ROLE"] = f.config.databaseName, login
	target := *u
	target.User = url.UserPassword(login, password)
	if err := os.WriteFile(f.config.databaseURLFile, []byte(target.String()), 0600); err != nil {
		t.Fatal(err)
	}
	seed := bytes.Repeat([]byte{7}, 32)
	f.env["RECOVERY_SIGNING_SEED_FILE"] = filepath.Join(filepath.Dir(f.config.pinFile), "recovery-seed")
	if err := os.WriteFile(f.env["RECOVERY_SIGNING_SEED_FILE"], seed, 0600); err != nil {
		t.Fatal(err)
	}
	f.env["PROVIDER_ENABLED"] = "true"
	p := fixturePending()
	p.Anchor.Cohort = mediaerasurejournal.CohortUnusedDeliveryPhoto
	p.Anchor.Scope.TenantID, p.Anchor.Scope.NamespaceID, p.Anchor.NamespaceSHA256 = f.pin.Scope.TenantID, f.pin.Scope.NamespaceID, f.pin.Scope.NamespaceSHA256
	p.Anchor.Scope.AssetID, p.Anchor.Scope.SubjectID, p.Anchor.ResourceID = uuid.NewString(), uuid.NewString(), uuid.NewString()
	p.Anchor.ProviderVersionID = "command-original-version"
	p.Anchor.PhotoBundle = mediaerasurejournal.PhotoBundleAnchor{OrderID: uuid.NewString(), CustomerID: uuid.NewString(), UsedPhotoID: uuid.NewString(), ProcessingVersion: media.PrivateProcessingVersion, DerivedVersionID: "command-derived-version", DerivedSHA256: strings.Repeat("b", 64)}
	var now time.Time
	if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	created, expires := now.Add(-time.Minute), now.Add(time.Second)
	execute(`INSERT INTO media.delivery_photo_storage_namespaces(id,tenant_id,country,descriptor_sha256,provisioned_at)VALUES($1,$2,'IN',$3,$4)`, f.pin.Scope.NamespaceID, f.pin.Scope.TenantID, f.pin.Scope.NamespaceSHA256, created.Add(-time.Minute))
	execute(`INSERT INTO media.bound_delivery_photo_erasure_namespaces(namespace_id,journal_namespace_id,journal_descriptor_sha256,enabled)VALUES($1,$2,$3,true)`, f.pin.Scope.NamespaceID, f.pin.JournalID, f.pin.JournalSHA256)
	args := []any{p.Anchor.Scope.TenantID, "IN", p.Anchor.Scope.SubjectID, p.Anchor.ResourceID, p.Anchor.Scope.AssetID, f.pin.Scope.NamespaceID, f.pin.Scope.NamespaceSHA256}
	assertTrue := func(row pgx.Row) {
		t.Helper()
		var ok bool
		if err := row.Scan(&ok); err != nil || !ok {
			t.Fatal("normal fixture upload lifecycle failed", err)
		}
	}
	assertTrue(root.QueryRow(ctx, `SELECT media.create_delivery_photo_upload($1,$2,$3,$4,$5,$6,$7,'image/png',$8,9,$9,$10)`, append(args, p.Anchor.ProviderSHA256, created, expires)...))
	assertTrue(root.QueryRow(ctx, `SELECT media.queue_delivery_photo_upload($1,$2,$3,$4,$5,$6,$7,$8)`, append(args, p.Anchor.ProviderVersionID)...))
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, `SET ROLE planext4u_media_runtime`)
		return err
	}
	app, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	repo, err := media.NewPostgresRepository(app)
	if err != nil {
		t.Fatal(err)
	}
	var job media.ProcessingJob
	for limit := time.Now().Add(2 * time.Second); ; {
		var found bool
		job, found, err = repo.ClaimProcessing(ctx)
		if err != nil || found {
			break
		}
		if time.Now().After(limit) {
			t.Fatal("normal fixture processing job unavailable")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatal("normal fixture processing claim failed", err)
	}
	assertTrue(root.QueryRow(ctx, `SELECT media.finish_delivery_photo_upload($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,'image/png',9)`, append(args, job.Token, p.Anchor.ProviderVersionID, p.Anchor.PhotoBundle.DerivedVersionID, p.Anchor.PhotoBundle.DerivedSHA256)...))
	execute(`SELECT pg_sleep(greatest(0,extract(epoch FROM $1::timestamptz-clock_timestamp()))+0.05)`, expires)
	if err := root.QueryRow(ctx, `SELECT b.grant_expires_at,greatest(b.grant_expires_at,b.sealed_at,j.completed_at),clock_timestamp()
		FROM media.delivery_photo_uploads b JOIN media.processing_jobs j USING(asset_id) WHERE b.asset_id=$1`, p.Anchor.Scope.AssetID).Scan(&p.Anchor.UploadExpiresAt, &p.Anchor.LastRetainedAt, &p.AuthorizedAt); err != nil {
		t.Fatal(err)
	}
	p.CutoffAt = p.AuthorizedAt
	source, err := openPhotoPinnedSource(ctx, f.config)
	if err != nil {
		t.Fatal(err)
	}
	defer source.close()
	pending, err := source.journal.AppendPending(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := mediaerasurejournal.NewProtectionAuthority(source.journal, source.store, 128, ed25519.NewKeyFromSeed(seed))
	if err != nil || authority.ProtectReceipt(ctx, f.pin.JournalID, f.pin.JournalSHA256, p.Lookup(), pending.SHA256, "") != nil {
		t.Fatal("pending fixture checkpoint unavailable", err)
	}
	_, ref, err := source.store.Latest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.pin.Checkpoint = ref
	writeFixturePin(t, f.config.pinFile, f.pin)
	f.env["PENDING_RECEIPT_SHA256"] = pending.SHA256
	calls := 0
	var during func()
	providerError := false
	deps := photoRestoreProduction
	deps.openProvider = func(ctx context.Context, _ media.DeliveryPhotoStorageBinding, _ string, _ []byte) (media.BoundPhotoRestoreVerifier, error) {
		calls++
		var state string
		if err := root.QueryRow(ctx, `SELECT media.finish_bound_delivery_photo_restore($1,'IN',$2,$3,$4)`, f.pin.Scope.TenantID, f.pin.Scope.NamespaceID, ref.SHA256, f.pin.RestoreID).Scan(&state); err != nil || state != "BLOCKED" {
			t.Fatal("provider opened outside the held owner quarantine", state, err)
		}
		return photoPendingCommandObserver{pending: func(ctx context.Context, got mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error) {
			if got != pending {
				t.Fatal("command observed another photo bundle")
			}
			if during != nil {
				during()
			}
			if providerError {
				return mediaerasurejournal.Verified{}, media.ErrDependency
			}
			var at time.Time
			if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&at); err != nil {
				t.Fatal(err)
			}
			return mediaerasurejournal.Verified{Lookup: got.Pending.Lookup(), PendingSHA256: got.SHA256, ObservedAt: at, ProofSHA256: strings.Repeat("e", 64)}, nil
		}}, nil
	}
	command := func(output io.Writer) (int, string) {
		t.Helper()
		var diagnostic bytes.Buffer
		code := runPhotoRestore(ctx, "recover-photo-pending", f.getenv, output, &diagnostic, deps)
		text := diagnostic.String()
		if out, ok := output.(*bytes.Buffer); ok {
			text += out.String()
		}
		for _, private := range []string{login, password, p.Anchor.Scope.TenantID, p.Anchor.Scope.AssetID, p.Anchor.Scope.SubjectID, p.Anchor.ResourceID, p.Anchor.PhotoBundle.OrderID, p.Anchor.PhotoBundle.UsedPhotoID, f.config.databaseURLFile} {
			if strings.Contains(text, private) {
				t.Fatal("operator output exposed private configuration")
			}
		}
		return code, diagnostic.String()
	}
	t.Run("missing quarantine never opens provider", func(t *testing.T) {
		if code, diag := command(&bytes.Buffer{}); code != 1 || calls != 0 {
			t.Fatal("missing quarantine reached provider", code, calls, diag)
		}
	})
	owner, err := openPhotoRestoreDatabase(ctx, f.config, login)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	plan, err := media.LoadBoundPhotoRestorePlan(ctx, f.pin, source.journal, source.store, source.verifier, 128)
	if err != nil {
		t.Fatal(err)
	}
	restorer, err := media.NewBoundPhotoRestorer(owner, plan)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := restorer.Begin(ctx); err != nil || state != "QUARANTINED" {
		t.Fatal("fixture quarantine unavailable", state, err)
	}
	t.Run("missing logical replay never opens provider", func(t *testing.T) {
		if code, _ := command(&bytes.Buffer{}); code != 1 || calls != 0 {
			t.Fatal("unreplayed logical photo reached provider", code, calls)
		}
	})
	// Model an already restored Media owner tombstone using its normal guarded
	// transitions. The separate fulfillment gate creates this state from an
	// actual archive and validates all three historical source owners.
	var tombstone time.Time
	if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&tombstone); err != nil {
		t.Fatal(err)
	}
	execute(`UPDATE media.bound_delivery_photo_restore_items SET tombstoned_at=$1 WHERE asset_id=$2`, tombstone, p.Anchor.Scope.AssetID)
	execute(`UPDATE media.assets SET status='DELETED',lifecycle_state='DELETED',version=4,updated_at=$1 WHERE id=$2`, tombstone, p.Anchor.Scope.AssetID)
	t.Run("extra database role prevents provider discovery", func(t *testing.T) {
		execute("GRANT planext4u_media_runtime TO " + quoted)
		defer execute("REVOKE planext4u_media_runtime FROM " + quoted)
		if code, _ := command(&bytes.Buffer{}); code != 1 || calls != 0 {
			t.Fatal("excess database role reached provider", code, calls)
		}
	})
	t.Run("provider failure leaves protected pending unchanged", func(t *testing.T) {
		providerError = true
		code, _ := command(&bytes.Buffer{})
		providerError = false
		if code != 1 {
			t.Fatal("unverified storage returned success", code)
		}
		if _, got, err := source.store.Latest(ctx); err != nil || got != ref {
			t.Fatal("provider failure changed the protected checkpoint", err)
		}
	})
	for _, name := range []string{"JOURNAL_KEY_FILE", "RECOVERY_SIGNING_SEED_FILE"} {
		t.Run("active "+name+" change prevents publication", func(t *testing.T) {
			path := f.env[name]
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			during = func() {
				if err := os.WriteFile(path, bytes.Repeat([]byte{5}, 32), 0600); err != nil {
					t.Fatal(err)
				}
			}
			code, _ := command(&bytes.Buffer{})
			during = nil
			if err := os.WriteFile(path, original, 0600); err != nil {
				t.Fatal(err)
			}
			if code != 1 {
				t.Fatal("changed credential published a verified successor", code)
			}
			if _, got, err := source.store.Latest(ctx); err != nil || got != ref {
				t.Fatal("changed credential altered independent head", err)
			}
		})
	}
	t.Run("lost output and exact command retry retain one successor", func(t *testing.T) {
		if code, _ := command(lostPhotoRecoveryOutput{}); code != 1 {
			t.Fatal("lost operator output reported success", code)
		}
		head, successor, err := source.store.Latest(ctx)
		if err != nil || successor.Generation != ref.Generation+1 || head.Checkpoint.Cohort != mediaerasurejournal.CohortUnusedDeliveryPhoto {
			t.Fatal("durable photo successor unavailable", err)
		}
		status, err := source.journal.Read(ctx, p.Lookup())
		if err != nil || status.Verified == nil {
			t.Fatal("durable verified receipt unavailable", err)
		}
		verified := *status.Verified
		var output bytes.Buffer
		if code, diag := command(&output); code != 3 {
			t.Fatal("command retry did not retain quarantine", code, diag)
		}
		var result recoveryResult
		if json.Unmarshal(output.Bytes(), &result) != nil || result.Status != quarantined || result.SuccessorCheckpoint != successor {
			t.Fatal("command retry changed successor identity")
		}
		status, err = source.journal.Read(ctx, p.Lookup())
		if err != nil || status.Verified == nil || *status.Verified != verified {
			t.Fatal("command retry changed retained proof or timestamp", err)
		}
		var released bool
		if err := root.QueryRow(ctx, `SELECT released_at IS NOT NULL FROM media.bound_delivery_photo_restore_sessions WHERE restore_id=$1`, f.pin.RestoreID).Scan(&released); err != nil || released {
			t.Fatal("command recovery released owner serving", err)
		}
		if current, err := mediaerasurejournal.ReadRestorePin(f.config.pinFile); err != nil || current != f.pin {
			t.Fatal("command moved the independent operator pin", err)
		}
	})
}
