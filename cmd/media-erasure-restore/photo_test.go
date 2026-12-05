//go:build linux || darwin

package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

type photoSourceFixture struct {
	config  restoreConfig
	pin     restorePin
	binding media.DeliveryPhotoStorageBinding
	env     map[string]string
}

func TestTerminalPhotoInspectionRequiresSeparateOptIn(t *testing.T) {
	for _, phase := range []string{"describe-terminal-photo", "inspect-terminal-photo"} {
		var output, diagnostic bytes.Buffer
		env := func(key string) string {
			if key == photoRestorePrefix+"PHOTO_RECOVERY_ENABLED" {
				return "true"
			}
			return ""
		}
		if code := run(t.Context(), []string{phase}, env, &output, &diagnostic, nil); code != 2 ||
			output.Len() != 0 || !strings.Contains(diagnostic.String(), "terminal photo inspection is disabled") {
			t.Fatal("terminal photo inspection enabled without its own opt-in", phase, code)
		}
	}
}

func TestTerminalPhotoExecutionRequiresSeparateOptIn(t *testing.T) {
	for _, phase := range []string{"reserve-terminal-photo-erasure", "erase-terminal-photo"} {
		var output, diagnostic bytes.Buffer
		env := func(key string) string {
			switch key {
			case photoRestorePrefix + "TERMINAL_INSPECTION_ENABLED",
				photoRestorePrefix + "TERMINAL_REFERENCE_PROOF_ENABLED",
				photoRestorePrefix + "TERMINAL_ERASURE_PLAN_ENABLED":
				return "true"
			default:
				return ""
			}
		}
		if code := run(t.Context(), []string{phase}, env, &output, &diagnostic, nil); code != 2 ||
			output.Len() != 0 || !strings.Contains(diagnostic.String(), "terminal photo erasure execution is disabled") {
			t.Fatal("terminal photo execution enabled through an inspection or planning flag", phase, code)
		}
	}
}

func TestLegacyTerminalPhotoPlanningRequiresSeparateOptIn(t *testing.T) {
	var output, diagnostic bytes.Buffer
	env := func(key string) string {
		if key == photoRestorePrefix+"LEGACY_PHOTO_PROVENANCE_ENABLED" {
			return "true"
		}
		return ""
	}
	if code := run(t.Context(), []string{"plan-legacy-terminal-photo-erasure"}, env, &output, &diagnostic, nil); code != 2 ||
		output.Len() != 0 || !strings.Contains(diagnostic.String(), "legacy terminal photo erasure planning is disabled") {
		t.Fatal("legacy erasure planning enabled through provenance flag", code)
	}
}

func TestTerminalPhotoVerificationRequiresSeparateOptIn(t *testing.T) {
	var output, diagnostic bytes.Buffer
	env := func(key string) string {
		switch key {
		case photoRestorePrefix + "TERMINAL_INSPECTION_ENABLED",
			photoRestorePrefix + "TERMINAL_ERASURE_EXECUTION_ENABLED":
			return "true"
		default:
			return ""
		}
	}
	if code := run(t.Context(), []string{"verify-terminal-photo-erasure"}, env, &output, &diagnostic, nil); code != 2 ||
		output.Len() != 0 || !strings.Contains(diagnostic.String(), "terminal photo erasure verification is disabled") {
		t.Fatal("terminal photo verification enabled through the execution flag", code)
	}
}

