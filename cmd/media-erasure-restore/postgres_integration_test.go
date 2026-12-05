//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

func TestScratchPostgresOwnerCommandUsesExactRestoreIncident(t *testing.T) {
	dsnPath := os.Getenv("P4U_RESTORE_COMMAND_TEST_DSN_FILE")
	database := os.Getenv("P4U_RESTORE_COMMAND_TEST_DB")
	if dsnPath == "" || database == "" {
		t.Skip("requires an independent scratch database")
	}
	f := fixtureSource(t, true)
	f.config.databaseURLFile = dsnPath
	f.config.databaseName = database
	ctx := t.Context()
	owner, err := openScratchOwner(ctx, f.config)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.close()
	plan, err := f.source.plan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	seedNamespace(t, owner, plan)

	env := map[string]string{
		"PIN_FILE": f.config.pinFile, "JOURNAL_DIR": f.config.journalDir, "CHECKPOINT_DIR": f.config.storeDir,
		"JOURNAL_KEY_FILE": f.config.journalKeyFile, "CHECKPOINT_PUBLIC_KEY_FILE": f.config.verifierFile,
		"DATABASE_URL_FILE": dsnPath, "DATABASE_NAME": database,
	}
	getenv := func(name string) string { return env[strings.TrimPrefix(name, prefix)] }
	execute := func() restoreResult {
		t.Helper()
		var output, diagnostics bytes.Buffer
		if code := run(ctx, []string{"reconcile"}, getenv, &output, &diagnostics, nil); code != 0 {
			t.Fatalf("actual owner reconcile failed code %d, %s", code, diagnostics.String())
		}
		var result restoreResult
		if err := json.Unmarshal(output.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	if ready, err := owner.Ready(ctx, plan); err != nil || ready {
		t.Fatalf("restore accepted before exact owner incident: %v", err)
	}
	if result := execute(); result.Status != released || result.Assets != 0 {
		t.Fatal("empty authenticated exact scope did not complete")
	}
	if ready, err := owner.Ready(ctx, plan); err != nil || !ready {
		t.Fatalf("owner did not record exact release: %v", err)
	}
	if result := execute(); result.Status != released {
		t.Fatal("same independent incident could not recover lost acknowledgement")
	}

	second := f.pin
	second.RestoreID = "88f236ce-470e-47ac-ac52-70ed9cb60058"
	writeFixturePin(t, f.config.pinFile, second)
	nextSource, err := openPinnedSource(ctx, f.config)
	if err != nil {
		t.Fatal(err)
	}
	defer nextSource.close()
	next, err := nextSource.plan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := owner.Begin(ctx, next); err != nil || state != quarantined {
		t.Fatalf("new incident with same checkpoint did not create exact quarantine: %v", err)
	}
	if ready, err := owner.Ready(ctx, plan); err != nil || ready {
		t.Fatalf("old released incident reopened the new quarantine: %v", err)
	}
	if result := execute(); result.Status != released {
		t.Fatal("new exact incident could not release its own empty inventory")
	}
	if ready, err := owner.Ready(ctx, next); err != nil || !ready {
		t.Fatalf("new independently pinned incident was not acknowledged: %v", err)
	}
	t.Run("read only pending observation", func(t *testing.T) {
		checkScratchPendingObservation(t, owner, dsnPath, database)
	})
}

func checkScratchPendingObservation(t *testing.T, owner *pgOwner, dsnPath, database string) {
	t.Helper()
	ctx := t.Context()
	f := fixtureSource(t, false)
	f.pin.RestoreID = "77f236ce-470e-47ac-ac52-70ed9cb60058"
	f.config.databaseURLFile, f.config.databaseName = dsnPath, database
	writeFixturePin(t, f.config.pinFile, f.pin)
	source, err := openPinnedSource(ctx, f.config)
	if err != nil {
		t.Fatal(err)
	}
	defer source.close()
	plan, err := source.plan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var pending mediaerasurejournal.PendingReceipt
	var verified mediaerasurejournal.Status
	updated := time.Now().UTC().Truncate(time.Microsecond)
	for _, entry := range plan.entries {
		seedScratchImportedSignature(t, owner, entry.status.Pending, updated)
		if entry.status.Verified == nil {
			pending = entry.status.Pending
		} else {
			verified = entry.status
		}
	}
	if !pending.Valid() || verified.Verified == nil {
		t.Fatal("disposable fixture must contain pending and verified receipts")
	}
	scope := pending.Pending.Anchor.Scope
	if state, err := owner.Begin(ctx, plan); err != nil || state != quarantined {
		t.Fatalf("pending restore incident did not begin: %v", err)
	}
	adoption := reconciledRecoveryGuard{source: source, owner: owner}
	adoptionChecks := 0
	apply := func(context.Context) error {
		adoptionChecks++
		return nil
	}
	verifiedSHA := verified.Verified.SHA256
	if err := adoption.WithReconciledRecoverySuccessor(ctx, plan.pin, plan.inventory, verifiedSHA, apply); err == nil || adoptionChecks != 0 {
		t.Fatal("a signed receipt without owner reconciliation authorized adoption")
	}
	var reconciledAsset string
	verifiedID := verified.Pending.Pending.Anchor.Scope.AssetID
	if err := owner.query(ctx, &reconciledAsset, `UPDATE media.bound_delivery_signature_restore_items
		SET tombstoned_at=$1,current_provider_sha256=$2,provider_observed_at=clock_timestamp()
		WHERE (tenant_id,country,namespace_id,restore_id,asset_id)=($3::uuid,$4,$5::uuid,$6::uuid,$7::uuid) RETURNING asset_id::text`,
		updated, strings.Repeat("b", 64), scope.TenantID, scope.Country, scope.NamespaceID, plan.pin.RestoreID, verifiedID); err != nil || reconciledAsset != verifiedID {
		t.Fatal("could not record the disposable fresh provider observation", err)
	}
	if err := adoption.WithReconciledRecoverySuccessor(ctx, plan.pin, plan.inventory, pending.SHA256, apply); err == nil || adoptionChecks != 0 {
		t.Fatal("a different receipt was adopted")
	}
	if err := adoption.WithReconciledRecoverySuccessor(ctx, plan.pin, plan.inventory, verifiedSHA, apply); err != nil || adoptionChecks != 1 {
		t.Fatal("the exact reconciled receipt could not be adopted while another asset remains pending", err)
	}
	if ready, err := owner.Ready(ctx, plan); err != nil || ready {
		t.Fatal("receipt adoption permitted serving with another pending asset", err)
	}

	guard := pgRecoveryGuard{owner: owner, pending: pending}
	if err := guard.WithRecoveryQuarantine(ctx, plan.pin, plan.inventory, func(context.Context) error {
		t.Fatal("read reached a pending item without its local tombstone")
		return nil
	}); err == nil {
		t.Fatal("a matching asset row bypassed the exact local tombstone")
	}
	markTombstone := func(restoreID string) {
		t.Helper()
		var marked string
		if err := owner.query(ctx, &marked, `UPDATE media.bound_delivery_signature_restore_items SET tombstoned_at=$1
			WHERE tenant_id=$2::uuid AND country=$3 AND namespace_id=$4::uuid AND restore_id=$5::uuid AND asset_id=$6::uuid
			RETURNING asset_id::text`, updated, scope.TenantID, scope.Country, scope.NamespaceID, restoreID, scope.AssetID); err != nil || marked != scope.AssetID {
			t.Fatalf("could not seed the exact imported tombstone: %v", err)
		}
	}
	markTombstone(plan.pin.RestoreID)
	other, err := openScratchOwner(ctx, f.config)
	if err != nil {
		t.Fatal(err)
	}
	defer other.close()
	calls := 0
	provider := fakePendingProvider(func(ctx context.Context, receipt mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error) {
		calls++
		if receipt != pending {
			t.Fatal("provider received a different pending receipt")
		}
		if state, err := other.Finish(ctx, plan); err != nil || state != blocked {
			t.Fatalf("exclusive owner operation acquired the observation's scope: %v", err)
		}
		return mediaerasurejournal.Verified{Lookup: receipt.Pending.Lookup(), PendingSHA256: receipt.SHA256,
			ObservedAt: updated, ProofSHA256: strings.Repeat("e", 64)}, nil
	})
	env := map[string]string{
		"PIN_FILE": f.config.pinFile, "JOURNAL_DIR": f.config.journalDir, "CHECKPOINT_DIR": f.config.storeDir,
		"JOURNAL_KEY_FILE": f.config.journalKeyFile, "CHECKPOINT_PUBLIC_KEY_FILE": f.config.verifierFile,
		"DATABASE_URL_FILE": dsnPath, "DATABASE_NAME": database, "PENDING_RECEIPT_SHA256": pending.SHA256,
	}
	var output, diagnostics bytes.Buffer
	getenv := func(name string) string { return env[strings.TrimPrefix(name, prefix)] }
	if code := run(ctx, []string{"observe-pending"}, getenv, &output, &diagnostics, provider); code != 3 {
		t.Fatalf("read-only pending command failed code %d, %s", code, diagnostics.String())
	}
	var result restoreResult
	if err := json.Unmarshal(output.Bytes(), &result); err != nil || result.Status != quarantined || result.RecoverablePending != 1 || calls != 1 ||
		strings.Contains(output.String(), scope.AssetID) || strings.Contains(output.String(), pending.SHA256) {
		t.Fatalf("incorrect observation output or private metadata leak: %v", err)
	}
	if ready, err := owner.Ready(ctx, plan); err != nil || ready {
		t.Fatal("read-only observation released the incident", err)
	}
	if state, err := owner.Finish(ctx, plan); err != nil || state != quarantined {
		t.Fatal("the read-only operation did not release its lock", err)
	}
	seedPath := filepath.Join(filepath.Dir(f.config.pinFile), "independent-recovery-seed")
	if err := os.WriteFile(seedPath, bytes.Repeat([]byte{7}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	env["RECOVERY_SIGNING_SEED_FILE"] = f.config.journalKeyFile
	output.Reset()
	diagnostics.Reset()
	if code := run(ctx, []string{"recover-pending"}, getenv, &output, &diagnostics, provider); code != 2 || calls != 1 || output.Len() != 0 {
		t.Fatal("reused journal credential authorized checkpoint recovery")
	}
	env["RECOVERY_SIGNING_SEED_FILE"] = seedPath
	recover := func() recoveryResult {
		t.Helper()
		output.Reset()
		diagnostics.Reset()
		if code := run(ctx, []string{"recover-pending"}, getenv, &output, &diagnostics, provider); code != 3 {
			t.Fatalf("exact pending recovery failed code %d, %s", code, diagnostics.String())
		}
		var result recoveryResult
		if err := json.Unmarshal(output.Bytes(), &result); err != nil || result.Status != quarantined ||
			result.SuccessorCheckpoint.Generation != plan.pin.Checkpoint.Generation+1 ||
			strings.Contains(output.String(), scope.AssetID) || strings.Contains(output.String(), pending.SHA256) {
			t.Fatalf("pending recovery returned an invalid aggregate or private data: %v", err)
		}
		return result
	}
	recovered := recover()
	if retry := recover(); retry != recovered || calls != 3 {
		t.Fatal("lost command acknowledgment did not return the same signed successor")
	}
	stillPinned, err := mediaerasurejournal.ReadRestorePin(f.config.pinFile)
	if err != nil || stillPinned != plan.pin {
		t.Fatal("recovery changed the independently retained pin", err)
	}
	if ready, err := owner.Ready(ctx, plan); err != nil || ready {
		t.Fatal("checkpoint recovery released its predecessor incident", err)
	}
	if _, err := source.plan(ctx); err == nil {
		t.Fatal("the predecessor pin still admitted preview after the recovered receipt was protected")
	}
	successor := plan.pin
	successor.Checkpoint = recovered.SuccessorCheckpoint
	successor.RestoreID = "66f236ce-470e-47ac-ac52-70ed9cb60058"
	writeFixturePin(t, f.config.pinFile, successor)
	nextSource, err := openPinnedSource(ctx, f.config)
	if err != nil {
		t.Fatal(err)
	}
	defer nextSource.close()
	nextPlan, err := nextSource.plan(ctx)
	if err != nil || nextPlan.pending != 0 || len(nextPlan.entries) != len(plan.entries) {
		t.Fatal("independently pinned successor did not authenticate the recovered receipt", err)
	}
	if ready, err := owner.Ready(ctx, nextPlan); err != nil || ready {
		t.Fatal("successor pin bypassed fresh owner and provider reconciliation", err)
	}
	// The owner accepts the caller-supplied digests when staging an incident.
	// A retained digest cannot authenticate altered DB fields at recovery time.
	altered := plan
	altered.pin.RestoreID = "55f236ce-470e-47ac-ac52-70ed9cb60058"
	altered.pin.Checkpoint = recovered.SuccessorCheckpoint
	var items []manifestItem
	if err := json.Unmarshal(plan.manifest, &items); err != nil {
		t.Fatal(err)
	}
	for index := range items {
		if items[index].AssetID == scope.AssetID {
			items[index].CatalogSHA256 = strings.Repeat("f", 64)
		}
	}
	altered.manifest, err = json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := owner.Begin(ctx, altered); err != nil || state != quarantined {
		t.Fatalf("could not model the altered disposable manifest: %v", err)
	}
	markTombstone(altered.pin.RestoreID)
	for _, attempt := range []restorePlan{plan, altered} {
		if err := guard.WithRecoveryQuarantine(ctx, attempt.pin, attempt.inventory, func(context.Context) error {
			t.Fatal("provider callback passed a superseded incident or altered approval")
			return nil
		}); err == nil {
			t.Fatal("superseded incident or altered approval bypassed the owner guard")
		}
	}
}

func seedScratchImportedSignature(t *testing.T, owner *pgOwner, pending mediaerasurejournal.PendingReceipt, updated time.Time) {
	t.Helper()
	ctx := t.Context()
	anchor, scope := pending.Pending.Anchor, pending.Pending.Anchor.Scope
	objectKey := "tenants/" + scope.TenantID + "/owners/" + scope.SubjectID + "/media/" + scope.AssetID
	// Model the imported asset after its Media16 tombstone. The media package
	// separately exercises how the owner functions produce that transition.
	tx, err := owner.connection.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE planext4u_media_owner`); err != nil {
		t.Fatal(err)
	}
	created, expires := anchor.UploadExpiresAt.Add(-time.Minute), anchor.UploadExpiresAt
	if _, err := tx.Exec(ctx, `INSERT INTO media.assets(id,tenant_id,country,owner_id,object_key,content_type,
		size_bytes,checksum_sha256,status,classification,created_at,updated_at,purpose,lifecycle_state,upload_expires_at,ready_at,version,resource_id)
		VALUES($1::uuid,$2::uuid,$3,$4,$5,'image/png',1024,$6,'DELETED','RESTRICTED',$7,$8,'DELIVERY_SIGNATURE','DELETED',$9,$7,4,$10)`,
		scope.AssetID, scope.TenantID, scope.Country, scope.SubjectID, objectKey, anchor.ProviderSHA256, created, updated, expires, anchor.ResourceID); err != nil {
		t.Fatalf("could not seed the disposable imported asset: %v", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO media.upload_sessions(id,asset_id,expires_at,completed_at,created_at)
		VALUES($1::uuid,$1::uuid,$2,$3,$3)`, scope.AssetID, expires, created); err != nil {
		t.Fatalf("could not seed the disposable upload: %v", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO media.delivery_signature_original_uploads(asset_id,namespace_id,tenant_id,country,rider_id,task_id,
		original_key,grant_created_at,grant_expires_at,grant_checksum_sha256,provider_version_id,provider_checksum_sha256,sealed_at)
		VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5::uuid,$6::uuid,$7,$8,$9,$10,$11,$10,$8)`,
		scope.AssetID, scope.NamespaceID, scope.TenantID, scope.Country, scope.SubjectID, anchor.ResourceID,
		objectKey, created, expires, anchor.ProviderSHA256, anchor.ProviderVersionID); err != nil {
		t.Fatalf("could not seed the bound disposable original: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("could not commit the disposable imported asset: %v", err)
	}
}

func seedNamespace(t *testing.T, owner *pgOwner, plan restorePlan) {
	t.Helper()
	tx, err := owner.connection.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		t.Fatal("could not open synthetic owner fixture")
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(t.Context(), `SET LOCAL ROLE planext4u_media_owner`); err != nil {
		t.Fatal("could not assume synthetic owner role")
	}
	pin := plan.pin
	if _, err := tx.Exec(t.Context(), `INSERT INTO media.delivery_signature_storage_namespaces(id,tenant_id,country,descriptor_sha256)
		VALUES($1,$2,$3,$4)`, pin.Scope.NamespaceID, pin.Scope.TenantID, pin.Scope.Country, pin.Scope.NamespaceSHA256); err != nil {
		t.Fatal("could not seed disposable Media14 namespace")
	}
	if _, err := tx.Exec(t.Context(), `INSERT INTO media.bound_delivery_signature_erasure_namespaces
		(namespace_id,journal_namespace_id,journal_descriptor_sha256,enabled) VALUES($1,$2,$3,false)`,
		pin.Scope.NamespaceID, pin.JournalID, pin.JournalSHA256); err != nil {
		t.Fatal("could not seed disposable Media15 journal binding")
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal("could not commit disposable exact owner fixture")
	}
}
