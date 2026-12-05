//go:build integration && (linux || darwin)

package main

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

func exerciseLegacyTerminalPhotoRestore(t *testing.T, ctx context.Context, f photoSourceFixture, source *pgx.Conn,
	loginURL url.URL, preJobName, earlierName, closedName string, receipt terminalPhotoErasureReceipt,
	proof mediaerasurejournal.TerminalPhotoErasureVerification, archived media.LegacyTerminalPhotoEvidence) {
	t.Helper()
	const reconcile, adopt, replay = "reconcile-legacy-terminal-photo-erasure", "adopt-legacy-terminal-photo-erasure", "replay-legacy-terminal-photo-erasure"
	runFor := func(database, phase string, want int) []byte {
		t.Helper()
		out := runTerminalReplayOperator(t, ctx, f, loginURL, database, phase, want)
		if strings.Contains(string(out), receipt.Intent.Asset.AssetID) {
			t.Fatal("legacy restore leaked the asset identifier")
		}
		return out
	}
	open := func(database string) *pgx.Conn {
		t.Helper()
		cfg := source.Config()
		cfg.Database = database
		conn, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			t.Fatal("legacy restore snapshot unavailable", err)
		}
		t.Cleanup(func() { _ = conn.Close(context.Background()) })
		return conn
	}
	preJob, older, closed := open(preJobName), open(earlierName), open(closedName)
	intent := receipt.Intent
	asset := intent.Asset.AssetID
	f.env["TERMINAL_ERASURE_RECONCILIATION_ENABLED"] = "true"
	runFor(closedName, reconcile, 2)
	delete(f.env, "TERMINAL_ERASURE_RECONCILIATION_ENABLED")
	f.env["LEGACY_TERMINAL_ERASURE_RECONCILIATION_ENABLED"] = "true"
	runFor(earlierName, reconcile, 1)
	first := runFor(closedName, reconcile, 3)
	if !bytes.Contains(first, []byte(proof.SHA256())) || !bytes.Equal(first, runFor(closedName, reconcile, 3)) {
		t.Fatal("restored legacy receipt was not exactly replayable")
	}
	var count int
	var digest string
	if err := closed.QueryRow(ctx, `SELECT count(*),min(verification_sha256) FROM media.legacy_terminal_photo_restore_reconciliations
		WHERE asset_id=$1`, asset).Scan(&count, &digest); err != nil || count != 1 || digest != proof.SHA256() {
		t.Fatal("legacy owner did not retain exactly one verified receipt", err)
	}
	var readable, required bool
	if err := closed.QueryRow(ctx, `SELECT has_table_privilege('planext4u_media_runtime','media.legacy_terminal_photo_restore_reconciliations','SELECT'),
		EXISTS(SELECT FROM media.bound_delivery_photo_restore_required_scopes() WHERE (tenant_id,country,namespace_id)=($1,'IN',$2))`,
		intent.Asset.TenantID, intent.Asset.NamespaceID).Scan(&readable, &required); err != nil || readable || !required {
		t.Fatal("legacy receipt did not require a protected startup pin or leaked SQL access", err)
	}
	_, err := closed.Exec(ctx, `UPDATE media.legacy_terminal_photo_restore_reconciliations SET verification_sha256=repeat('f',64)`)
	var modification *pgconn.PgError
	if !errors.As(err, &modification) || modification.Code != "P4M01" {
		t.Fatal("legacy owner receipt was mutable", err)
	}
	all, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrations.NewRunner(closed)
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Down(ctx, all, "media", 1); err == nil {
		t.Fatal("rollback discarded a legacy owner receipt")
	}

	runFor(closedName, adopt, 2)
	f.env["LEGACY_TERMINAL_ERASURE_ADOPTION_ENABLED"] = "true"
	dir := filepath.Dir(f.env["LEGACY_ERASURE_PLAN_FILE"])
	seed, successorPath := filepath.Join(dir, "legacy-adoption-seed"), filepath.Join(dir, "legacy-successor")
	f.env["RECOVERY_SIGNING_SEED_FILE"], f.env["TERMINAL_SUCCESSOR_PIN_FILE"] = seed, successorPath
	f.env["RECOVERY_SUCCESSOR_RESTORE_ID"] = uuid.NewString()
	if err := os.WriteFile(seed, bytes.Repeat([]byte{7}, 32), 0600); err != nil {
		t.Fatal(err)
	}
	runFor(source.Config().Database, adopt, 1)
	accepted := runFor(closedName, adopt, 3)
	successor, err := mediaerasurejournal.ReadRestorePin(successorPath)
	if err != nil || successor.Scope != intent.Pin.Scope || successor.RestoreID != f.env["RECOVERY_SUCCESSOR_RESTORE_ID"] ||
		successor.Checkpoint.Generation != intent.Pin.Checkpoint.Generation+1 {
		t.Fatal("legacy adoption did not publish the exact successor", err)
	}
	if err := os.Remove(successorPath); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(accepted, runFor(closedName, adopt, 3)) {
		t.Fatal("legacy adoption did not recover its lost output")
	}
	successorConfig := f.config
	successorConfig.pinFile = successorPath
	mounted, err := openPhotoPinnedSource(ctx, successorConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer mounted.close()
	signer, err := loadRecoverySigner(func(key string) string { return f.env[key] }, successorConfig)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := mediaerasurejournal.NewProtectionAuthority(mounted.journal, mounted.store, mounted.config.maxFiles, signer)
	clear(signer)
	if err != nil {
		t.Fatal(err)
	}
	alreadyAdopted := intent
	alreadyAdopted.Pin = successor
	if err := authority.ReserveTerminalPhotoErasure(ctx, alreadyAdopted, terminalErasureGuard{alreadyAdopted, func(ctx context.Context) error {
		return ctx.Err()
	}}); !errors.Is(err, mediaerasurejournal.ErrConflict) {
		t.Fatal("a completed asset could be reserved under its successor checkpoint", err)
	}
	delete(f.env, "RECOVERY_SIGNING_SEED_FILE")
	f.env["PIN_FILE"] = successorPath
	runFor(earlierName, "reconcile-photo", 1)
	runFor(closedName, replay, 2)
	f.env["LEGACY_TERMINAL_ERASURE_REPLAY_ENABLED"] = "true"
	ref := uuid.NewString()
	if _, err := older.Exec(ctx, `INSERT INTO ordering.idempotency_records
		(tenant_id,country,customer_identity_id,idempotency_key,request_fingerprint,response_payload,created_at)
		VALUES($1,'NG',$2,$3,repeat('a',64),jsonb_build_object('photo_asset_id',$4::text),now())`,
		uuid.NewString(), uuid.NewString(), ref, asset); err != nil {
		t.Fatal("could not seed restored delivery reference", err)
	}
	runFor(earlierName, replay, 1)
	var prior string
	if err := older.QueryRow(ctx, `SELECT lifecycle_state FROM media.assets WHERE id=$1`, asset).Scan(&prior); err != nil || prior != "PENDING_SCAN" {
		t.Fatal("blocked replay changed the earlier owner", err)
	}
	if _, err := older.Exec(ctx, `DELETE FROM ordering.idempotency_records WHERE idempotency_key=$1`, ref); err != nil {
		t.Fatal("could not clear the fixture reference", err)
	}
	out := runFor(earlierName, replay, 3)
	if !bytes.Contains(out, []byte(proof.SHA256())) || !bytes.Equal(out, runFor(earlierName, replay, 3)) {
		t.Fatal("legacy replay did not reproduce the original verification on retry")
	}
	receiptFacts := func(conn *pgx.Conn) string {
		t.Helper()
		var facts string
		if err := conn.QueryRow(ctx, `SELECT owner_facts::text FROM media.legacy_terminal_photo_restore_reconciliations
			WHERE asset_id=$1 AND verification_sha256=$2`, asset, proof.SHA256()).Scan(&facts); err != nil {
			t.Fatal("exact legacy receipt not present", err)
		}
		return facts
	}
	runFor(preJobName, "reconcile-photo", 1)
	terminalMediaStartup(t, ctx, f, preJobName, successorPath, false)
	mustExec := func(conn *pgx.Conn, sql string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql, args...); err != nil {
			t.Fatal("disposable legacy pre-job replay fixture failed", err)
		}
	}
	assertUnsubmitted := func(withJob bool) {
		t.Helper()
		var unchanged bool
		err := preJob.QueryRow(ctx, `SELECT a.lifecycle_state='PENDING_UPLOAD' AND a.version=1 AND a.processing_source_sha256 IS NULL
			AND u.completed_at IS NULL
			AND EXISTS(SELECT FROM media.processing_jobs j WHERE j.asset_id=a.id)=$2
			AND NOT EXISTS(SELECT FROM media.legacy_terminal_photo_restore_reconciliations t WHERE t.asset_id=a.id)
			FROM media.assets a JOIN media.upload_sessions u ON u.id=a.id AND u.asset_id=a.id WHERE a.id=$1`, asset, withJob).Scan(&unchanged)
		if err != nil || !unchanged {
			t.Fatal("failed legacy replay changed the pre-job backup", err)
		}
	}
	mustExec(preJob, `INSERT INTO media.processing_jobs (asset_id,tenant_id,country,owner_id,next_attempt_at,created_at)
		VALUES ($1,$2,'IN',$3,$4,$4)`, asset, intent.Asset.TenantID, archived.OwnerID, archived.Job.CreatedAt)
	runFor(preJobName, replay, 1)
	assertUnsubmitted(true)
	mustExec(preJob, `DELETE FROM media.processing_jobs WHERE asset_id=$1`, asset)
	mustExec(preJob, `UPDATE media.assets SET updated_at=$2 WHERE id=$1`, asset, archived.UpdatedAt)
	runFor(preJobName, replay, 1)
	assertUnsubmitted(false)
	mustExec(preJob, `UPDATE media.assets SET updated_at=created_at WHERE id=$1`, asset)
	mustExec(preJob, `CREATE FUNCTION media.fixture_refuse_legacy_receipt() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN RAISE EXCEPTION 'synthetic receipt commit failure'; END $$;
		CREATE TRIGGER fixture_refuse_legacy_receipt BEFORE INSERT ON media.legacy_terminal_photo_restore_reconciliations
		FOR EACH ROW EXECUTE FUNCTION media.fixture_refuse_legacy_receipt()`)
	runFor(preJobName, replay, 1)
	assertUnsubmitted(false)
	mustExec(preJob, `DROP TRIGGER fixture_refuse_legacy_receipt ON media.legacy_terminal_photo_restore_reconciliations;
		DROP FUNCTION media.fixture_refuse_legacy_receipt()`)
	runFor(preJobName, replay, 3)
	if !bytes.Equal(out, runFor(preJobName, replay, 3)) || receiptFacts(preJob) != receiptFacts(closed) {
		t.Fatal("pre-job backup did not recover the exact closed evidence and receipt")
	}
	for _, conn := range []*pgx.Conn{preJob, older} {
		var scheduled time.Time
		var finished bool
		err := conn.QueryRow(ctx, `SELECT next_attempt_at,completed_at IS NOT NULL AND lease_token IS NULL AND lease_until IS NULL
			FROM media.processing_jobs WHERE asset_id=$1`, asset).Scan(&scheduled, &finished)
		if err != nil || !finished || !scheduled.Equal(*archived.Job.NextAttemptAt) {
			t.Fatal("legacy replay did not restore the completed job and its authenticated schedule", err)
		}
	}
	terminalMediaStartup(t, ctx, f, preJobName, successorPath, false)
	runFor(preJobName, "reconcile-photo", 0)
	terminalMediaStartup(t, ctx, f, preJobName, successorPath, true)
	t.Log("pre-job backup recovered the signed completion and scheduling facts and passed owner release")
	if receiptFacts(older) != receiptFacts(closed) {
		t.Fatal("legacy replay changed archived owner facts")
	}
	receipts := terminalPhotoDigest([]byte(asset + ":" + proof.SHA256()))
	var exact, stale bool
	if err := older.QueryRow(ctx, `SELECT media.terminal_photo_restore_receipts_ready($1,'IN',$2,$3,$4),
		media.terminal_photo_restore_receipts_ready($1,'IN',$2,$3,'')`, intent.Asset.TenantID, intent.Asset.NamespaceID,
		intent.Pin.Scope.NamespaceSHA256, receipts).Scan(&exact, &stale); err != nil || !exact || stale {
		t.Fatal("legacy restore accepted a different or missing signed commitment", err)
	}
	terminalMediaStartup(t, ctx, f, earlierName, successorPath, false)
	runFor(earlierName, "reconcile-photo", 0)
	terminalMediaStartup(t, ctx, f, earlierName, successorPath, true)
	if _, err := older.Exec(ctx, `UPDATE media.processing_jobs SET attempts=attempts+1 WHERE asset_id=$1`, asset); err != nil {
		t.Fatal("could not simulate drift in the disposable owner", err)
	}
	if err := older.QueryRow(ctx, `SELECT media.terminal_photo_restore_receipts_ready($1,'IN',$2,$3,$4)`,
		intent.Asset.TenantID, intent.Asset.NamespaceID, intent.Pin.Scope.NamespaceSHA256, receipts).Scan(&exact); err != nil || exact {
		t.Fatal("legacy restore kept accepting its receipt after the archived owner facts changed", err)
	}
	terminalMediaStartup(t, ctx, f, earlierName, successorPath, false)
	if err := source.QueryRow(ctx, `SELECT count(*) FROM media.legacy_terminal_photo_restore_reconciliations`).Scan(&count); err != nil || count != 0 {
		t.Fatal("legacy restore changed the original owner database", err)
	}
	t.Log("legacy queued backup replayed the exact archived closure, carried one immutable receipt, passed signed owner release and rejected later drift")
}
