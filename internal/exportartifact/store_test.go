package exportartifact

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/accountexport"
)

func fixture(t *testing.T) (*Store, string, accountexport.ArtifactScope, accountexport.Chunk, accountexport.Manifest) {
	t.Helper()
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := New(directory, map[int][]byte{1: bytes.Repeat([]byte{7}, 32)}, 1)
	if err != nil {
		info, _ := os.Lstat(directory)
		t.Fatalf("create private artifact store: %v; temporary directory mode: %v", err, info.Mode())
	}
	t.Cleanup(func() { _ = store.Close() })
	scope := accountexport.ArtifactScope{Scope: accountexport.Scope{TenantID: "tenant-local:example", Country: "IN", SubjectID: "owner:local@example"}, JobID: uuid.NewString()}
	cutoff := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	chunk := accountexport.Chunk{Key: accountexport.ChunkKey{Dataset: "social.messages", Index: 0}, Metadata: accountexport.ChunkMetadata{SchemaVersion: "1", CutoffAt: cutoff, ObservedAt: cutoff.Add(time.Second), Complete: true}, Records: []json.RawMessage{json.RawMessage(`{"id":"owned-message","body":"PRIVATE_EXPORT_MESSAGE_தமிழ்"}`)}}
	manifest := accountexport.Manifest{FormatVersion: accountexport.FormatVersion, Scope: scope, CreatedAt: cutoff, CutoffAt: cutoff, Consistency: accountexport.Consistency, Datasets: []accountexport.Dataset{{ID: chunk.Key.Dataset, SchemaVersion: "1", Membership: "creation-cutoff", Scope: "tenant-country-account", Fields: []accountexport.Field{{Name: "id", Type: "string"}, {Name: "body", Type: "string"}}}}}
	return store, directory, scope, chunk, manifest
}

