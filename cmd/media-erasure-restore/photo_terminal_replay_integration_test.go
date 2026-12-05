//go:build integration && (linux || darwin)

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
	"github.com/yazhsab/planext4u-backend/internal/mediawriterfence"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

func runTerminalReplayOperator(t *testing.T, ctx context.Context, f photoSourceFixture, loginURL url.URL, database, phase string, want int) []byte {
	t.Helper()
	loginURL.Path = "/" + database
	if err := os.WriteFile(f.config.databaseURLFile, []byte(loginURL.String()), 0600); err != nil {
		t.Fatal(err)
	}
	f.env["DATABASE_NAME"] = database
	var out, diagnostic bytes.Buffer
	if got := run(ctx, []string{phase}, f.getenv, &out, &diagnostic, nil); got != want {
		t.Fatalf("%s returned %d, want %d (%s)", phase, got, want, diagnostic.String())
	}
	return out.Bytes()
}

func exerciseEarlierTerminalPhotoReplay(t *testing.T, ctx context.Context, f photoSourceFixture, older *pgx.Conn,
	loginURL url.URL, asset, state string, revision int) {
	t.Helper()
	const phase = "replay-terminal-photo-erasure"
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := older.Exec(ctx, sql, args...); err != nil {
			t.Fatal("could not update disposable replay fixture", err)
		}
	}
	operator := func(phase string, want int) []byte {
		t.Helper()
		return runTerminalReplayOperator(t, ctx, f, loginURL, older.Config().Database, phase, want)
	}
	var doc terminalPhotoInventoryDocument
	var receipt terminalPhotoErasureReceipt
	if _, err := readTerminalRestoreInput(f.env["PROVIDER_VERSION_INVENTORY_FILE"], &doc); err != nil {
		t.Fatal(err)
	}
	input, err := readTerminalRestoreInput(f.env["TERMINAL_ERASURE_RECEIPT_FILE"], &receipt)
	if err != nil {
		t.Fatal(err)
	}
	var priorRevision int
	if err := older.QueryRow(ctx, "SELECT version FROM media.assets WHERE id=$1", asset).Scan(&priorRevision); err != nil {
		t.Fatal(err)
	}
	assertStillOpen := func() {
		t.Helper()
		var open, noReceipt bool
		if err := older.QueryRow(ctx, `SELECT b.closed_at IS NULL,NOT EXISTS
			(SELECT FROM media.terminal_photo_restore_reconciliations WHERE asset_id=b.asset_id)
			FROM media.delivery_photo_uploads b WHERE b.asset_id=$1`, asset).Scan(&open, &noReceipt); err != nil || !open || !noReceipt {
			t.Fatal("blocked replay changed the owner or published a receipt", err)
		}
	}
	operator(phase, 2)
	f.env["TERMINAL_ERASURE_REPLAY_ENABLED"] = "true"
	adopted := f.env["PIN_FILE"]
	f.env["PIN_FILE"] = f.config.pinFile
	operator(phase, 1)
	f.env["PIN_FILE"] = adopted
	originalReceipt := f.env["TERMINAL_ERASURE_RECEIPT_FILE"]
	substitute := filepath.Join(filepath.Dir(originalReceipt), uuid.NewString())
	intent := receipt.Intent
	receipt.Intent.ReviewerTrustSHA256 = strings.Repeat("8", 64)
	body, err := json.Marshal(receipt)
	if err != nil || os.WriteFile(substitute, body, 0600) != nil {
		t.Fatal("could not prepare substituted fixture receipt", err)
	}
	f.env["TERMINAL_ERASURE_RECEIPT_FILE"] = substitute
	operator(phase, 1)
	f.env["TERMINAL_ERASURE_RECEIPT_FILE"] = originalReceipt
	assertStillOpen()

	archives, err := filepath.Glob(filepath.Join(f.config.storeDir, "terminal-photo-adoption-*"))
	if err != nil {
		t.Fatal(err)
	}
	var archived bool
	for _, path := range archives {
		original := mustTerminalReplayRead(t, path)
		if !bytes.Contains(original, []byte(intent.EvidenceSHA256)) {
			continue
		}
		tampered := bytes.Replace(original, []byte(intent.EvidenceSHA256), []byte(strings.Repeat("d", 64)), 1)
		if err := os.WriteFile(path, tampered, 0600); err != nil {
			t.Fatal(err)
		}
		operator(phase, 1)
		assertStillOpen()
		if err := os.WriteFile(path, original, 0600); err != nil {
			t.Fatal(err)
		}
		archived = true
		break
	}
	if !archived {
		t.Fatal("fixture archive unavailable for signature check")
	}

	// A reference in a different country still protects this exact asset.
	reference := uuid.NewString()
	exec(`INSERT INTO ordering.idempotency_records
		(tenant_id,country,customer_identity_id,idempotency_key,request_fingerprint,response_payload,created_at)
		VALUES($1,'NG',$2,$3,repeat('a',64),jsonb_build_object('proof',jsonb_build_object('photo_asset_id',$4::text)),now())`,
		uuid.NewString(), uuid.NewString(), reference, "urn:uuid:"+strings.ToUpper(asset))
	operator(phase, 1)
	assertStillOpen()
	exec(`DELETE FROM ordering.idempotency_records WHERE idempotency_key=$1`, reference)

	// Retention must be current on the restored copy even for an adopted proof.
	hold := uuid.NewString()
	addHold := func(revision int, active bool) {
		t.Helper()
		exec(`INSERT INTO configuration.erasure_registry_versions(tenant_id,jurisdiction,kind,entity_id,revision,
			active,subject_id,field_id,evidence_id,terms,change_id,fingerprint,action,issuing_country,requested_by,approved_by,created_at)
			VALUES($1,'GLOBAL','HOLD',$2,$3,$4,$5,'*',$6,'{}'::jsonb,$7,repeat('c',64),'SYNTHETIC','IN',$8,$9,clock_timestamp())`,
			intent.Asset.TenantID, hold, revision, active, intent.Asset.SubjectID, doc.Evidence.Request.PolicyEvidenceID,
			uuid.NewString(), uuid.NewString(), uuid.NewString())
		exec(`INSERT INTO configuration.erasure_registry_heads(tenant_id,jurisdiction,kind,entity_id,revision)
			VALUES($1,'GLOBAL','HOLD',$2,$3) ON CONFLICT (tenant_id,jurisdiction,kind,entity_id) DO UPDATE SET revision=excluded.revision`,
			intent.Asset.TenantID, hold, revision)
	}
	addHold(1, true)
	operator(phase, 1)
	assertStillOpen()
	addHold(2, false)

	if priorRevision == 2 {
		lease, err := older.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Rollback(ctx)
		if _, err := lease.Exec(ctx, `UPDATE media.processing_jobs
			SET lease_token=$2,lease_until=clock_timestamp()+interval '30 seconds',attempts=attempts+1 WHERE asset_id=$1`,
			asset, uuid.NewString()); err != nil {
			t.Fatal(err)
		}
		operator(phase, 1)
		if err := lease.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		assertStillOpen()
	}

	beforeRelease := operator(phase, 3)
	if !strings.Contains(string(beforeRelease), "TERMINAL_ERASURE_REPLAYED_OWNER_RELEASE_REQUIRED") ||
		strings.Contains(string(beforeRelease), asset) || !bytes.Equal(beforeRelease, operator(phase, 3)) {
		t.Fatal("replay did not produce the same redacted receipt across retries")
	}
	var closed time.Time
	var replayed bool
	var gotState, digest string
	var gotRevision int
	err = older.QueryRow(ctx, `SELECT a.lifecycle_state,a.version,b.closed_at,t.replayed_at IS NOT NULL,t.verification_sha256
		FROM media.assets a JOIN media.delivery_photo_uploads b ON b.asset_id=a.id
		JOIN media.terminal_photo_restore_reconciliations t ON t.asset_id=a.id WHERE a.id=$1`, asset).
		Scan(&gotState, &gotRevision, &closed, &replayed, &digest)
	if err != nil || gotState != state || gotRevision != revision || !closed.Equal(doc.Evidence.Grant.ClosedAt) || !replayed ||
		!validSHA(digest) || !bytes.Equal(input.body, mustTerminalReplayRead(t, originalReceipt)) {
		t.Fatal("replay did not retain the exact archived closure and original input", err)
	}
	if revision == 3 {
		var attempts int
		var jobDone bool
		if err := older.QueryRow(ctx, `SELECT attempts,completed_at=$2 AND lease_token IS NULL AND lease_until IS NULL
			FROM media.processing_jobs WHERE asset_id=$1`, asset, closed).Scan(&attempts, &jobDone); err != nil || attempts != 0 || !jobDone {
			t.Fatal("replay fabricated a worker attempt or left the job active", err)
		}
	}
	all, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrations.NewRunner(older)
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Down(ctx, all, "media", 2); err == nil {
		t.Fatal("rollback discarded the immutable replay marker")
	}
	if err := runner.Up(ctx, all, "media"); err != nil {
		t.Fatal("could not restore the additive legacy receipt schema", err)
	}
	terminalMediaStartup(t, ctx, f, older.Config().Database, adopted, false)
	operator("reconcile-photo", 0)
	terminalMediaStartup(t, ctx, f, older.Config().Database, adopted, true)
	delete(f.env, "TERMINAL_ERASURE_REPLAY_ENABLED")
	t.Logf("older revision %d replayed exact %s closure and passed independently pinned owner release", priorRevision, state)
}

