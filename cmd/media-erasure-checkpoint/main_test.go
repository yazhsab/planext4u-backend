//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

const testJournalID = "45f236ce-470e-47ac-ac52-70ed9cb60058"

type fixture struct {
	env                   map[string]string
	journalKey, req, seed []byte
}

func fixtureDirectory(t *testing.T) string {
	t.Helper()
	path := t.TempDir()
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func checkpointFixture(t *testing.T) fixture {
	t.Helper()
	secretDir := fixtureDirectory(t)
	socketDir, err := os.MkdirTemp("/tmp", "p4u-cmd-checkpoint-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	f := fixture{
		env: map[string]string{
			"JOURNAL_ID": testJournalID, "JOURNAL_DESCRIPTOR_SHA256": strings.Repeat("d", 64),
			"JOURNAL_DIR": fixtureDirectory(t), "STORE_DIR": fixtureDirectory(t),
			"JOURNAL_KEY_FILE": filepath.Join(secretDir, "journal"), "REQUEST_KEY_FILE": filepath.Join(secretDir, "request"),
			"SIGNING_SEED_FILE": filepath.Join(secretDir, "seed"), "SOCKET": filepath.Join(socketDir, "s"),
			"MAX_FILES": "64",
		},
		journalKey: bytes.Repeat([]byte{1}, 32), req: bytes.Repeat([]byte{2}, 32), seed: bytes.Repeat([]byte{3}, 32),
	}
	for field, key := range map[string][]byte{
		"JOURNAL_KEY_FILE": f.journalKey, "REQUEST_KEY_FILE": f.req, "SIGNING_SEED_FILE": f.seed,
	} {
		if err := os.WriteFile(f.env[field], key, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f fixture) lookup(key string) string { return f.env[strings.TrimPrefix(key, envPrefix)] }

func invoke(t *testing.T, f fixture, args ...string) int {
	t.Helper()
	var output, diagnostic bytes.Buffer
	code := run(t.Context(), args, f.lookup, &output, &diagnostic)
	all := output.String() + diagnostic.String()
	for _, protected := range []string{f.env["JOURNAL_DIR"], f.env["STORE_DIR"], f.env["SOCKET"], f.env["JOURNAL_ID"]} {
		if protected != "" && strings.Contains(all, protected) {
			t.Fatal("command output exposed private configuration")
		}
	}
	return code
}

func TestCommandRequiresExplicitProvisionAndSeparatePrivateKeys(t *testing.T) {
	f := checkpointFixture(t)
	if invoke(t, f) != 2 || invoke(t, f, "--help") != 0 || invoke(t, f, "provision", "extra") != 2 {
		t.Fatal("command inferred a mutating action")
	}
	for label, modify := range map[string]func(*testing.T, fixture){
		"same roots": func(_ *testing.T, f fixture) { f.env["STORE_DIR"] = f.env["JOURNAL_DIR"] },
		"nested roots": func(t *testing.T, f fixture) {
			path := filepath.Join(f.env["JOURNAL_DIR"], "nested")
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			f.env["STORE_DIR"] = path
		},
		"aliased key": func(_ *testing.T, f fixture) { f.env["REQUEST_KEY_FILE"] = f.env["JOURNAL_KEY_FILE"] },
		"same key bytes": func(t *testing.T, f fixture) {
			if err := os.WriteFile(f.env["REQUEST_KEY_FILE"], f.journalKey, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"trailing newline": func(t *testing.T, f fixture) {
			if err := os.WriteFile(f.env["SIGNING_SEED_FILE"], append(bytes.Clone(f.seed), '\n'), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"group readable": func(t *testing.T, f fixture) {
			if err := os.Chmod(f.env["JOURNAL_KEY_FILE"], 0o640); err != nil {
				t.Fatal(err)
			}
		},
		"symlink secret": func(t *testing.T, f fixture) {
			link := filepath.Join(filepath.Dir(f.env["REQUEST_KEY_FILE"]), "link")
			if err := os.Symlink(f.env["REQUEST_KEY_FILE"], link); err != nil {
				t.Fatal(err)
			}
			f.env["REQUEST_KEY_FILE"] = link
		},
	} {
		t.Run(label, func(t *testing.T) {
			f := checkpointFixture(t)
			modify(t, f)
			if invoke(t, f, "provision") != 2 {
				t.Fatal("invalid config permitted explicit provision")
			}
			if _, err := os.Lstat(filepath.Join(f.env["JOURNAL_DIR"], "journal.identity")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("invalid config changed the journal")
			}
			if _, err := os.Lstat(filepath.Join(f.env["STORE_DIR"], "checkpoint.latest")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("invalid config changed protected history")
			}
		})
	}
	if err := requireEmpty(f.env["JOURNAL_DIR"]); err != nil {
		t.Fatal("default command changed journal")
	}
	if err := requireEmpty(f.env["STORE_DIR"]); err != nil {
		t.Fatal("default command changed protected history")
	}
}

func TestProvisionRetryAndMissingHeadFailClosed(t *testing.T) {
	f := checkpointFixture(t)
	if invoke(t, f, "serve") != 1 {
		t.Fatal("serve implicitly provisioned the missing journal")
	}
	if invoke(t, f, "provision") != 0 {
		t.Fatal("explicit provisioning failed")
	}
	headPath := filepath.Join(f.env["STORE_DIR"], "checkpoint.latest")
	first, err := os.ReadFile(headPath)
	if err != nil {
		t.Fatal(err)
	}
	if invoke(t, f, "provision") != 0 {
		t.Fatal("exact provision retry failed")
	}
	retried, err := os.ReadFile(headPath)
	if err != nil || !bytes.Equal(first, retried) {
		t.Fatalf("provision retry changed protected history: %v", err)
	}
	if _, err := os.Lstat(f.env["SOCKET"]); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("provision created a socket")
	}

	previous := f.env["JOURNAL_DIR"]
	f.env["JOURNAL_DIR"] = fixtureDirectory(t)
	if invoke(t, f, "provision") != 1 || requireEmpty(f.env["JOURNAL_DIR"]) != nil {
		t.Fatal("fallback empty journal was initialized beside a used store")
	}
	f.env["JOURNAL_DIR"] = previous
	if err := os.Remove(headPath); err != nil {
		t.Fatal(err)
	}
	if invoke(t, f, "provision") != 1 || invoke(t, f, "serve") != 1 {
		t.Fatal("missing head reset or served prior protected history")
	}
	if _, err := os.Lstat(headPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("protected head was re-created")
	}
}

func TestServeProtectsReceiptOnConfiguredSocket(t *testing.T) {
	f := checkpointFixture(t)
	f.env["SOCKET_MODE"] = "0660"
	if invoke(t, f, "provision") != 0 {
		t.Fatal("explicit provisioning failed")
	}
	path := f.env["SOCKET"]
	if err := os.WriteFile(path, []byte("keep existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	if invoke(t, f, "serve") != 1 {
		t.Fatal("serve replaced existing socket path")
	}
	existing, err := os.ReadFile(path)
	if err != nil || string(existing) != "keep existing" {
		t.Fatalf("existing socket path changed: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	result := make(chan int, 1)
	var output, diagnostic bytes.Buffer
	go func() { result <- run(ctx, []string{"serve"}, f.lookup, &output, &diagnostic) }()
	select {
	case code := <-result:
		t.Fatalf("authority exited early: %d", code)
	case <-waitSocket(t, path, 0o660):
	case <-time.After(5 * time.Second):
		t.Fatal("authority did not bind its private socket")
	}

	if code := invoke(t, f, "serve"); code != 1 {
		t.Fatal("a second authority replaced an active socket")
	}
	p := commandPending()
	journal, err := mediaerasurejournal.OpenDirectory(t.Context(), f.env["JOURNAL_DIR"], testJournalID, f.journalKey)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	receipt, err := journal.AppendPending(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	public := ed25519.NewKeyFromSeed(f.seed).Public().(ed25519.PublicKey)
	client, err := mediaerasurejournal.NewProtectionClient(path, f.req, public)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	descriptor := f.env["JOURNAL_DESCRIPTOR_SHA256"]
	if err := client.ProtectReceipt(t.Context(), testJournalID, descriptor, p.Lookup(), receipt.SHA256, ""); err != nil {
		t.Fatal(err)
	}
	store, err := mediaerasurejournal.OpenCheckpointStore(t.Context(), f.env["STORE_DIR"], testJournalID, descriptor, public)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	head, ref, err := store.Latest(t.Context())
	if err != nil || ref.Generation != 2 || head.Checkpoint.PendingCount != 1 {
		t.Fatalf("configured socket did not advance protected authority: %v", err)
	}
	stop()
	select {
	case code := <-result:
		if code != 0 || diagnostic.Len() != 0 || output.String() != "checkpoint authority listening\n" {
			t.Fatalf("graceful authority shutdown failed: %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("authority did not shut down")
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("authority did not remove its closed socket")
	}
}

func waitSocket(t *testing.T, path string, mode os.FileMode) <-chan struct{} {
	t.Helper()
	ready := make(chan struct{})
	go func() {
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			info, err := os.Lstat(path)
			if err == nil && info.Mode()&os.ModeSocket != 0 && info.Mode().Perm() == mode {
				close(ready)
				return
			}
			select {
			case <-t.Context().Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return ready
}

func TestSocketCleanupKeepsReplacement(t *testing.T) {
	f := checkpointFixture(t)
	path := f.env["SOCKET"]
	_, cleanup, err := listenPrivate(path, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	cleanup()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "replacement" {
		t.Fatalf("cleanup removed a replacement: %v", err)
	}
}

func commandPending() mediaerasurejournal.Pending {
	now := time.Date(2026, 3, 12, 10, 30, 0, 0, time.UTC)
	change := "change-" + strings.Repeat("a", 64)
	return mediaerasurejournal.Pending{
		Anchor: mediaerasurejournal.Anchor{
			Scope: mediaerasurejournal.Scope{
				TenantID: "26507830-d34f-4a0c-91f3-2ccbd25c377d", Country: "IN",
				SubjectID: "e73b8e84-429c-41e2-9ffd-4d71e6ddd93c", AssetID: "b8fe5c26-0137-407c-a9b5-dfe13142389f",
				NamespaceID: "e7ae58d9-cb5d-4397-95f4-a53d922ae62e",
			},
			Cohort: mediaerasurejournal.CohortUnusedDeliverySignature, ResourceID: "cc067921-04ca-4918-a7ac-5e74d62d98cf",
			OriginalChangeID: change, RetainedRevision: 3, TombstoneRevision: 4, NamespaceSHA256: strings.Repeat("b", 64),
			ProviderVersionID: "synthetic-version", ProviderSHA256: strings.Repeat("c", 64),
			LastRetainedAt: now.Add(-48 * time.Hour), UploadExpiresAt: now.Add(-72 * time.Hour),
		},
		ApprovalChangeID: change, PolicyRevision: 1, EvidenceID: "47ae4168-2e4e-4c00-a148-6017c16a757c",
		CatalogSHA256: strings.Repeat("d", 64), AuthorizedAt: now, CutoffAt: now.Add(-24 * time.Hour),
	}
}