func put(t *testing.T, store *Store, scope accountexport.ArtifactScope, chunk accountexport.Chunk) accountexport.ChunkReceipt {
	t.Helper()
	value, err := store.PutChunk(context.Background(), scope, chunk)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func TestEncryptedArchiveIsPortableAndHasNoPlaintextOrPrivateCursorsAtRestOrInPublicManifest(t *testing.T) {
	store, directory, scope, first, manifest := fixture(t)
	first.Metadata.Complete = false
	first.Metadata.NextCursor = "PRIVATE_CURSOR_DO_NOT_EXPORT"
	second := first
	second.Key.Index = 1
	second.Metadata.RequestCursor = first.Metadata.NextCursor
	second.Metadata.NextCursor, second.Metadata.Complete = "", true
	second.Records = []json.RawMessage{json.RawMessage(`{"id":"second-owned-message","body":"second message"}`)}
	manifest.Chunks = []accountexport.ChunkReceipt{put(t, store, scope, first), put(t, store, scope, second)}
	expiry := manifest.CreatedAt.Add(time.Hour)
	info, err := store.Seal(context.Background(), scope, manifest, expiry)
	if err != nil {
		t.Fatal(err)
	}
	// Storage is not an access-control clock. The broker enforces its database
	// expiry even when this fixed test timestamp is earlier than the host clock.
	reader, actual, err := store.Open(context.Background(), scope)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil || int64(len(data)) != info.ByteLength || actual.SHA256 != digest(data) || actual != info {
		t.Fatal("complete artifact did not match its receipt", err)
	}
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(archive.File) != 2 {
		t.Fatal("not a portable complete ZIP", err)
	}
	for _, entry := range archive.File {
		file, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(file)
		_ = file.Close()
		if err != nil || bytes.Contains(content, []byte("PRIVATE_CURSOR_DO_NOT_EXPORT")) || bytes.Contains(content, []byte("request_cursor")) || bytes.Contains(content, []byte("next_cursor")) {
			t.Fatal("private operational cursor reached the export", err)
		}
		if entry.Name == "manifest.json" {
			var portable publicManifest
			if json.Unmarshal(content, &portable) != nil || portable.Datasets[0].Records != 2 || portable.Datasets[0].Pages != 2 || portable.Datasets[0].Membership != "creation-cutoff" || digest(content) != info.ManifestSHA256 {
				t.Fatal("public manifest lost schema, membership or counts")
			}
		} else if entry.Name != "data/social.messages.jsonl" || !bytes.Contains(content, []byte("PRIVATE_EXPORT_MESSAGE_தமிழ்")) {
			t.Fatal("owned records were not exported")
		}
	}
	if err := filepath.WalkDir(directory, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		stored, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(stored, []byte("PRIVATE_EXPORT_MESSAGE")) || bytes.Contains(stored, []byte("PRIVATE_CURSOR_DO_NOT_EXPORT")) || bytes.Contains(stored, []byte(scope.SubjectID)) {
			t.Fatal("export content or private scope persisted in plaintext")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestChunkAndSealReceiptsAreImmutableAcrossRestartAndLostAcknowledgements(t *testing.T) {
	store, directory, scope, chunk, manifest := fixture(t)
	first := put(t, store, scope, chunk)
	restarted, err := New(directory, map[int][]byte{1: bytes.Repeat([]byte{7}, 32)}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	actual, exists, err := restarted.LookupChunk(context.Background(), scope, chunk.Key)
	if err != nil || !exists || !equalJSON(actual, first) {
		t.Fatal("original page was not recovered", err)
	}
	if replay := put(t, restarted, scope, chunk); !equalJSON(replay, first) {
		t.Fatal("page receipt changed after restart")
	}
	changed := chunk
	changed.Records = []json.RawMessage{json.RawMessage(`{"id":"changed"}`)}
	if _, err := restarted.PutChunk(context.Background(), scope, changed); !errors.Is(err, accountexport.ErrArtifactConflict) {
		t.Fatal("later source values replaced the already stored page", err)
	}
	manifest.Chunks = []accountexport.ChunkReceipt{first}
	expiry := manifest.CreatedAt.Add(time.Hour)
	info, err := restarted.Seal(context.Background(), scope, manifest, expiry)
	if err != nil {
		t.Fatal(err)
	}
	if replay, err := store.Seal(context.Background(), scope, manifest, expiry); err != nil || replay != info {
		t.Fatal("exact seal did not replay", err)
	}
	if _, err := store.Seal(context.Background(), scope, manifest, expiry.Add(time.Second)); !errors.Is(err, accountexport.ErrArtifactConflict) {
		t.Fatal("expiry changed sealed authority", err)
	}
}

func TestMissingIncompleteOrConflictingDatasetsNeverSeal(t *testing.T) {
	for _, kind := range []string{"missing", "incomplete", "receipt", "cursor", "extra-dataset"} {
		t.Run(kind, func(t *testing.T) {
			store, _, scope, chunk, manifest := fixture(t)
			if kind == "incomplete" {
				chunk.Metadata.Complete, chunk.Metadata.NextCursor = false, "more"
			}
			stored := put(t, store, scope, chunk)
			manifest.Chunks = []accountexport.ChunkReceipt{stored}
			switch kind {
			case "missing":
				manifest.Datasets = append(manifest.Datasets, accountexport.Dataset{ID: "payment.history", SchemaVersion: "1", Membership: "creation-cutoff", Scope: "tenant-country-account"})
			case "receipt":
				manifest.Chunks[0].SHA256 = strings.Repeat("0", 64)
			case "cursor":
				manifest.Chunks[0].Metadata.RequestCursor = "unmatched"
			case "extra-dataset":
				other := chunk
				other.Key.Dataset = "payment.history"
				manifest.Chunks = append(manifest.Chunks, put(t, store, scope, other))
			}
			if _, err := store.Seal(context.Background(), scope, manifest, manifest.CreatedAt.Add(time.Hour)); err == nil {
				t.Fatal("incomplete or conflicting data became downloadable")
			}
			if _, found, err := store.Stat(context.Background(), scope); err != nil || found {
				t.Fatal("failed seal published an artifact", err)
			}
		})
	}
}

func TestDelegationCipherBindsScopeSessionRevisionPurposeAndKeyVersion(t *testing.T) {
	_, _, scope, _, _ := fixture(t)
	keys := map[int][]byte{1: bytes.Repeat([]byte{1}, 32), 2: bytes.Repeat([]byte{2}, 32)}
	cipher, err := NewCipher(keys, 1)
	if err != nil {
		t.Fatal(err)
	}
	token := []byte("synthetic-account-bearer-never-export")
	encoded, err := cipher.SealDelegation(context.Background(), scope, "session-original", 1, token)
	if err != nil || bytes.Contains(encoded, token) {
		t.Fatal("credential was not encrypted", err)
	}
	rotated, err := NewCipher(keys, 2)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := rotated.OpenDelegation(context.Background(), scope, "session-original", 1, encoded)
	if err != nil || !bytes.Equal(plain, token) {
		t.Fatal("old credential could not be read during rotation", err)
	}
	for _, dimension := range []string{"tenant", "country", "subject", "job", "session", "revision"} {
		t.Run(dimension, func(t *testing.T) {
			other, session, revision := scope, "session-original", int64(1)
			switch dimension {
			case "tenant":
				other.TenantID = "different-tenant"
			case "country":
				other.Country = "NG"
			case "subject":
				other.SubjectID = "different-owner"
			case "job":
				other.JobID = uuid.NewString()
			case "session":
				session = "different-session"
			case "revision":
				revision++
			}
			if _, err := rotated.OpenDelegation(context.Background(), other, session, revision, encoded); err == nil {
				t.Fatal("credential crossed its exact authority boundary")
			}
		})
	}
	if _, err := cipher.open(scope, "DATASET_PAGE", "page", encoded); err == nil {
		t.Fatal("credential was accepted as a data page")
	}
	var envelope envelope
	if json.Unmarshal(encoded, &envelope) != nil {
		t.Fatal("invalid test envelope")
	}
	envelope.KeyVersion = 2
	tampered, _ := json.Marshal(envelope)
	if _, err := rotated.OpenDelegation(context.Background(), scope, "session-original", 1, tampered); err == nil {
		t.Fatal("key-version header was not authenticated")
	}
	sharedMaterial, err := NewCipher(map[int][]byte{1: keys[1], 2: keys[1]}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sharedMaterial.OpenDelegation(context.Background(), scope, "session-original", 1, tampered); err == nil {
		t.Fatal("key identity was not bound when key material was accidentally reused")
	}
}

func TestExpiredCleanupSurvivesRetiredKeysAndBlocksLateWritersAcrossStores(t *testing.T) {
	store, directory, scope, chunk, manifest := fixture(t)
	manifest.Chunks = []accountexport.ChunkReceipt{put(t, store, scope, chunk)}
	if _, err := store.Seal(context.Background(), scope, manifest, manifest.CreatedAt.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	withoutOldKey, err := New(directory, map[int][]byte{2: bytes.Repeat([]byte{9}, 32)}, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer withoutOldKey.Close()
	if _, _, err := withoutOldKey.LookupChunk(context.Background(), scope, chunk.Key); err == nil {
		t.Fatal("retired key unexpectedly decrypted a page")
	}
	if err := withoutOldKey.Delete(context.Background(), scope); err != nil {
		t.Fatal("cleanup depended on retired decryption keys", err)
	}
	if err := withoutOldKey.Delete(context.Background(), scope); err != nil {
		t.Fatal("cleanup did not replay", err)
	}
	if _, err := os.Stat(filepath.Join(directory, scopeName(scope))); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("expired job data remained reachable", err)
	}
	if _, err := store.PutChunk(context.Background(), scope, chunk); !errors.Is(err, accountexport.ErrExpired) {
		t.Fatal("old process recreated expired data", err)
	}
	if _, err := store.Seal(context.Background(), scope, manifest, manifest.CreatedAt.Add(time.Hour)); !errors.Is(err, accountexport.ErrExpired) {
		t.Fatal("old process recreated a downloadable archive", err)
	}
}

func TestConcurrentWritersCannotReplaceFirstPageAndCleanupCannotBeUndone(t *testing.T) {
	store, directory, scope, chunk, _ := fixture(t)
	other, err := New(directory, map[int][]byte{1: bytes.Repeat([]byte{7}, 32)}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	var group sync.WaitGroup
	errorsOut := make(chan error, 12)
	for i := range 12 {
		group.Add(1)
		go func() {
			defer group.Done()
			writer := store
			if i%2 == 0 {
				writer = other
			}
			_, err := writer.PutChunk(context.Background(), scope, chunk)
			errorsOut <- err
		}()
	}
	group.Wait()
	close(errorsOut)
	for err := range errorsOut {
		if err != nil {
			t.Fatal("same-page concurrent replay failed", err)
		}
	}
	if err := other.Delete(context.Background(), scope); err != nil {
		t.Fatal(err)
	}
	for range 12 {
		group.Add(1)
		go func() {
			defer group.Done()
			if _, err := store.PutChunk(context.Background(), scope, chunk); !errors.Is(err, accountexport.ErrExpired) {
				t.Errorf("late write survived cleanup: %v", err)
			}
		}()
	}
	group.Wait()
}

type blockedNonce struct {
	entered chan struct{}
	release chan struct{}
}

func (b *blockedNonce) Read(destination []byte) (int, error) {
	close(b.entered)
	<-b.release
	return rand.Read(destination)
}

func TestCleanupBlocksAPageAlreadyInFlightInAnotherStore(t *testing.T) {
	store, directory, scope, first, _ := fixture(t)
	put(t, store, scope, first)
	cleanup, err := New(directory, map[int][]byte{1: bytes.Repeat([]byte{7}, 32)}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup.Close()
	barrier := &blockedNonce{entered: make(chan struct{}), release: make(chan struct{})}
	store.cipher.random = barrier
	second := first
	second.Key.Index = 1
	result := make(chan error, 1)
	go func() {
		_, err := store.PutChunk(context.Background(), scope, second)
		result <- err
	}()
	<-barrier.entered
	if err := cleanup.Delete(context.Background(), scope); err != nil {
		t.Fatal(err)
	}
	close(barrier.release)
	if err := <-result; err == nil {
		t.Fatal("an old in-flight write succeeded after cleanup acknowledged")
	}
	if _, err := os.Stat(filepath.Join(directory, scopeName(scope))); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("old writer recreated an expired job directory", err)
	}
	if _, _, err := cleanup.LookupChunk(context.Background(), scope, second.Key); !errors.Is(err, accountexport.ErrExpired) {
		t.Fatal("cleanup tombstone was not retained", err)
	}
}

func TestCorruptSealedArchiveIsRejectedBeforeReturningAnyReader(t *testing.T) {
	store, directory, scope, chunk, manifest := fixture(t)
	manifest.Chunks = []accountexport.ChunkReceipt{put(t, store, scope, chunk)}
	if _, err := store.Seal(context.Background(), scope, manifest, manifest.CreatedAt.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	root, err := store.jobRoot(context.Background(), scope, false)
	if err != nil {
		t.Fatal(err)
	}
	header, _, err := store.header(root, scope)
	_ = root.Close()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, scopeName(scope), header.Parts[0].Name)
	encoded, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	encoded[len(encoded)/2] ^= 1
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	reader, _, err := store.Open(context.Background(), scope)
	if reader != nil || err == nil {
		t.Fatal("corrupt data exposed a partial download")
	}
}

func TestTraversalSymlinksPermissionsAndInterruptedDirectoryCreationFailSafely(t *testing.T) {
	store, directory, scope, chunk, _ := fixture(t)
	bad := scope
	bad.JobID = "../outside"
	if _, err := store.PutChunk(context.Background(), bad, chunk); !errors.Is(err, accountexport.ErrInvalid) {
		t.Fatal("untrusted path was accepted", err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(directory, scopeName(scope))); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutChunk(context.Background(), scope, chunk); err == nil {
		t.Fatal("symlink job directory was followed")
	}
	if err := os.Remove(filepath.Join(directory, scopeName(scope))); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(directory, scopeName(scope)), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.LookupChunk(context.Background(), scope, chunk.Key); err != nil || found {
		t.Fatal("mkdir-before-scope crash could not recover", err)
	}
	put(t, store, scope, chunk)
	publicDir := filepath.Join(t.TempDir(), "public")
	if err := os.Mkdir(publicDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := New(publicDir, map[int][]byte{1: bytes.Repeat([]byte{7}, 32)}, 1); err == nil {
		t.Fatal("public-readable storage root was accepted")
	}
}

func TestArtifactSizeLimitNeverPublishesATruncatedZIP(t *testing.T) {
	if testing.Short() {
		t.Skip("large compressed artifact boundary")
	}
	store, _, scope, chunk, manifest := fixture(t)
	for i := range 46 {
		noise := make([]byte, 750000)
		if _, err := rand.Read(noise); err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(map[string]string{"id": uuid.NewString(), "body": base64.StdEncoding.EncodeToString(noise)})
		chunk.Key.Index = int64(i)
		chunk.Records = []json.RawMessage{body}
		chunk.Metadata.RequestCursor = ""
		if i > 0 {
			chunk.Metadata.RequestCursor = "cursor-" + string(rune('a'+i-1))
		}
		chunk.Metadata.Complete = i == 45
		chunk.Metadata.NextCursor = ""
		if !chunk.Metadata.Complete {
			chunk.Metadata.NextCursor = "cursor-" + string(rune('a'+i))
		}
		manifest.Chunks = append(manifest.Chunks, put(t, store, scope, chunk))
	}
	if _, err := store.Seal(context.Background(), scope, manifest, manifest.CreatedAt.Add(time.Hour)); !errors.Is(err, accountexport.ErrTooLarge) {
		t.Fatal("oversized data was truncated or accepted", err)
	}
	if _, found, err := store.Stat(context.Background(), scope); err != nil || found {
		t.Fatal("oversized archive was marked ready", err)
	}
}
