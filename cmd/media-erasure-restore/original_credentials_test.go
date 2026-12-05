//go:build linux || darwin

package main

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

func TestOriginalRecoveryRejectsCheckpointSigningMaterialAsBarrierSeal(t *testing.T) {
	f := fixtureSource(t, true)
	syntheticSeed := bytes.Repeat([]byte{7}, ed25519.SeedSize)
	syntheticPrivate := ed25519.NewKeyFromSeed(syntheticSeed)
	root := filepath.Dir(f.config.pinFile)
	for _, tc := range []struct {
		name  string
		bytes []byte
	}{
		{"copied signing seed", syntheticSeed},
		{"copied private key", syntheticPrivate},
		{"copied seed with HMAC suffix", append(bytes.Clone(syntheticSeed), bytes.Repeat([]byte{4}, 24)...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(root, tc.name)
			if err := os.WriteFile(path, tc.bytes, 0o600); err != nil {
				t.Fatal(err)
			}
			if secret, err := readSeal(path, f.config); !errors.Is(err, errRestoreBlocked) || len(secret) != 0 {
				t.Fatalf("checkpoint signing authority entered provider process through barrier seal: %v", err)
			}
		})
	}
	path := filepath.Join(root, "independent-barrier-seal")
	independent := bytes.Repeat([]byte{5}, 64)
	if err := os.WriteFile(path, independent, 0o600); err != nil {
		t.Fatal(err)
	}
	if secret, err := readSeal(path, f.config); err != nil || !bytes.Equal(secret, independent) {
		t.Fatalf("independently provisioned seal was rejected: %v", err)
	}
}

func TestOriginalRecoveryRejectsJournalProvisionedWithCheckpointSeed(t *testing.T) {
	f := fixtureSource(t, true)
	config := f.config
	root := filepath.Dir(config.pinFile)
	config.journalDir = filepath.Join(root, "copied-seed-journal")
	config.journalKeyFile = filepath.Join(root, "copied-seed-journal-key")
	syntheticSeed := bytes.Repeat([]byte{7}, ed25519.SeedSize)
	if err := os.Mkdir(config.journalDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.journalKeyFile, syntheticSeed, 0o600); err != nil {
		t.Fatal(err)
	}
	// The mount authenticates successfully with this key. Refusal must come
	// from trust separation and cannot be a side effect of unreadable bytes.
	if err := mediaerasurejournal.ProvisionDirectory(t.Context(), config.journalDir, f.pin.JournalID, syntheticSeed); err != nil {
		t.Fatal(err)
	}
	reopened, err := mediaerasurejournal.OpenDirectory(t.Context(), config.journalDir, f.pin.JournalID, syntheticSeed)
	if err != nil {
		t.Fatal(err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	source, err := openPinnedSource(t.Context(), config)
	if source != nil {
		source.close()
	}
	if !errors.Is(err, errRestoreBlocked) || source != nil {
		t.Fatalf("copied checkpoint seed was accepted as journal decryption material: %v", err)
	}
}

func TestOriginalRecoveryFenceVerifierMustHaveIndependentKeyMaterial(t *testing.T) {
	f := fixtureSource(t, true)
	root, err := filepath.EvalSymlinks(filepath.Dir(f.config.pinFile))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "fence-public")
	op := originalRecoveryOperation{source: f.source}
	seal := bytes.Repeat([]byte{5}, 32)
	for _, bad := range [][]byte{
		f.source.verifier, bytes.Repeat([]byte{7}, ed25519.SeedSize), bytes.Repeat([]byte{9}, 32), seal,
		ed25519.NewKeyFromSeed(seal).Public().(ed25519.PublicKey),
		ed25519.NewKeyFromSeed(bytes.Repeat([]byte{9}, 32)).Public().(ed25519.PublicKey),
		ed25519.NewKeyFromSeed(f.source.verifier).Public().(ed25519.PublicKey),
	} {
		if err := os.WriteFile(path, bad, 0o600); err != nil {
			t.Fatal(err)
		}
		if key, err := op.readFenceKey(path, seal); !errors.Is(err, errRestoreBlocked) || key != nil {
			t.Fatalf("reused trust material was accepted as provider fence authority: %v", err)
		}
	}
	independent := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{17}, ed25519.SeedSize)).Public().(ed25519.PublicKey)
	if err := os.WriteFile(path, independent, 0o600); err != nil {
		t.Fatal(err)
	}
	if key, err := op.readFenceKey(path, seal); err != nil || !bytes.Equal(key, independent) {
		t.Fatalf("independently pinned writer-fence authority was rejected: %v", err)
	}
}

func TestOriginalRecoveryDescribeDoesNotAcceptSigningOrSealSecrets(t *testing.T) {
	f := fixtureSource(t, true)
	root := filepath.Dir(f.config.pinFile)
	databaseName := "p4u_media_restore_credentials_test"
	databaseFile := filepath.Join(root, "database-url")
	if err := os.WriteFile(databaseFile, []byte("postgres://synthetic_recovery@127.0.0.1/"+databaseName), 0o600); err != nil {
		t.Fatal(err)
	}
	values := map[string]string{
		"PIN_FILE": f.config.pinFile, "JOURNAL_DIR": f.config.journalDir, "CHECKPOINT_DIR": f.config.storeDir,
		"JOURNAL_KEY_FILE": f.config.journalKeyFile, "CHECKPOINT_PUBLIC_KEY_FILE": f.config.verifierFile,
		"DATABASE_URL_FILE": databaseFile, "DATABASE_NAME": databaseName, "RECOVERY_DATABASE_LOGIN_ROLE": "synthetic_recovery",
		"RECOVERY_ASSET_ID": fixturePending().Anchor.Scope.AssetID, "RECOVERY_LEASE_ID": "24337395-70b5-4ea8-aa58-f22df37405c1",
		"RECOVERY_CHANGE_ID": "change-" + strings.Repeat("3", 64), "RECOVERY_INVENTORY_SHA256": strings.Repeat("4", 64),
		"RECOVERY_DRAIN_SECONDS": "90", "RECOVERY_PENDING_CHECKPOINT_SHA256": strings.Repeat("5", 64),
		"PROVIDER_FENCE_SCOPE_FILE": filepath.Join(root, "fence-scope"),
	}
	value := func(name string) string { return values[name] }
	if _, err := loadOriginalRecoveryConfig("describe-original", value); err != nil {
		t.Fatalf("scope description unexpectedly required a signing or barrier secret: %v", err)
	}
	secret := filepath.Join(root, "unused-secret")
	if err := os.WriteFile(secret, bytes.Repeat([]byte{5}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{"PROVIDER_BARRIER_SEAL_FILE", "RECOVERY_SIGNING_SEED_FILE"} {
		values[input] = secret
		if _, err := loadOriginalRecoveryConfig("describe-original", value); !errors.Is(err, errRestoreBlocked) {
			t.Fatalf("description accepted privileged credential %s: %v", input, err)
		}
		delete(values, input)
	}
}
