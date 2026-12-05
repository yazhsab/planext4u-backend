//go:build integration && (linux || darwin)

package fulfillment_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
	"github.com/yazhsab/planext4u-backend/internal/mediawriterfence"
	"github.com/yazhsab/planext4u-backend/internal/photorecoveryfixture"
)

type photoCommandResult struct {
	Status          string                             `json:"status"`
	Checkpoint      *mediaerasurejournal.CheckpointRef `json:"checkpoint,omitempty"`
	InventorySHA256 string                             `json:"inventory_sha256,omitempty"`
	ProofSHA256     string                             `json:"proof_sha256,omitempty"`
}

// This command gate uses the real restored delivery sources, current Admin
// approval and restricted login. Only this synthetic fixture's exact protected
// journal is forked, preserving the parent library's independent retry checks.
func qualifyApprovedPhotoRecoveryCommand(t *testing.T, ctx context.Context, db *pgxpool.Pool, journalPath, storePath string,
	material photoRecoveryMaterial, public ed25519.PublicKey, pin mediaerasurejournal.RestorePin, request mediaerasurejournal.PhotoPendingRecoveryRequest,
	inventory, login, password string, token uuid.UUID) func(mediaerasurejournal.RestorePin, string, string, string, string) {
	t.Helper()
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(directory, "media-erasure-restore")
	build := exec.CommandContext(ctx, "go", "build", "-o", binary, "../../cmd/media-erasure-restore")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build photo operator: %v %s", err, output)
	}
	cfg := db.Config().ConnConfig
	dsn := url.URL{Scheme: "postgresql", Host: net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port))), Path: "/" + cfg.Database, User: url.UserPassword(login, password), RawQuery: "sslmode=disable"}
	files := map[string][]byte{"database": []byte(dsn.String()), "journal-key": material.key, "verifier": public, "signer": material.signer.Seed()}
	pinBytes, err := json.Marshal(pin)
	if err != nil {
		t.Fatal(err)
	}
	files["pin"] = pinBytes
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(directory, name), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	values := map[string]string{
		"PHOTO_RECOVERY_ENABLED": "true", "PIN_FILE": filepath.Join(directory, "pin"), "JOURNAL_DIR": copyPhotoRecoveryFixture(t, journalPath), "CHECKPOINT_DIR": copyPhotoRecoveryFixture(t, storePath),
		"JOURNAL_KEY_FILE": filepath.Join(directory, "journal-key"), "CHECKPOINT_PUBLIC_KEY_FILE": filepath.Join(directory, "verifier"), "MAX_FILES": "64",
		"DATABASE_NAME": cfg.Database, "DATABASE_URL_FILE": filepath.Join(directory, "database"), "RECOVERY_DATABASE_LOGIN_ROLE": login, "RECOVERY_ASSET_ID": request.Candidate.Anchor.Scope.AssetID,
		"RECOVERY_LEASE_ID": token.String(), "RECOVERY_CHANGE_ID": request.Candidate.ApprovalChangeID, "RECOVERY_INVENTORY_SHA256": inventory, "RECOVERY_DRAIN_SECONDS": "1", "RECOVERY_SIGNING_SEED_FILE": filepath.Join(directory, "signer"),
		"AWS_PARTITION": "aws", "AWS_ACCOUNT_ID": "123456789012", "AWS_REGION": "ap-south-1", "ORIGINAL_BUCKET": "p4u-bound-photo-original", "PROCESSED_BUCKET": "p4u-bound-photo-processed",
		"UPLOAD_ROLE_ARN": "arn:aws:iam::123456789012:role/photo-upload", "PROCESSOR_ROLE_ARN": "arn:aws:iam::123456789012:role/photo-process", "ERASURE_ROLE_ARN": "arn:aws:iam::123456789012:role/photo-erasure",
		"READ_ROLE_ARN": "arn:aws:iam::123456789012:role/photo-recovery-observer", "RECOVERY_ROLE_ARN": "arn:aws:iam::123456789012:role/photo-recovery", "RECOVERY_WRITERS_FENCED": "true",
		"PROVIDER_FENCE_SCOPE_FILE": filepath.Join(directory, "scope.json"),
	}
	wireFixture := ""
	run := func(phase string, want int) photoCommandResult {
		t.Helper()
		command := exec.CommandContext(ctx, binary, phase)
		if wireFixture != "" {
			command = exec.CommandContext(ctx, binary, "-test.run=^TestPhotoRecoverySDKCommandProcess$", "--", phase)
			command.Env = append(command.Env, "P4U_PHOTO_RECOVERY_SDK_CLI_FIXTURE="+wireFixture)
		}
		for _, key := range []string{"PATH", "HOME", "TMPDIR"} {
			if value, ok := os.LookupEnv(key); ok {
				command.Env = append(command.Env, key+"="+value)
			}
		}
		command.Env = append(command.Env, "AWS_CONFIG_FILE="+filepath.Join(directory, "no-aws-config"), "AWS_SHARED_CREDENTIALS_FILE="+filepath.Join(directory, "no-credentials"), "AWS_EC2_METADATA_DISABLED=true", "AWS_ACCESS_KEY_ID=synthetic-only", "AWS_SECRET_ACCESS_KEY=synthetic-only", "AWS_ENDPOINT_URL_STS=http://127.0.0.1:0", "AWS_ENDPOINT_URL_S3=http://127.0.0.1:0")
		keys := make([]string, 0, len(values))
		for key := range values {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			command.Env = append(command.Env, "MEDIA_PHOTO_RESTORE_"+key+"="+values[key])
		}
		var out, diag bytes.Buffer
		command.Stdout = &out
		command.Stderr = &diag
		err := command.Run()
		code := 0
		if err != nil {
			if exit, ok := err.(*exec.ExitError); ok {
				code = exit.ExitCode()
			} else {
				t.Fatal("execute photo operator", err)
			}
		}
		if code != want {
			if wireFixture != "" {
				state, _ := photorecoveryfixture.Load(wireFixture)
				t.Log("Last synthetic SDK error:", state.LastError)
			}
			t.Fatalf("%s returned %d want %d: %s", phase, code, want, diag.String())
		}
		if want != 3 {
			if out.Len() != 0 {
				t.Fatal("blocked command emitted success")
			}
			return photoCommandResult{}
		}
		var value photoCommandResult
		if json.Unmarshal(out.Bytes(), &value) != nil || diag.Len() != 0 {
			t.Fatal("photo command did not emit one aggregate result")
		}
		return value
	}
	prepared := run("prepare-photo-recovery", 3)
	if prepared.Status != "PENDING_PROTECTED" || prepared.Checkpoint == nil {
		t.Fatal("real operator did not protect exact pending receipt")
	}
	repeated := run("prepare-photo-recovery", 3)
	if repeated.Checkpoint == nil || *repeated.Checkpoint != *prepared.Checkpoint {
		t.Fatal("real operator preparation retry changed checkpoint")
	}
	values["RECOVERY_PENDING_CHECKPOINT_SHA256"] = prepared.Checkpoint.SHA256
	values["RECOVERY_SIGNING_SEED_FILE"] = ""
	described := run("describe-photo-recovery", 3)
	if described.Status != "FENCE_SCOPE_WRITTEN" {
		t.Fatal("real operator did not export exact fence scope")
	}
	var scope mediawriterfence.PhotoScope
	body, err := os.ReadFile(values["PROVIDER_FENCE_SCOPE_FILE"])
	if err != nil || json.Unmarshal(body, &scope) != nil || !scope.Valid() || scope.PendingCheckpointSHA256 != prepared.Checkpoint.SHA256 || scope.ReservationSHA256 != request.ReservationSHA256 || scope.OriginalPendingSHA256 != request.PriorPendingSHA256 {
		t.Fatal("real operator scope lost current owner/journal binding", err)
	}
	if info, err := os.Stat(values["PROVIDER_FENCE_SCOPE_FILE"]); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("operator fence scope is not private", err)
	}
	values["PHOTO_RECOVERY_ENABLED"] = "false"
	run("erase-photo-recovery", 2)
	t.Log("Executed real photo prepare/retry/describe commands with exact restored owner authority; provider execution stayed disabled")
	qualifyApprovedPhotoRecoverySDKCommands(t, ctx, db, directory, &binary, &wireFixture, values, pin, request, *prepared.Checkpoint, run)
	return func(nextPin mediaerasurejournal.RestorePin, nextJournal, nextStore, ownerLogin, ownerPassword string) {
		t.Helper()
		values["PHOTO_RECOVERY_ENABLED"] = "true"
		values["JOURNAL_DIR"], values["CHECKPOINT_DIR"] = copyPhotoRecoveryFixture(t, nextJournal), copyPhotoRecoveryFixture(t, nextStore)
		values["RECOVERY_SIGNING_SEED_FILE"] = filepath.Join(directory, "signer")
		values["DATABASE_LOGIN_ROLE"] = ownerLogin
		ownerDSN := dsn
		ownerDSN.User = url.UserPassword(ownerLogin, ownerPassword)
		values["DATABASE_URL_FILE"] = filepath.Join(directory, "database-owner")
		if err := os.WriteFile(values["DATABASE_URL_FILE"], []byte(ownerDSN.String()+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(nextPin)
		if err != nil || os.WriteFile(values["PIN_FILE"], body, 0600) != nil {
			t.Fatal("independent successor pin unavailable", err)
		}
		if result := run("adopt-photo-recovery", 3); result.Status != "ADOPTED" {
			t.Fatal("real operator did not adopt reconciled photo completion")
		}
		if result := run("adopt-photo-recovery", 3); result.Status != "ADOPTED" {
			t.Fatal("real operator did not recover its adoption acknowledgement")
		}
		key, err := mediaerasurejournal.OpenDeliveryPhotoDirectory(ctx, values["JOURNAL_DIR"], nextPin.JournalID, material.key)
		if err != nil {
			t.Fatal(err)
		}
		defer key.Close()
		store, err := mediaerasurejournal.OpenCheckpointStore(ctx, values["CHECKPOINT_DIR"], nextPin.JournalID, nextPin.JournalSHA256, public)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		if _, err := store.PinnedLatest(ctx, nextPin); err != nil {
			t.Fatal("real operator adoption left the ordinary journal fence closed", err)
		}
		t.Log("Executed real photo completion adoption and exact retry using a separate restricted owner login; no provider call was made")
	}
}
