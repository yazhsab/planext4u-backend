//go:build integration && (linux || darwin)

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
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
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/photorecoveryfixture"
)

// Take an exact database snapshot before or after grant closure without
// manufacturing an invalid lifecycle row in the restored database.
func cloneTerminalPhotoDatabase(t *testing.T, ctx context.Context, source *pgx.Conn, suffix string) (*pgx.Conn, string) {
	t.Helper()
	config := source.Config()
	database := config.Database + suffix
	if (!strings.HasPrefix(config.Database, "p4u_media_restore_terminal_") &&
		!strings.HasPrefix(config.Database, "p4u_media_restore_legacy_")) || !scratchDatabaseName(database) {
		t.Fatal("terminal fixture clone requires a disposable database")
	}
	adminConfig := config.Copy()
	adminConfig.Database = "postgres"
	admin, err := pgx.ConnectConfig(ctx, adminConfig)
	if err != nil {
		t.Fatal("terminal fixture maintenance connection unavailable", err)
	}
	defer admin.Close(context.Background())
	if err := source.Close(ctx); err != nil {
		t.Fatal(err)
	}
	name := pgx.Identifier{database}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name+" TEMPLATE "+pgx.Identifier{config.Database}.Sanitize()); err != nil {
		t.Fatal("terminal fixture snapshot failed", err)
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		conn, err := pgx.ConnectConfig(cleanup, adminConfig)
		if err != nil {
			t.Error("terminal fixture cleanup connection unavailable", err)
			return
		}
		defer conn.Close(cleanup)
		if _, err := conn.Exec(cleanup, "DROP DATABASE "+name); err != nil {
			t.Error("terminal fixture clone cleanup failed", err)
		}
	})
	reopened, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		t.Fatal("terminal fixture source reconnect failed", err)
	}
	return reopened, database
}

func exerciseTerminalPhotoOwnerReconciliation(t *testing.T, ctx context.Context, f photoSourceFixture, source *pgx.Conn,
	loginURL url.URL, earlierName, restoredName, wirePath, asset, inventorySHA string) {
	t.Helper()
	openRoot := func(name string) *pgx.Conn {
		t.Helper()
		config := source.Config()
		config.Database = name
		db, err := pgx.ConnectConfig(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close(context.Background()) })
		return db
	}
	older, restored := openRoot(earlierName), openRoot(restoredName)
	all, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	emptyRunner, err := migrations.NewRunner(older)
	if err != nil {
		t.Fatal(err)
	}
	if err := emptyRunner.Down(ctx, all, "media", 4); err != nil {
		t.Fatal("empty reconciliation schema could not be rolled back", err)
	}
	if err := emptyRunner.Up(ctx, all, "media"); err != nil {
		t.Fatal("empty reconciliation schema could not be reapplied", err)
	}
	runFor := func(database string, want int) originalRecoveryResult {
		t.Helper()
		loginURL.Path = "/" + database
		if err := os.WriteFile(f.config.databaseURLFile, []byte(loginURL.String()), 0600); err != nil {
			t.Fatal(err)
		}
		f.env["DATABASE_NAME"] = database
		var stdout, stderr bytes.Buffer
		if got := run(ctx, []string{"reconcile-terminal-photo-erasure"}, f.getenv, &stdout, &stderr, nil); got != want {
			t.Fatalf("terminal owner reconciliation returned %d, want %d (%s)", got, want, stderr.String())
		}
		var result originalRecoveryResult
		if want == 3 && (json.Unmarshal(stdout.Bytes(), &result) != nil || stderr.Len() != 0 ||
			strings.Contains(stdout.String(), asset)) || want != 3 && stdout.Len() != 0 {
			t.Fatal("terminal owner reconciliation emitted inconsistent output")
		}
		return result
	}
	before, err := photorecoveryfixture.Load(wirePath)
	if err != nil {
		t.Fatal(err)
	}
	runFor(restoredName, 2)
	f.env["TERMINAL_ERASURE_RECONCILIATION_ENABLED"] = "true"
	// An older backup is a real copy of the owner before its grant closed.
	runFor(earlierName, 1)
	var lifecycle string
	var count int
	if err := older.QueryRow(ctx, `SELECT lifecycle_state,(SELECT count(*) FROM media.terminal_photo_restore_reconciliations)
		FROM media.assets WHERE id=$1`, asset).Scan(&lifecycle, &count); err != nil || lifecycle != "PENDING_UPLOAD" || count != 0 {
		t.Fatal("older restore changed the grant or recorded verification", err)
	}
	first, retry := runFor(restoredName, 3), runFor(restoredName, 3)
	if first.Status != "TERMINAL_ERASURE_OWNER_RECONCILED_RESTORE_FENCED" || first != retry ||
		first.InventorySHA256 != inventorySHA || !validSHA(first.ProofSHA256) {
		t.Fatal("owner reconciliation did not reproduce the exact sealed evidence")
	}
	var digest string
	if err := restored.QueryRow(ctx, `SELECT count(*),min(verification_sha256) FROM media.terminal_photo_restore_reconciliations
		WHERE asset_id=$1`, asset).Scan(&count, &digest); err != nil || count != 1 || digest != first.ProofSHA256 {
		t.Fatal("retry did not retain exactly one restored owner receipt", err)
	}
	if err := source.QueryRow(ctx, "SELECT count(*) FROM media.terminal_photo_restore_reconciliations").Scan(&count); err != nil || count != 0 {
		t.Fatal("the source owner was changed during restore reconciliation", err)
	}
	var required, tableReadable bool
	if err := restored.QueryRow(ctx, `SELECT EXISTS(SELECT FROM media.bound_delivery_photo_restore_required_scopes() WHERE
		(tenant_id,country,namespace_id)=($1::uuid,'IN',$2::uuid)),
		has_table_privilege('planext4u_media_runtime','media.terminal_photo_restore_reconciliations','SELECT')`,
		f.pin.Scope.TenantID, f.pin.Scope.NamespaceID).Scan(&required, &tableReadable); err != nil || !required || tableReadable {
		t.Fatal("terminal history did not require a protected pin or leaked table access", err)
	}
	_, err = restored.Exec(ctx, `UPDATE media.terminal_photo_restore_reconciliations SET verification_sha256=repeat('f',64)`)
	var modified *pgconn.PgError
	if !errors.As(err, &modified) || modified.Code != "P4M01" {
		t.Fatal("owner receipt was mutable", err)
	}
	runner, err := migrations.NewRunner(restored)
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Down(ctx, all, "media", 3); err == nil {
		t.Fatal("rollback discarded the restored owner receipt")
	}
	if err := runner.Up(ctx, all, "media"); err != nil {
		t.Fatal("could not restore the additive replay schema", err)
	}
	runFor(restoredName, 3)
	exerciseTerminalPhotoAdoption(t, ctx, f, source, loginURL, earlierName, restoredName, first.ProofSHA256, asset)
	exerciseEarlierTerminalPhotoReplay(t, ctx, f, older, loginURL, asset, "EXPIRED", 2)

	after, err := photorecoveryfixture.Load(wirePath)
	if err != nil || after.Requests != before.Requests || after.Deletes != before.Deletes || after.Puts != before.Puts {
		t.Fatal("database reconciliation contacted storage", err)
	}
	t.Log("owner reconciliation accepted the post-closure snapshot, rejected the older snapshot, and wrote one immutable receipt without provider access")
}

