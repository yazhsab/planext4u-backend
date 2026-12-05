//go:build linux || darwin

package mediaerasurejournal

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var fixtureJournalDescriptor = strings.Repeat("d", 64)

func fixtureAuthority(t *testing.T, journal *Directory) (*ProtectionAuthority, *CheckpointStore, ed25519.PrivateKey) {
	t.Helper()
	storePath := privateFixtureDirectory(t)
	key := checkpointKey(19)
	if err := ProvisionCheckpointStore(t.Context(), storePath, fixtureJournalDescriptor, journal, fixtureInventoryBound, key); err != nil {
		t.Fatal(err)
	}
	store, err := OpenCheckpointStore(t.Context(), storePath, journal.JournalID(), fixtureJournalDescriptor, key.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	authority, err := NewProtectionAuthority(journal, store, fixtureInventoryBound, key)
	if err != nil {
		t.Fatal(err)
	}
	return authority, store, key
}

func mustLatest(t *testing.T, store *CheckpointStore) (SignedCheckpoint, CheckpointRef) {
	t.Helper()
	head, ref, err := store.Latest(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return head, ref
}

func protectFixture(t *testing.T, authority ReceiptProtector, p PendingReceipt, verified string) {
	t.Helper()
	if err := authority.ProtectReceipt(t.Context(), journalID, fixtureJournalDescriptor, p.Pending.Lookup(), p.SHA256, verified); err != nil {
		t.Fatal(err)
	}
}

func TestProtectionAuthorityDurableExactReceiptAndRestart(t *testing.T) {
	journalPath, journalKey, journal := provisioned(t)
	authority, store, key := fixtureAuthority(t, journal)
	_, initial := mustLatest(t, store)
	p := fixturePending()
	pending := mustPending(t, journal, p)
	foreign := p.Lookup()
	foreign.Scope.Country = "NG"
	for _, test := range []struct {
		descriptor, pending, verified string
		lookup                        Lookup
	}{
		{fixtureJournalDescriptor, pending.SHA256, "", foreign},
		{strings.Repeat("a", 64), pending.SHA256, "", p.Lookup()},
		{fixtureJournalDescriptor, strings.Repeat("a", 64), "", p.Lookup()},
		{fixtureJournalDescriptor, pending.SHA256, strings.Repeat("a", 64), p.Lookup()},
	} {
		if err := authority.ProtectReceipt(t.Context(), journalID, test.descriptor, test.lookup, test.pending, test.verified); !errors.Is(err, ErrConflict) {
			t.Fatalf("wrong exact target was acknowledged: %v", err)
		}
	}
	if _, unchanged := mustLatest(t, store); unchanged != initial {
		t.Fatal("failed requests advanced the independently retained head")
	}

	protectFixture(t, authority, pending, "")
	head, pendingRef := mustLatest(t, store)
	if pendingRef.Generation != 2 || head.Checkpoint.PendingCount != 1 || head.Checkpoint.VerifiedCount != 0 {
		t.Fatal("pending acknowledgement preceded protected head publication")
	}
	older := copyJournal(t, journalPath, journalKey)
	verified := mustVerified(t, journal, pending)
	protectFixture(t, authority, pending, verified.SHA256)
	head, verifiedRef := mustLatest(t, store)
	if verifiedRef.Generation != 3 || head.Checkpoint.VerifiedCount != 1 || head.Checkpoint.PreviousSHA256 != pendingRef.SHA256 {
		t.Fatal("verification acknowledgement preceded protected head publication")
	}

	reopened, err := OpenCheckpointStore(t.Context(), store.path, journalID, fixtureJournalDescriptor, key.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	restarted, err := NewProtectionAuthority(journal, reopened, fixtureInventoryBound, key)
	if err != nil {
		t.Fatal(err)
	}
	protectFixture(t, restarted, pending, verified.SHA256)
	if _, replay := mustLatest(t, reopened); replay != verifiedRef {
		t.Fatal("lost acknowledgement generated a different protected head")
	}

	rollbackAuthority, err := NewProtectionAuthority(older, reopened, fixtureInventoryBound, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := rollbackAuthority.ProtectReceipt(t.Context(), journalID, fixtureJournalDescriptor, p.Lookup(), pending.SHA256, ""); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("older mount was allowed to confirm or issue protection: %v", err)
	}
	if _, unchanged := mustLatest(t, reopened); unchanged != verifiedRef {
		t.Fatal("stale directory changed the independent latest")
	}
	if inventory, err := journal.Reconcile(t.Context(), fixtureInventoryBound, head, verifiedRef, key.Public().(ed25519.PublicKey)); err != nil || inventory.VerifiedCount != 1 {
		t.Fatalf("protected latest did not reconcile independently: %v", err)
	}
}

func TestProtectedStoreBindingCorruptionAndMissingHead(t *testing.T) {
	_, _, journal := provisioned(t)
	_, store, key := fixtureAuthority(t, journal)
	public := key.Public().(ed25519.PublicKey)
	if err := ProvisionCheckpointStore(t.Context(), journal.path, fixtureJournalDescriptor, journal, fixtureInventoryBound, key); !errors.Is(err, ErrConflict) {
		t.Fatalf("journal and checkpoint shared the same directory: %v", err)
	}
	if _, err := OpenCheckpointStore(t.Context(), store.path, journalID, strings.Repeat("a", 64), public); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("independent head accepted a different descriptor: %v", err)
	}
	if _, err := OpenCheckpointStore(t.Context(), store.path, journalID, fixtureJournalDescriptor,
		checkpointKey(20).Public().(ed25519.PublicKey)); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("independent head accepted an untrusted signer: %v", err)
	}
	headPath := filepath.Join(store.path, storeHeadName)
	saved, err := os.ReadFile(headPath)
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Clone(saved)
	data[len(data)-4] ^= 1
	if err := os.WriteFile(headPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Latest(t.Context()); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("corrupt signed head accepted: %v", err)
	}
	if err := os.Remove(headPath); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Latest(t.Context()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("missing head treated as genesis: %v", err)
	}
	if err := ProvisionCheckpointStore(t.Context(), store.path, fixtureJournalDescriptor, journal, fixtureInventoryBound, key); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("provisioning silently reset protected history: %v", err)
	}
}