func mustTerminalReplayRead(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// The unqueued cohort runs the full provider SDK fixture. For the queued
// cohort, exercise the protected authority and owner using a second synthetic
// signed inventory so both receipts must survive in the same current head.
func exerciseQueuedTerminalPhotoReplay(t *testing.T, ctx context.Context, f photoSourceFixture, source *pgx.Conn, loginURL url.URL,
	olderNames []string, reconciledName, asset, evidenceID, catalog string, cutoff time.Time) {
	t.Helper()
	priorPin := f.env["PIN_FILE"]
	priorInventory, priorReceipt := f.env["PROVIDER_VERSION_INVENTORY_FILE"], f.env["TERMINAL_ERASURE_RECEIPT_FILE"]
	f.config.pinFile = priorPin
	f.config.databaseName = reconciledName
	loginURL.Path = "/" + reconciledName
	if err := os.WriteFile(f.config.databaseURLFile, []byte(loginURL.String()), 0600); err != nil {
		t.Fatal(err)
	}
	sourcePin, err := openPhotoPinnedSource(ctx, f.config)
	if err != nil {
		t.Fatal(err)
	}
	defer sourcePin.close()
	pool, err := openPhotoRestoreDatabase(ctx, f.config, f.env["DATABASE_LOGIN_ROLE"])
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	request := media.TerminalPhotoEvidenceRequest{
		TenantID: f.binding.TenantID, NamespaceID: f.binding.GenerationID, AssetID: uuid.MustParse(asset),
		PolicyEvidenceID: uuid.MustParse(evidenceID), DescriptorSHA256: f.pin.Scope.NamespaceSHA256,
		CatalogSHA256: catalog, PolicyRevision: 1, CutoffAt: cutoff, DrainSeconds: 1,
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	grant, err := media.LockUnreferencedTerminalPhotoEvidence(ctx, tx, request)
	if err != nil || grant.Revision != 3 || grant.OriginalVersionID != "recorded-original" {
		t.Fatal("queued closure was not independently eligible", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	document := terminalPhotoEvidenceDocument{Request: request, Grant: grant, ReferenceProof: media.TerminalPhotoReferenceProofVersion}
	evidenceBody, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	proofScope := mediawriterfence.TerminalPhotoScope{}
	if data, err := os.ReadFile(filepath.Join(filepath.Dir(priorInventory), "rejected-scope")); err != nil || json.Unmarshal(data, &proofScope) != nil {
		t.Fatal("queued scope unavailable", err)
	}
	part := media.TerminalPhotoObjectInventory{Versions: []media.PhotoRecoveryVersion{}}
	observedInventory := media.TerminalPhotoInventory{Original: part, Processed: part}
	inventory := terminalPhotoInventoryDocument{Format: terminalReferenceInventoryFormat, Scope: proofScope, Evidence: document, Inventory: observedInventory}
	inventoryBody, err := json.Marshal(inventory)
	if err != nil {
		t.Fatal(err)
	}
	intent := mediaerasurejournal.TerminalPhotoErasureIntent{Pin: sourcePin.pin,
		Asset: mediaerasurejournal.Scope{TenantID: request.TenantID.String(), Country: "IN", SubjectID: grant.OwnerID,
			AssetID: asset, NamespaceID: request.NamespaceID.String()},
		InventorySHA256: terminalPhotoDigest(inventoryBody), EvidenceSHA256: terminalPhotoDigest(evidenceBody),
		VersionManifestSHA256: observedInventory.ManifestSHA256(), PlanSHA256: strings.Repeat("a", 64),
		WriterTrustSHA256: strings.Repeat("b", 64), ReviewerTrustSHA256: strings.Repeat("c", 64),
	}
	receipt := terminalPhotoErasureReceipt{Format: terminalPhotoErasureReceiptFormat, Intent: intent, ProofSHA256: media.TerminalPhotoErasureProofSHA256(intent)}
	receiptBody, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	signer := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32))
	defer clear(signer)
	authority, err := mediaerasurejournal.NewProtectionAuthority(sourcePin.journal, sourcePin.store, f.config.maxFiles, signer)
	if err != nil || authority.ReserveTerminalPhotoErasure(ctx, intent, syntheticTerminalGuard{}) != nil {
		t.Fatal("could not reserve the queued synthetic proof", err)
	}
	if _, err := authority.SealTerminalPhotoErasureVerification(ctx, intent, terminalPhotoDigest(receiptBody),
		observedInventory.ManifestSHA256(), time.Now().UTC(), syntheticTerminalGuard{}); err != nil {
		t.Fatal(err)
	}

	private := filepath.Dir(priorInventory)
	f.env["PROVIDER_VERSION_INVENTORY_FILE"] = filepath.Join(private, "queued-inventory")
	f.env["TERMINAL_ERASURE_RECEIPT_FILE"] = filepath.Join(private, "queued-receipt")
	f.env["RECOVERY_SIGNING_SEED_FILE"] = filepath.Join(private, "queued-seed")
	f.env["RECOVERY_SUCCESSOR_RESTORE_ID"] = uuid.NewString()
	f.env["TERMINAL_SUCCESSOR_PIN_FILE"] = filepath.Join(private, "queued-successor")
	for path, body := range map[string][]byte{f.env["PROVIDER_VERSION_INVENTORY_FILE"]: inventoryBody,
		f.env["TERMINAL_ERASURE_RECEIPT_FILE"]: receiptBody, f.env["RECOVERY_SIGNING_SEED_FILE"]: signer.Seed()} {
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	seed := f.env["RECOVERY_SIGNING_SEED_FILE"]
	delete(f.env, "RECOVERY_SIGNING_SEED_FILE")
	runTerminalReplayOperator(t, ctx, f, loginURL, reconciledName, "reconcile-terminal-photo-erasure", 3)
	f.env["RECOVERY_SIGNING_SEED_FILE"] = seed
	runTerminalReplayOperator(t, ctx, f, loginURL, reconciledName, "adopt-terminal-photo-erasure", 3)
	delete(f.env, "RECOVERY_SIGNING_SEED_FILE")
	f.env["PIN_FILE"] = f.env["TERMINAL_SUCCESSOR_PIN_FILE"]

	// The second adoption preserves the first receipt. Reapply it from its
	// earlier archive under this newer pin before replaying the queued grant.
	queuedInventory, queuedReceipt := f.env["PROVIDER_VERSION_INVENTORY_FILE"], f.env["TERMINAL_ERASURE_RECEIPT_FILE"]
	for _, olderName := range olderNames {
		f.env["PROVIDER_VERSION_INVENTORY_FILE"], f.env["TERMINAL_ERASURE_RECEIPT_FILE"] = priorInventory, priorReceipt
		f.env["TERMINAL_ERASURE_REPLAY_ENABLED"] = "true"
		runTerminalReplayOperator(t, ctx, f, loginURL, olderName, "replay-terminal-photo-erasure", 3)
		runTerminalReplayOperator(t, ctx, f, loginURL, olderName, "reconcile-photo", 1)
		delete(f.env, "TERMINAL_ERASURE_REPLAY_ENABLED")
		f.env["PROVIDER_VERSION_INVENTORY_FILE"], f.env["TERMINAL_ERASURE_RECEIPT_FILE"] = queuedInventory, queuedReceipt

		config := source.Config().Copy()
		config.Database = olderName
		older, err := pgx.ConnectConfig(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = older.Close(context.Background()) })
		exerciseEarlierTerminalPhotoReplay(t, ctx, f, older, loginURL, asset, "REJECTED", 3)
	}
}

type syntheticTerminalGuard struct{}

func (syntheticTerminalGuard) WithTerminalPhotoErasureAuthority(ctx context.Context, _ mediaerasurejournal.TerminalPhotoErasureIntent,
	apply func(context.Context, func(context.Context) error) error) error {
	return apply(ctx, func(ctx context.Context) error { return ctx.Err() })
}