func exerciseTerminalPhotoAdoption(t *testing.T, ctx context.Context, f photoSourceFixture, source *pgx.Conn,
	loginURL url.URL, earlier, restored, verification, asset string) {
	t.Helper()
	operator := func(name, phase string, want int) []byte {
		t.Helper()
		loginURL.Path = "/" + name
		if err := os.WriteFile(f.config.databaseURLFile, []byte(loginURL.String()), 0600); err != nil {
			t.Fatal(err)
		}
		f.env["DATABASE_NAME"] = name
		var out, diag bytes.Buffer
		if got := run(ctx, []string{phase}, f.getenv, &out, &diag, nil); got != want {
			t.Fatalf("%s returned %d, want %d (%s)", phase, got, want, diag.String())
		}
		if strings.Contains(out.String(), asset) || (want != 0 && want != 3 && out.Len() != 0 && !strings.Contains(out.String(), `"status":"BLOCKED"`)) {
			t.Fatal("restore returned private or inconsistent output")
		}
		return out.Bytes()
	}

	const phase = "adopt-terminal-photo-erasure"
	operator(restored, phase, 2)
	parent, err := filepath.EvalSymlinks(filepath.Dir(f.config.pinFile))
	if err != nil {
		t.Fatal(err)
	}
	seed := filepath.Join(parent, "adoption-seed")
	pinPath := filepath.Join(parent, "successor-pin")
	successorID := uuid.NewString()
	f.env["TERMINAL_ERASURE_ADOPTION_ENABLED"] = "true"
	f.env["RECOVERY_SIGNING_SEED_FILE"], f.env["RECOVERY_SUCCESSOR_RESTORE_ID"] = seed, successorID
	f.env["TERMINAL_SUCCESSOR_PIN_FILE"] = pinPath
	if err := os.WriteFile(seed, bytes.Repeat([]byte{6}, 32), 0600); err != nil {
		t.Fatal(err)
	}
	operator(restored, phase, 1)
	if err := os.WriteFile(seed, bytes.Repeat([]byte{7}, 32), 0600); err != nil {
		t.Fatal(err)
	}
	operator(earlier, phase, 1)
	// The source contains the same closed grant, but no durable owner receipt.
	operator(source.Config().Database, phase, 1)
	if _, err := os.Lstat(pinPath); !os.IsNotExist(err) {
		t.Fatal("unauthorized adoption published a successor pin", err)
	}
	result := operator(restored, phase, 3)
	pin, err := mediaerasurejournal.ReadRestorePin(pinPath)
	if err != nil || pin.RestoreID != successorID || pin.Checkpoint.Generation != f.pin.Checkpoint.Generation+1 ||
		pin.Scope != f.pin.Scope || pin.JournalID != f.pin.JournalID || pin.JournalSHA256 != f.pin.JournalSHA256 {
		t.Fatal("adoption did not produce the exact next pin", err)
	}
	if err := os.Remove(pinPath); err != nil {
		t.Fatal(err)
	}
	retry := operator(restored, phase, 3)
	recovered, err := mediaerasurejournal.ReadRestorePin(pinPath)
	if err != nil || pin != recovered || !bytes.Equal(result, retry) {
		t.Fatal("lost output retry produced a different pin", err)
	}
	f.env["RECOVERY_SUCCESSOR_RESTORE_ID"] = uuid.NewString()
	f.env["TERMINAL_SUCCESSOR_PIN_FILE"] = pinPath + "-different-id"
	operator(restored, phase, 1)
	if _, err := os.Lstat(pinPath + "-different-id"); !os.IsNotExist(err) {
		t.Fatal("adoption published a conflicting successor incident")
	}
	delete(f.env, "RECOVERY_SIGNING_SEED_FILE")
	operator(restored, "preview-photo", 1)
	forgedPin := pin
	forgedPin.RestoreID = uuid.NewString()
	forgedPath := pinPath + "-wrong-incident"
	writeFixturePin(t, forgedPath, forgedPin)
	f.env["PIN_FILE"] = forgedPath
	operator(restored, "preview-photo", 1)
	f.env["PIN_FILE"] = pinPath
	operator(earlier, "reconcile-photo", 1)
	operator(source.Config().Database, "reconcile-photo", 1)
	terminalMediaStartup(t, ctx, f, earlier, pinPath, false)
	terminalMediaStartup(t, ctx, f, restored, pinPath, false)
	operator(restored, "reconcile-photo", 0)
	terminalMediaStartup(t, ctx, f, restored, f.config.pinFile, false)
	terminalMediaStartup(t, ctx, f, restored, pinPath, true)

	checkpointConfig := f.config
	checkpointConfig.pinFile = pinPath
	pinned, err := openPhotoPinnedSource(ctx, checkpointConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.close()
	plan, err := pinned.plan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	checkpoint := plan.Checkpoint()
	if checkpoint.TerminalReceiptsSHA256 != terminalPhotoDigest([]byte(asset+":"+verification)) {
		t.Fatal("signed successor omitted the verified owner receipt")
	}
	nextSigner := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32))
	defer clear(nextSigner)
	signed, err := pinned.store.PinnedLatest(ctx, pin)
	if err != nil {
		t.Fatal(err)
	}
	advanced, _, err := pinned.journal.AdvanceCheckpoint(ctx, f.config.maxFiles, signed, pin.Checkpoint, nextSigner)
	if err != nil {
		t.Fatal(err)
	}
	nextReceipts, err := advanced.Checkpoint.TerminalPhotoReceiptsSHA256(pin.Scope)
	if err != nil || nextReceipts != checkpoint.TerminalReceiptsSHA256 {
		t.Fatal("a later inventory checkpoint did not preserve terminal receipt history", err)
	}
	for _, database := range []string{earlier, source.Config().Database, restored} {
		conf, err := pgxpool.ParseConfig(source.Config().ConnString())
		if err != nil {
			t.Fatal(err)
		}
		conf.ConnConfig.Database = database
		conf.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
			_, err := conn.Exec(ctx, "SET ROLE planext4u_media_runtime")
			return err
		}
		pool, err := pgxpool.NewWithConfig(ctx, conf)
		if err != nil {
			t.Fatal(err)
		}
		repository, err := media.NewPostgresRepository(pool)
		if err != nil {
			t.Fatal(err)
		}
		authorityErr := repository.PhotoRestoreAuthorityReady(ctx)
		admissionErr := repository.PhotoRestoreCheckpointReady(ctx, checkpoint)
		pool.Close()
		if authorityErr != nil || (admissionErr == nil) != (database == restored) {
			t.Fatalf("Media runtime admission disagreed with restored proof, authority=%v admission=%v", authorityErr, admissionErr)
		}
	}
	t.Log("successor adoption recovered the exact pin after lost output; the Media runtime admitted only the released owner with the sealed receipt")
}
