//go:build integration && (linux || darwin)

package fulfillment_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
	"github.com/yazhsab/planext4u-backend/internal/mediawriterfence"
	"github.com/yazhsab/planext4u-backend/internal/photorecoveryfixture"
)

func qualifyApprovedPhotoRecoverySDKCommands(t *testing.T, ctx context.Context, db *pgxpool.Pool, directory string,
	binary, wireFixture *string, values map[string]string, pin mediaerasurejournal.RestorePin,
	request mediaerasurejournal.PhotoPendingRecoveryRequest, prepared mediaerasurejournal.CheckpointRef,
	run func(string, int) photoCommandResult) {
	t.Helper()
	priorValues, priorBinary := maps.Clone(values), *binary
	defer func() { clear(values); maps.Copy(values, priorValues); *binary, *wireFixture = priorBinary, "" }()
	// Each independently protected journal branch gets its own restored database.
	// The parent fixture never observes this branch's different VERIFIED receipt.
	cfg := db.Config().ConnConfig
	if (cfg.Host != "127.0.0.1" && cfg.Host != "localhost") || !strings.HasPrefix(cfg.Database, "p4u_media_restore_photo_") {
		t.Fatal("SDK command archive requires an owned disposable photo database")
	}
	backup := exec.CommandContext(ctx, "pg_dump", "--format=custom", "--no-password")
	backup.Env = photoBackupEnvironment(db, cfg.Database)
	archive, err := backup.Output()
	if err != nil || len(archive) == 0 || len(archive) > 32<<20 {
		t.Fatal("approved command backup unavailable", err)
	}
	sdkDB := restorePhotoBackupForRecovery(t, ctx, db, archive, true)
	dsnBytes, err := os.ReadFile(values["DATABASE_URL_FILE"])
	if err != nil {
		t.Fatal(err)
	}
	dsn, err := url.Parse(strings.TrimSpace(string(dsnBytes)))
	if err != nil {
		t.Fatal("restricted fixture DSN unavailable")
	}
	database := sdkDB.Config().ConnConfig.Database
	dsn.Path = "/" + database
	values["DATABASE_NAME"], values["DATABASE_URL_FILE"] = database, filepath.Join(directory, "sdk-database")
	if err := os.WriteFile(values["DATABASE_URL_FILE"], []byte(dsn.String()), 0600); err != nil {
		t.Fatal(err)
	}
	values["JOURNAL_DIR"], values["CHECKPOINT_DIR"] = copyPhotoRecoveryFixture(t, values["JOURNAL_DIR"]), copyPhotoRecoveryFixture(t, values["CHECKPOINT_DIR"])
	values["PIN_FILE"] = filepath.Join(directory, "sdk-pin")
	body, err := json.Marshal(pin)
	if err != nil || os.WriteFile(values["PIN_FILE"], body, 0600) != nil {
		t.Fatal("SDK source pin unavailable", err)
	}
	values["PHOTO_RECOVERY_ENABLED"], values["RECOVERY_SIGNING_SEED_FILE"] = "true", filepath.Join(directory, "signer")
	*binary = filepath.Join(directory, "media-erasure-restore-sdk.test")
	build := exec.CommandContext(ctx, "go", "test", "-c", "-tags=integration", "-o", *binary, "../../cmd/media-erasure-restore")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build isolated SDK command harness: %v %s", err, output)
	}
	binding := media.DeliveryPhotoStorageBinding{GenerationID: uuid.MustParse(pin.Scope.NamespaceID), TenantID: uuid.MustParse(pin.Scope.TenantID), Country: "IN", Partition: values["AWS_PARTITION"], AccountID: values["AWS_ACCOUNT_ID"], Region: values["AWS_REGION"], OriginalBucket: values["ORIGINAL_BUCKET"], ProcessedBucket: values["PROCESSED_BUCKET"], UploadRoleARN: values["UPLOAD_ROLE_ARN"], ProcessorRoleARN: values["PROCESSOR_ROLE_ARN"], ErasureRoleARN: values["ERASURE_ROLE_ARN"]}
	binding.KeyPrefix = "tenants/" + pin.Scope.TenantID + "/owners/"
	anchor := request.Candidate.Anchor
	originalKey := binding.KeyPrefix + anchor.Scope.SubjectID + "/media/" + anchor.Scope.AssetID
	state := photorecoveryfixture.State{Config: media.S3PhotoBundleRecoveryConfig{Binding: binding, RecoveryRoleARN: values["RECOVERY_ROLE_ARN"], RecoveryWritersFenced: true}, Reader: values["READ_ROLE_ARN"], LoseReply: "DELETE:ORIGINAL", Objects: []photorecoveryfixture.Object{
		{Kind: "ORIGINAL", Key: originalKey, Version: anchor.ProviderVersionID, SHA256: anchor.ProviderSHA256, LastModified: anchor.LastRetainedAt, Payload: true},
		{Kind: "PROCESSED", Key: originalKey + "/" + media.PrivateProcessingVersion + "/" + anchor.ProviderSHA256, Version: anchor.PhotoBundle.DerivedVersionID, SHA256: anchor.PhotoBundle.DerivedSHA256, LastModified: anchor.LastRetainedAt, Payload: true},
	}}
	if err := sdkDB.QueryRow(ctx, `SELECT grant_content_type,grant_size_bytes,derived_content_type,derived_size_bytes FROM media.delivery_photo_uploads WHERE asset_id=$1`, anchor.Scope.AssetID).Scan(&state.Objects[0].ContentType, &state.Objects[0].SizeBytes, &state.Objects[1].ContentType, &state.Objects[1].SizeBytes); err != nil {
		t.Fatal(err)
	}
	*wireFixture = filepath.Join(directory, "sdk-state.json")
	if err := photorecoveryfixture.Save(*wireFixture, state); err != nil {
		t.Fatal(err)
	}
	if got := run("prepare-photo-recovery", 3); got.Checkpoint == nil || *got.Checkpoint != prepared {
		t.Fatal("SDK sequence did not retain exact preparation")
	}
	values["RECOVERY_SIGNING_SEED_FILE"] = ""
	values["PROVIDER_FENCE_SCOPE_FILE"] = filepath.Join(directory, "sdk-scope.json")
	run("describe-photo-recovery", 3)
	var scope mediawriterfence.PhotoScope
	body, err = os.ReadFile(values["PROVIDER_FENCE_SCOPE_FILE"])
	if err != nil || json.Unmarshal(body, &scope) != nil || !scope.Valid() {
		t.Fatal("SDK sequence scope unavailable", err)
	}
	issuer := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{21}, 32))
	values["PROVIDER_FENCE_PUBLIC_KEY_FILE"], values["PROVIDER_FENCE_FILE"] = filepath.Join(directory, "sdk-issuer-public"), filepath.Join(directory, "sdk-fence.json")
	if err := os.WriteFile(values["PROVIDER_FENCE_PUBLIC_KEY_FILE"], issuer.Public().(ed25519.PublicKey), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	attestation := mediawriterfence.PhotoAttestation{Scope: scope, FenceActivatedAt: now.Add(-2 * time.Second), DrainedAt: now.Add(-time.Second), IssuedAt: now, ExpiresAt: now.Add(3 * time.Minute), PriorWritersDrained: true, ConfigurationLocked: true}
	message, err := attestation.SigningBytes()
	if err != nil {
		t.Fatal(err)
	}
	body, err = json.Marshal(mediawriterfence.PhotoEnvelope{Attestation: attestation, Signature: hex.EncodeToString(ed25519.Sign(issuer, message))})
	if err != nil || os.WriteFile(values["PROVIDER_FENCE_FILE"], body, 0600) != nil {
		t.Fatal("SDK fence unavailable", err)
	}
	values["BARRIER_SEAL_FILE"] = filepath.Join(directory, "sdk-seal")
	if err := os.WriteFile(values["BARRIER_SEAL_FILE"], bytes.Repeat([]byte{27}, 32), 0600); err != nil {
		t.Fatal(err)
	}
	values["PROVIDER_VERSION_INVENTORY_FILE"] = filepath.Join(directory, "sdk-version-inventory.json")
	for i := range state.Objects {
		state.Objects[i].History = []media.ObjectVersionEntry{
			{VersionID: "synthetic-historical-payload", LastModified: anchor.LastRetainedAt.Add(-time.Hour)},
			{VersionID: "synthetic-historical-marker", DeleteMarker: true, LastModified: anchor.LastRetainedAt.Add(-time.Minute)},
		}
	}
	state.Objects[1].HeldVersion = "synthetic-historical-payload"
	if err := photorecoveryfixture.Save(*wireFixture, state); err != nil {
		t.Fatal(err)
	}
	run("inspect-photo-recovery", 1)
	if _, err := os.Lstat(values["PROVIDER_VERSION_INVENTORY_FILE"]); !os.IsNotExist(err) {
		t.Fatal("held historical version produced review evidence", err)
	}
	state, err = photorecoveryfixture.Load(*wireFixture)
	if err != nil {
		t.Fatal(err)
	}
	state.Objects[1].HeldVersion = ""
	if err := photorecoveryfixture.Save(*wireFixture, state); err != nil {
		t.Fatal(err)
	}
	inspected := run("inspect-photo-recovery", 3)
	retryInspection := run("inspect-photo-recovery", 3)
	body, err = os.ReadFile(values["PROVIDER_VERSION_INVENTORY_FILE"])
	digest := sha256.Sum256(body)
	var captured struct {
		Scope     mediawriterfence.PhotoScope  `json:"scope"`
		Inventory media.PhotoRecoveryInventory `json:"inventory"`
	}
	if err != nil || json.Unmarshal(body, &captured) != nil || captured.Scope != scope ||
		len(captured.Inventory.Original.Versions) != 3 || len(captured.Inventory.Processed.Versions) != 3 ||
		inspected.Status != "VERSION_INVENTORY_WRITTEN" || inspected.InventorySHA256 != hex.EncodeToString(digest[:]) ||
		inspected.InventorySHA256 != retryInspection.InventorySHA256 {
		t.Fatal("SDK inventory lost the exact bound scope, history or stable retry digest", err)
	}
	run("erase-photo-recovery", 1)
	state, err = photorecoveryfixture.Load(*wireFixture)
	if err != nil || state.Puts != 0 || state.Deletes != 0 {
		t.Fatal("historical inspection or unapproved erasure changed the provider fixture", err)
	}
	t.Log("restricted operator inventoried both historical payloads and markers, refused a hold, and kept unapproved deletion fenced")
	const historicalPhase = "erase-history-photo-recovery"
	run(historicalPhase, 2)
	values["HISTORICAL_RECOVERY_ENABLED"] = "true"
	values["HISTORICAL_APPROVAL_FILE"] = filepath.Join(directory, "sdk-history-approval.json")
	values["HISTORICAL_APPROVAL_PUBLIC_KEY_FILE"] = filepath.Join(directory, "sdk-history-review-public")
	reviewer := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{34}, 32))
	if err := os.WriteFile(values["HISTORICAL_APPROVAL_PUBLIC_KEY_FILE"], reviewer.Public().(ed25519.PublicKey), 0600); err != nil {
		t.Fatal(err)
	}
	writeReview := func(digest string) {
		t.Helper()
		now := time.Now().UTC()
		approval := mediawriterfence.PhotoHistoryApproval{ApprovalID: uuid.NewString(), Scope: scope, VersionInventorySHA256: digest, IssuedAt: now, ExpiresAt: now.Add(2 * time.Minute)}
		message, err := approval.SigningBytes()
		if err != nil {
			t.Fatal(err)
		}
		review, err := json.Marshal(mediawriterfence.PhotoHistoryEnvelope{Approval: approval, Signature: hex.EncodeToString(ed25519.Sign(reviewer, message))})
		if err != nil || os.WriteFile(values["HISTORICAL_APPROVAL_FILE"], review, 0600) != nil {
			t.Fatal("SDK historical review unavailable", err)
		}
	}
	writeReview(strings.Repeat("a", 64))
	run(historicalPhase, 1)
	rejected, err := photorecoveryfixture.Load(*wireFixture)
	if err != nil || rejected.Requests != state.Requests || rejected.Puts != 0 || rejected.Deletes != 0 {
		t.Fatal("mismatched signed review reached the SDK", err)
	}
	writeReview(inspected.InventorySHA256)
	run(historicalPhase, 1)
	erased := run(historicalPhase, 3)
	retryErasure := run(historicalPhase, 3)
	if erased.Status != "HISTORICAL_VERSIONS_ERASED" || retryErasure.Status != erased.Status ||
		erased.InventorySHA256 != inspected.InventorySHA256 || retryErasure.InventorySHA256 != erased.InventorySHA256 ||
		len(erased.ProofSHA256) != 64 || retryErasure.ProofSHA256 != erased.ProofSHA256 {
		t.Fatal("historical recovery omitted exact inventory and proof or changed them on retry")
	}
	state, err = photorecoveryfixture.Load(*wireFixture)
	if err != nil || state.Puts != 2 || state.Deletes != 6 || state.LostReply != "DELETE:ORIGINAL" ||
		state.Objects[0].Payload || state.Objects[1].Payload || !state.Objects[0].Barrier || !state.Objects[1].Barrier ||
		len(state.Objects[0].History) != 0 || len(state.Objects[1].History) != 0 {
		t.Fatal("SDK retry duplicated or omitted exact storage effects", err, state.Puts, state.Deletes)
	}
	values["RECOVERY_SIGNING_SEED_FILE"] = filepath.Join(directory, "signer")
	values["RECOVERY_SUCCESSOR_RESTORE_ID"] = uuid.NewString()
	verified := run("verify-photo-recovery", 3)
	if verified.Checkpoint == nil {
		t.Fatal("SDK verification omitted protected successor")
	}
	if retry := run("verify-photo-recovery", 3); retry.Checkpoint == nil || *retry.Checkpoint != *verified.Checkpoint {
		t.Fatal("SDK verification retry changed successor")
	}
	nextPin := pin
	nextPin.RestoreID, nextPin.Checkpoint = values["RECOVERY_SUCCESSOR_RESTORE_ID"], *verified.Checkpoint
	assertAdmission := func(want bool) {
		t.Helper()
		key, err := os.ReadFile(values["JOURNAL_KEY_FILE"])
		if err != nil {
			t.Fatal(err)
		}
		defer clear(key)
		public, err := os.ReadFile(values["CHECKPOINT_PUBLIC_KEY_FILE"])
		if err != nil {
			t.Fatal(err)
		}
		journal, err := mediaerasurejournal.OpenDeliveryPhotoDirectory(ctx, values["JOURNAL_DIR"], nextPin.JournalID, key)
		if err != nil {
			t.Fatal(err)
		}
		defer journal.Close()
		store, err := mediaerasurejournal.OpenCheckpointStore(ctx, values["CHECKPOINT_DIR"], nextPin.JournalID, nextPin.JournalSHA256, ed25519.PublicKey(public))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		_, err = media.LoadBoundPhotoRestorePlan(ctx, nextPin, journal, store, ed25519.PublicKey(public), 64)
		if (err == nil) != want {
			t.Fatal("SDK sequence ordinary journal admission disagrees with completion state", want, err)
		}
	}
	assertAdmission(false)
	body, err = json.Marshal(nextPin)
	if err != nil || os.WriteFile(values["PIN_FILE"], body, 0600) != nil {
		t.Fatal("SDK successor pin unavailable", err)
	}
	ownerLogin, ownerPassword := "photo_completion_"+strings.ReplaceAll(uuid.NewString(), "-", ""), uuid.NewString()
	identifier := pgx.Identifier{ownerLogin}.Sanitize()
	if _, err := sdkDB.Exec(ctx, "CREATE ROLE "+identifier+" LOGIN NOINHERIT NOSUPERUSER NOCREATEROLE NOCREATEDB NOREPLICATION NOBYPASSRLS PASSWORD '"+ownerPassword+"'"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := db.Exec(cleanup, "DROP ROLE "+identifier); err != nil {
			t.Error(err)
		}
	})
	if _, err := sdkDB.Exec(ctx, "GRANT planext4u_media_owner TO "+identifier); err != nil {
		t.Fatal(err)
	}
	dsn.User = url.UserPassword(ownerLogin, ownerPassword)
	values["DATABASE_URL_FILE"], values["DATABASE_LOGIN_ROLE"] = filepath.Join(directory, "sdk-owner-database"), ownerLogin
	if err := os.WriteFile(values["DATABASE_URL_FILE"], []byte(dsn.String()), 0600); err != nil {
		t.Fatal(err)
	}
	run("adopt-photo-recovery", 1)
	values["RECOVERY_SIGNING_SEED_FILE"] = ""
	if got := run("reconcile-photo-recovery", 3); got.Status != "OWNER_RECONCILED" {
		t.Fatal("SDK owner did not reconcile", got.Status)
	}
	assertAdmission(false)
	values["RECOVERY_SIGNING_SEED_FILE"] = filepath.Join(directory, "signer")
	if got := run("adopt-photo-recovery", 3); got.Status != "ADOPTED" {
		t.Fatal("SDK completion not adopted", got.Status)
	}
	if got := run("adopt-photo-recovery", 3); got.Status != "ADOPTED" {
		t.Fatal("SDK adoption retry changed result", got.Status)
	}
	assertAdmission(true)
	state, err = photorecoveryfixture.Load(*wireFixture)
	if err != nil || state.Puts != 2 || state.Deletes != 6 {
		t.Fatal("read-only completion mutated storage", err)
	}
	t.Logf("Historical recovery passed against a separately restored owner and synthetic SDK transport; %d SDK requests, two PUTs, six exact DELETEs, lost DELETE acknowledgement and exact retries", state.Requests)
}
