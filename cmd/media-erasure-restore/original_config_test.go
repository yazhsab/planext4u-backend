//go:build linux || darwin

package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOriginalRecoveryStorageRequiresOptInAndSeparateCredentials(t *testing.T) {
	f := fixtureSource(t, true)
	root := filepath.Dir(f.config.pinFile)
	privateFile := func(name, value string) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	const dsn = "postgresql://p4u_restore_operator@127.0.0.1/p4u_media_restore_disposable?sslmode=disable"
	values := map[string]string{
		"PIN_FILE": f.config.pinFile, "JOURNAL_DIR": f.config.journalDir, "CHECKPOINT_DIR": f.config.storeDir,
		"JOURNAL_KEY_FILE": f.config.journalKeyFile, "CHECKPOINT_PUBLIC_KEY_FILE": f.config.verifierFile,
		"DATABASE_NAME": "p4u_media_restore_disposable", "DATABASE_URL_FILE": privateFile("database", dsn),
		"RECOVERY_ASSET_ID": fixturePending().Anchor.Scope.AssetID, "RECOVERY_LEASE_ID": f.pin.RestoreID,
		"RECOVERY_DATABASE_LOGIN_ROLE": "p4u_restore_operator", "RECOVERY_CHANGE_ID": "change-" + strings.Repeat("c", 64),
		"RECOVERY_INVENTORY_SHA256": strings.Repeat("d", 64), "RECOVERY_DRAIN_SECONDS": "60",
		"RECOVERY_PENDING_CHECKPOINT_SHA256": strings.Repeat("e", 64),
	}
	value := func(name string) string { return values[name] }
	var out, diagnostics bytes.Buffer
	if code := runOriginalRecovery(t.Context(), "erase-original", value, &out, &diagnostics); code != 2 || out.Len() != 0 ||
		!strings.Contains(diagnostics.String(), "disabled") {
		t.Fatal("retained-original execution was enabled by default")
	}
	values["PROVIDER_BARRIER_SEAL_FILE"] = privateFile("barrier-seal", strings.Repeat("b", 32))
	values["PROVIDER_FENCE_FILE"] = privateFile("writer-fence", "{}")
	values["PROVIDER_FENCE_PUBLIC_KEY_FILE"] = privateFile("fence-public", strings.Repeat("f", 32))
	if _, err := loadOriginalRecoveryConfig("erase-original", value); err != nil {
		t.Fatalf("storage phase rejected its separate private inputs: %v", err)
	}
	values["RECOVERY_SIGNING_SEED_FILE"] = privateFile("signer-seed", strings.Repeat("s", 32))
	if _, err := loadOriginalRecoveryConfig("erase-original", value); !errors.Is(err, errRestoreBlocked) {
		t.Fatal("storage phase accepted a checkpoint signing credential")
	}
}

func TestOriginalRecoveryDatabaseConfigRejectsAuthorityOverrides(t *testing.T) {
	const allowed = "postgresql://p4u_restore_operator@127.0.0.1/p4u_media_restore_disposable?sslmode=disable"
	config := originalRecoveryConfig{
		source: restoreConfig{databaseName: "p4u_media_restore_disposable"},
		login:  "p4u_restore_operator",
	}
	for _, dsn := range []string{
		allowed,
		"postgresql://p4u_restore_operator@/p4u_media_restore_disposable?host=%2Fprivate%2Ftmp%2Ffixture&sslmode=disable",
	} {
		if _, err := originalRecoveryDatabaseConfig(dsn, config); err != nil {
			t.Fatalf("valid staged database was rejected: %v", err)
		}
	}
	for _, dsn := range []string{
		allowed + "&role=postgres",
		allowed + "&options=-c%20role%3Dpostgres",
		allowed + "&session_authorization=postgres",
		allowed + "&host=127.0.0.1,example.invalid",
		allowed + "&host=127.0.0.1&host=127.0.0.1",
		strings.Replace(allowed, "127.0.0.1", "example.invalid", 1),
		strings.Replace(allowed, "/p4u_media_restore_disposable", "/planext4u", 1),
		strings.Replace(allowed, "p4u_restore_operator", "postgres", 1),
	} {
		if _, err := originalRecoveryDatabaseConfig(dsn, config); !errors.Is(err, errRestoreBlocked) {
			t.Fatal("database config accepted a different endpoint or authority")
		}
	}
}