func TestProtectedStoreCrossProcessLock(t *testing.T) {
	_, _, journal := provisioned(t)
	authority, store, _ := fixtureAuthority(t, journal)
	pending := mustPending(t, journal, fixturePending())
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCheckpointLockProcessHelper$")
	cmd.Env = append(os.Environ(), "P4U_TEST_CHECKPOINT_STORE_PATH="+store.path)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close(); _ = cmd.Wait() }()
	var ready [1]byte
	if _, err := io.ReadFull(stdout, ready[:]); err != nil || ready[0] != 'R' {
		t.Fatalf("separate checkpoint process did not acquire lock: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := authority.ProtectReceipt(ctx, journalID, fixtureJournalDescriptor, pending.Pending.Lookup(), pending.SHA256, ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("writer bypassed independent process lock: %v", err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	protectFixture(t, authority, pending, "")
	if _, latest := mustLatest(t, store); latest.Generation != 2 {
		t.Fatal("canceled concurrent attempt changed the protected generation")
	}
}

func TestCheckpointLockProcessHelper(t *testing.T) {
	path := os.Getenv("P4U_TEST_CHECKPOINT_STORE_PATH")
	if path == "" {
		t.Skip("child process helper")
	}
	store, err := OpenCheckpointStore(t.Context(), path, journalID, fixtureJournalDescriptor, checkpointKey(19).Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	err = store.locked(t.Context(), true, func(context.Context) error {
		if _, err := fmt.Fprint(os.Stdout, "R"); err != nil {
			return err
		}
		_, err := io.Copy(io.Discard, os.Stdin)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestProtectionTransportUnixAuthenticationAndAcknowledgementReplay(t *testing.T) {
	_, _, journal := provisioned(t)
	authority, store, key := fixtureAuthority(t, journal)
	p := fixturePending()
	pending := mustPending(t, journal, p)
	requestKey := bytes.Repeat([]byte{8}, 32)
	handler, err := NewProtectionHandler(authority, requestKey)
	if err != nil {
		t.Fatal(err)
	}

	expired, err := json.Marshal(protectionRequest{
		Target: protectionTarget{JournalID: journalID, JournalDescriptor: fixtureJournalDescriptor,
			Lookup: p.Lookup(), PendingSHA256: pending.SHA256},
		Nonce: p.Anchor.Scope.AssetID, IssuedAt: time.Now().Add(-2 * protectionWindow).UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "http://"+protectionHost+protectionPath, bytes.NewReader(expired))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(protectionHeader, hex.EncodeToString(requestMAC(requestKey, expired)))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatal("expired authenticated request reached the checkpoint authority")
	}

	// Darwin limits Unix socket path length. Keep this independent socket
	// short while leaving the journal and protected volumes in test directories.
	socketDirectory, err := os.MkdirTemp("/tmp", "p4u-js-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(socketDirectory)
	socketPath := filepath.Join(socketDirectory, "s")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := os.Chmod(socketPath, 0o660); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var replayBody []byte
	replay := false
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if replay {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(replayBody)
			return
		}
		record := httptest.NewRecorder()
		handler.ServeHTTP(record, r)
		for header, values := range record.Header() {
			w.Header()[header] = values
		}
		w.WriteHeader(record.Code)
		_, _ = w.Write(record.Body.Bytes())
		if record.Code == http.StatusOK {
			replayBody = bytes.Clone(record.Body.Bytes())
		}
	}), ReadHeaderTimeout: 3 * time.Second}
	defer server.Close()
	go func() { _ = server.Serve(listener) }()
	client, err := NewProtectionClient(socketPath, requestKey, key.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	unauthenticated, err := NewProtectionClient(socketPath, bytes.Repeat([]byte{9}, 32), key.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	defer unauthenticated.CloseIdleConnections()
	if err := unauthenticated.ProtectReceipt(t.Context(), journalID, fixtureJournalDescriptor, p.Lookup(), pending.SHA256, ""); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("worker without request credential received an acknowledgement: %v", err)
	}
	if _, before := mustLatest(t, store); before.Generation != 1 {
		t.Fatal("unauthenticated request changed the protected head")
	}
	protectFixture(t, client, pending, "")
	mu.Lock()
	replay = true
	mu.Unlock()
	if err := client.ProtectReceipt(t.Context(), journalID, fixtureJournalDescriptor, p.Lookup(), pending.SHA256, ""); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("replayed correctly signed acknowledgement accepted for a new request: %v", err)
	}
	if _, after := mustLatest(t, store); after.Generation != 2 {
		t.Fatal("unexpected request advanced the head")
	}
}