func (f photoSourceFixture) getenv(name string) string {
	return f.env[strings.TrimPrefix(name, photoRestorePrefix)]
}
func photoFixtureSource(t *testing.T, empty, verified bool, scope ...string) photoSourceFixture {
	t.Helper()
	root := t.TempDir()
	c := restoreConfig{journalDir: filepath.Join(root, "journal"), storeDir: filepath.Join(root, "checkpoint"), pinFile: filepath.Join(root, "pin"), journalKeyFile: filepath.Join(root, "journal-key"), verifierFile: filepath.Join(root, "public"), databaseURLFile: filepath.Join(root, "dsn"), maxFiles: 128}
	for _, p := range []string{c.journalDir, c.storeDir} {
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	key := bytes.Repeat([]byte{9}, 32)
	signer := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32))
	public := signer.Public().(ed25519.PublicKey)
	for p, data := range map[string][]byte{c.journalKeyFile: key, c.verifierFile: public, c.databaseURLFile: []byte("not-a-live-database"), filepath.Join(root, "seal"): bytes.Repeat([]byte{4}, 32)} {
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := mediaerasurejournal.ProvisionDeliveryPhotoDirectory(t.Context(), c.journalDir, journalIDFixture, key); err != nil {
		t.Fatal(err)
	}
	journal, err := mediaerasurejournal.OpenDeliveryPhotoDirectory(t.Context(), c.journalDir, journalIDFixture, key)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	p := fixturePending()
	if len(scope) == 2 {
		p.Anchor.Scope.TenantID = scope[0]
		p.Anchor.Scope.NamespaceID = scope[1]
	}
	p.Anchor.Cohort = mediaerasurejournal.CohortUnusedDeliveryPhoto
	p.Anchor.PhotoBundle = mediaerasurejournal.PhotoBundleAnchor{OrderID: "09ae4168-2e4e-4c00-a148-6017c16a757c", CustomerID: "08ae4168-2e4e-4c00-a148-6017c16a757c", UsedPhotoID: "07ae4168-2e4e-4c00-a148-6017c16a757c", ProcessingVersion: media.PrivateProcessingVersion, DerivedVersionID: "derived-version", DerivedSHA256: strings.Repeat("e", 64)}
	b := media.DeliveryPhotoStorageBinding{TenantID: uuid.MustParse(p.Anchor.Scope.TenantID), GenerationID: uuid.MustParse(p.Anchor.Scope.NamespaceID), Country: "IN", Partition: "aws", AccountID: "123456789012", Region: "ap-south-1", OriginalBucket: "p4u-photo-restore-original", ProcessedBucket: "p4u-photo-restore-processed", KeyPrefix: "tenants/" + p.Anchor.Scope.TenantID + "/owners/", UploadRoleARN: "arn:aws:iam::123456789012:role/photo-upload", ProcessorRoleARN: "arn:aws:iam::123456789012:role/photo-process", ErasureRoleARN: "arn:aws:iam::123456789012:role/photo-erase"}
	sum, err := b.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	p.Anchor.NamespaceSHA256 = sum
	descriptor := strings.Repeat("d", 64)
	if err := mediaerasurejournal.ProvisionCheckpointStore(t.Context(), c.storeDir, descriptor, journal, c.maxFiles, signer); err != nil {
		t.Fatal(err)
	}
	store, err := mediaerasurejournal.OpenCheckpointStore(t.Context(), c.storeDir, journalIDFixture, descriptor, public)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if !empty {
		status := appendStatus(t, journal, p, verified)
		authority, err := mediaerasurejournal.NewProtectionAuthority(journal, store, c.maxFiles, signer)
		if err != nil {
			t.Fatal(err)
		}
		verifiedSHA := ""
		if status.Verified != nil {
			verifiedSHA = status.Verified.SHA256
		}
		if err := authority.ProtectReceipt(t.Context(), journalIDFixture, descriptor, p.Lookup(), status.Pending.SHA256, verifiedSHA); err != nil {
			t.Fatal(err)
		}
	}
	_, ref, err := store.Latest(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	pin := restorePin{RestoreID: restoreIDFixture, JournalID: journalIDFixture, JournalSHA256: descriptor, Scope: mediaerasurejournal.RestoreScope{TenantID: p.Anchor.Scope.TenantID, Country: "IN", NamespaceID: p.Anchor.Scope.NamespaceID, NamespaceSHA256: sum}, Checkpoint: ref}
	writeFixturePin(t, c.pinFile, pin)
	env := map[string]string{"PIN_FILE": c.pinFile, "JOURNAL_DIR": c.journalDir, "CHECKPOINT_DIR": c.storeDir, "JOURNAL_KEY_FILE": c.journalKeyFile, "CHECKPOINT_PUBLIC_KEY_FILE": c.verifierFile, "DATABASE_URL_FILE": c.databaseURLFile, "DATABASE_NAME": "photo_restore_fixture", "DATABASE_LOGIN_ROLE": "photo_restore_login", "AWS_PARTITION": b.Partition, "AWS_ACCOUNT_ID": b.AccountID, "AWS_REGION": b.Region, "ORIGINAL_BUCKET": b.OriginalBucket, "PROCESSED_BUCKET": b.ProcessedBucket, "UPLOAD_ROLE_ARN": b.UploadRoleARN, "PROCESSOR_ROLE_ARN": b.ProcessorRoleARN, "ERASURE_ROLE_ARN": b.ErasureRoleARN, "READ_ROLE_ARN": "arn:aws:iam::123456789012:role/photo-restore-reader", "BARRIER_SEAL_FILE": filepath.Join(root, "seal")}
	return photoSourceFixture{c, pin, b, env}
}

func TestPhotoRestorePreviewIsPrivateAndRejectsSignatureJournals(t *testing.T) {
	for _, test := range []struct {
		name            string
		empty, verified bool
		assets, pending int
	}{{"empty", true, false, 0, 0}, {"pending", false, false, 1, 1}, {"verified", false, true, 1, 0}} {
		t.Run(test.name, func(t *testing.T) {
			f := photoFixtureSource(t, test.empty, test.verified)
			var out, diag bytes.Buffer
			if code := runPhotoRestore(t.Context(), "preview-photo", f.getenv, &out, &diag, photoRestoreDependencies{}); code != 0 || diag.Len() != 0 {
				t.Fatal("photo preview failed", code, diag.String())
			}
			var result media.BoundPhotoRestoreResult
			if json.Unmarshal(out.Bytes(), &result) != nil || result.Status != "PREVIEW" || result.Assets != test.assets || result.Pending != test.pending {
				t.Fatal("wrong aggregate preview")
			}
			for _, private := range []string{f.pin.Scope.TenantID, f.pin.Scope.NamespaceID, f.pin.Checkpoint.SHA256, f.config.pinFile, "derived-version", "synthetic-version"} {
				if strings.Contains(out.String()+diag.String(), private) {
					t.Fatal("private locator leaked")
				}
			}
		})
	}
	legacy := fixtureSource(t, true)
	env := map[string]string{"PIN_FILE": legacy.config.pinFile, "JOURNAL_DIR": legacy.config.journalDir, "CHECKPOINT_DIR": legacy.config.storeDir, "JOURNAL_KEY_FILE": legacy.config.journalKeyFile, "CHECKPOINT_PUBLIC_KEY_FILE": legacy.config.verifierFile}
	if code := run(t.Context(), []string{"preview-photo"}, func(k string) string { return env[strings.TrimPrefix(k, photoRestorePrefix)] }, &bytes.Buffer{}, &bytes.Buffer{}, nil); code != 1 {
		t.Fatal("signature checkpoint admitted as empty photo scope")
	}
}

func TestPhotoRestoreActivePinAndVerificationKeyChangesBlock(t *testing.T) {
	for _, which := range []string{"incident", "key", "directory mode"} {
		t.Run(which, func(t *testing.T) {
			f := photoFixtureSource(t, false, true)
			s, err := openPhotoPinnedSource(t.Context(), f.config)
			if err != nil {
				t.Fatal(err)
			}
			defer s.close()
			if _, err := s.plan(t.Context()); err != nil {
				t.Fatal(err)
			}
			switch which {
			case "incident":
				pin := f.pin
				pin.RestoreID = uuid.NewString()
				writeFixturePin(t, f.config.pinFile, pin)
			case "key":
				if err := os.WriteFile(f.config.verifierFile, bytes.Repeat([]byte{8}, 32), 0o600); err != nil {
					t.Fatal(err)
				}
			case "directory mode":
				if err := os.Chmod(f.config.storeDir, 0o750); err != nil {
					t.Fatal(err)
				}
				defer os.Chmod(f.config.storeDir, 0o700)
			}
			if _, err := s.plan(t.Context()); err == nil {
				t.Fatal("changed independent authority admitted")
			}
		})
	}
}

func TestPhotoRestoreRequiresExactTwoBucketBindingAndSeparateReader(t *testing.T) {
	f := photoFixtureSource(t, true, false)
	value := func(k string) string { return f.env[k] }
	if _, _, _, close, err := photoRestoreProviderConfig(value, f.pin, f.config); err != nil {
		t.Fatal(err)
	} else {
		close()
	}
	for _, field := range []string{"ORIGINAL_BUCKET", "PROCESSED_BUCKET", "UPLOAD_ROLE_ARN", "PROCESSOR_ROLE_ARN", "ERASURE_ROLE_ARN", "AWS_ACCOUNT_ID"} {
		t.Run(field, func(t *testing.T) {
			old := f.env[field]
			f.env[field] += "-changed"
			defer func() { f.env[field] = old }()
			if _, _, _, _, err := photoRestoreProviderConfig(value, f.pin, f.config); err == nil {
				t.Fatal("altered provider binding admitted")
			}
		})
	}
	for _, role := range []string{f.binding.UploadRoleARN, f.binding.ProcessorRoleARN, f.binding.ErasureRoleARN, "arn:aws:iam::123456789013:role/reader"} {
		f.env["READ_ROLE_ARN"] = role
		if _, _, _, _, err := photoRestoreProviderConfig(value, f.pin, f.config); err == nil {
			t.Fatal("writer or foreign reader admitted")
		}
	}
}

func TestPhotoRestoreDatabaseURLRequiresExactDedicatedLoginAndTarget(t *testing.T) {
	cfg := restoreConfig{databaseName: "photo_restore_fixture"}
	valid := "postgresql://photo_restore_login@127.0.0.1:5432/photo_restore_fixture?sslmode=disable"
	if _, err := photoRestoreDatabaseConfig([]byte(valid), cfg, "photo_restore_login"); err != nil {
		t.Fatal(err)
	}
	for _, dsn := range []string{strings.Replace(valid, "photo_restore_fixture", "other", 1), strings.Replace(valid, "photo_restore_login", "planext4u_media_owner", 1), valid + "&role=planext4u_media_owner", valid + "&options=-c%20role%3Dplanext4u_media_owner", valid + "&dbname=other", valid + "&user=other"} {
		if _, err := photoRestoreDatabaseConfig([]byte(dsn), cfg, "photo_restore_login"); err == nil {
			t.Fatal("ambiguous database authority accepted")
		}
	}
}
