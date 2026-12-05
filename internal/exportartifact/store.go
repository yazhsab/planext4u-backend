package exportartifact

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/accountexport"
)

const (
	archiveChunkBytes = 1 << 20
	maxChunks         = 4096
	maxRawBytes       = 512 << 20
)

type Store struct {
	root   *os.Root
	cipher *Cipher
	mu     sync.RWMutex
}

type archivePart struct {
	Name   string `json:"name"`
	Length int64  `json:"length"`
}

type archiveHeader struct {
	SealFingerprint string                     `json:"seal_fingerprint"`
	Info            accountexport.ArtifactInfo `json:"info"`
	Parts           []archivePart              `json:"parts"`
}

func New(rootPath string, keys map[int][]byte, activeVersion int) (*Store, error) {
	c, err := NewCipher(keys, activeVersion)
	if err != nil {
		return nil, err
	}
	if rootPath == "" {
		return nil, accountexport.ErrInvalid
	}
	if err := os.MkdirAll(rootPath, 0o700); err != nil {
		return nil, accountexport.ErrUnavailable
	}
	info, err := os.Lstat(rootPath)
	if err != nil || !privateDirectory(info) {
		return nil, accountexport.ErrUnavailable
	}
	r, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, accountexport.ErrUnavailable
	}
	return &Store{root: r, cipher: c}, nil
}

func (s *Store) Close() error { return s.root.Close() }

func privateDirectory(info os.FileInfo) bool {
	return info != nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 && info.Mode().Perm()&0o077 == 0 && info.Mode().Perm()&0o700 == 0o700
}

func (s *Store) Ready(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || s.root == nil || s.cipher == nil || s.cipher.keys[s.cipher.active] == nil {
		return accountexport.ErrUnavailable
	}
	info, err := s.root.Stat(".")
	if err != nil || !privateDirectory(info) {
		return accountexport.ErrUnavailable
	}
	return nil
}

func digest(data []byte) string {
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

func scopeName(scope accountexport.ArtifactScope) string {
	encoded, _ := json.Marshal(scope)
	return digest(encoded)
}

func chunkName(key accountexport.ChunkKey) string {
	encoded, _ := json.Marshal(key)
	return "page-" + digest(encoded) + ".gcm"
}

func (s *Store) deleted(scope accountexport.ArtifactScope) error {
	_, err := s.root.Lstat(scopeName(scope) + ".deleted")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return accountexport.ErrUnavailable
	}
	return accountexport.ErrExpired
}

func validChunkKey(key accountexport.ChunkKey) bool {
	return datasetID.MatchString(key.Dataset) && key.Index >= 0 && key.Index < maxChunks
}

// A per-job root is pinned by a directory descriptor. A scope seal also rejects
// a directory swapped for another job within the configured storage root.
func (s *Store) jobRoot(ctx context.Context, scope accountexport.ArtifactScope, create bool) (*os.Root, error) {
	if !validScope(scope) {
		return nil, accountexport.ErrInvalid
	}
	if err := s.Ready(ctx); err != nil {
		return nil, err
	}
	if err := s.deleted(scope); err != nil {
		return nil, err
	}
	name := scopeName(scope)
	info, err := s.root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) && create {
		err = s.root.Mkdir(name, 0o700)
		if err != nil && !errors.Is(err, os.ErrExist) {
			return nil, accountexport.ErrUnavailable
		}
		info, err = s.root.Lstat(name)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, accountexport.ErrNotFound
	}
	if err != nil || !privateDirectory(info) {
		return nil, accountexport.ErrUnavailable
	}
	r, err := s.root.OpenRoot(name)
	if err != nil {
		return nil, accountexport.ErrUnavailable
	}
	if err := s.deleted(scope); err != nil {
		_ = r.Close()
		return nil, err
	}
	encoded, err := readPrivate(r, "scope.gcm", 8192)
	if errors.Is(err, os.ErrNotExist) && !create {
		// A process may die after mkdir but before publishing the scope seal.
		// With no committed page/header this is still an empty, recoverable job.
		directory, openErr := r.Open(".")
		if openErr == nil {
			entries, readErr := directory.ReadDir(maxChunks + 100)
			_ = directory.Close()
			empty := readErr == nil || errors.Is(readErr, io.EOF)
			for _, entry := range entries {
				if !strings.HasPrefix(entry.Name(), ".tmp-") {
					empty = false
				}
			}
			if empty && len(entries) < maxChunks+100 {
				_ = r.Close()
				return nil, accountexport.ErrNotFound
			}
		}
	}
	if errors.Is(err, os.ErrNotExist) && create {
		plain, _ := json.Marshal(scope)
		sealed, sealErr := s.cipher.seal(scope, "SCOPE", "scope", plain)
		if sealErr == nil {
			_, sealErr = writeExclusive(r, "scope.gcm", sealed)
		}
		if sealErr != nil {
			_ = r.Close()
			return nil, sealErr
		}
		encoded, err = readPrivate(r, "scope.gcm", 8192)
	}
	if err != nil {
		_ = r.Close()
		return nil, accountexport.ErrUnavailable
	}
	plain, err := s.cipher.open(scope, "SCOPE", "scope", encoded)
	var restored accountexport.ArtifactScope
	if err != nil || json.Unmarshal(plain, &restored) != nil || restored != scope {
		_ = r.Close()
		return nil, accountexport.ErrUnavailable
	}
	return r, nil
}

func readPrivate(r *os.Root, name string, limit int64) ([]byte, error) {
	info, err := r.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > limit {
		return nil, accountexport.ErrUnavailable
	}
	f, err := r.Open(name)
	if err != nil {
		return nil, accountexport.ErrUnavailable
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !actual.Mode().IsRegular() || actual.Mode().Perm()&0o077 != 0 {
		return nil, accountexport.ErrUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, accountexport.ErrUnavailable
	}
	return data, nil
}

// Link publishes only a completely written and synced file, without replacing
// an earlier writer. Interrupted temporary files never become readable state.
func writeExclusive(r *os.Root, name string, data []byte) (bool, error) {
	temporary := ".tmp-" + uuid.NewString()
	f, err := r.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false, accountexport.ErrUnavailable
	}
	defer func() { _ = f.Close(); _ = r.Remove(temporary) }()
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return false, accountexport.ErrUnavailable
	}
	if err = r.Link(temporary, name); errors.Is(err, os.ErrExist) {
		return false, nil
	} else if err != nil {
		return false, accountexport.ErrUnavailable
	}
	dir, err := r.Open(".")
	if err == nil {
		err = dir.Sync()
		_ = dir.Close()
	}
	if err != nil {
		return false, accountexport.ErrUnavailable
	}
	return true, nil
}

func receipt(chunk accountexport.Chunk) (accountexport.ChunkReceipt, []byte, error) {
	if !validChunkKey(chunk.Key) || chunk.Metadata.SchemaVersion == "" || len(chunk.Metadata.SchemaVersion) > 64 || len(chunk.Metadata.RequestCursor) > 4096 || len(chunk.Metadata.NextCursor) > 4096 || chunk.Metadata.CutoffAt.IsZero() || chunk.Metadata.ObservedAt.IsZero() || len(chunk.Records) > accountexport.MaxPageRecords || chunk.Metadata.Complete != (chunk.Metadata.NextCursor == "") {
		return accountexport.ChunkReceipt{}, nil, accountexport.ErrInvalid
	}
	for _, record := range chunk.Records {
		var object map[string]json.RawMessage
		if json.Unmarshal(record, &object) != nil || object == nil {
			return accountexport.ChunkReceipt{}, nil, accountexport.ErrInvalid
		}
	}
	encoded, err := json.Marshal(chunk)
	if err != nil || int64(len(encoded)) > accountexport.MaxPageBytes+8192 {
		return accountexport.ChunkReceipt{}, nil, accountexport.ErrTooLarge
	}
	return accountexport.ChunkReceipt{Key: chunk.Key, Metadata: chunk.Metadata, SHA256: digest(encoded), ByteLength: int64(len(encoded)), RecordCount: int64(len(chunk.Records))}, encoded, nil
}

func (s *Store) lookup(r *os.Root, scope accountexport.ArtifactScope, key accountexport.ChunkKey) (accountexport.Chunk, accountexport.ChunkReceipt, bool, error) {
	if !validChunkKey(key) {
		return accountexport.Chunk{}, accountexport.ChunkReceipt{}, false, accountexport.ErrInvalid
	}
	encoded, err := readPrivate(r, chunkName(key), 3<<20)
	if errors.Is(err, os.ErrNotExist) {
		return accountexport.Chunk{}, accountexport.ChunkReceipt{}, false, nil
	}
	if err != nil {
		return accountexport.Chunk{}, accountexport.ChunkReceipt{}, false, err
	}
	plain, err := s.cipher.open(scope, "DATASET_PAGE", chunkName(key), encoded)
	var chunk accountexport.Chunk
	if err != nil || json.Unmarshal(plain, &chunk) != nil || chunk.Key != key {
		return chunk, accountexport.ChunkReceipt{}, false, accountexport.ErrUnavailable
	}
	value, _, err := receipt(chunk)
	return chunk, value, err == nil, err
}

func (s *Store) LookupChunk(ctx context.Context, scope accountexport.ArtifactScope, key accountexport.ChunkKey) (accountexport.ChunkReceipt, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, err := s.jobRoot(ctx, scope, false)
	if errors.Is(err, accountexport.ErrNotFound) {
		return accountexport.ChunkReceipt{}, false, nil
	}
	if err != nil {
		return accountexport.ChunkReceipt{}, false, err
	}
	defer r.Close()
	_, value, found, err := s.lookup(r, scope, key)
	return value, found, err
}

func (s *Store) PutChunk(ctx context.Context, scope accountexport.ArtifactScope, chunk accountexport.Chunk) (accountexport.ChunkReceipt, error) {
	wanted, plain, err := receipt(chunk)
	if err != nil {
		return wanted, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.jobRoot(ctx, scope, true)
	if err != nil {
		return wanted, err
	}
	defer r.Close()
	if _, existing, found, err := s.lookup(r, scope, chunk.Key); err != nil {
		return wanted, err
	} else if found {
		if existing.SHA256 != wanted.SHA256 {
			return wanted, accountexport.ErrArtifactConflict
		}
		if err := s.deleted(scope); err != nil {
			return wanted, err
		}
		return existing, nil
	}
	if _, err = readPrivate(r, "archive.gcm", 128<<10); err == nil {
		return wanted, accountexport.ErrArtifactConflict
	} else if !errors.Is(err, os.ErrNotExist) {
		return wanted, err
	}
	sealed, err := s.cipher.seal(scope, "DATASET_PAGE", chunkName(chunk.Key), plain)
	if err != nil {
		return wanted, err
	}
	if _, err = writeExclusive(r, chunkName(chunk.Key), sealed); err != nil {
		return wanted, err
	}
	_, actual, found, err := s.lookup(r, scope, chunk.Key)
	if err != nil || !found {
		return wanted, accountexport.ErrUnavailable
	}
	if actual.SHA256 != wanted.SHA256 {
		return wanted, accountexport.ErrArtifactConflict
	}
	if err := s.deleted(scope); err != nil {
		return wanted, err
	}
	return actual, nil
}

type publicDataset struct {
	accountexport.Dataset
	Records int64  `json:"record_count"`
	Pages   int64  `json:"page_count"`
	SHA256  string `json:"sha256"`
}

type publicManifest struct {
	FormatVersion string                      `json:"format_version"`
	Scope         accountexport.ArtifactScope `json:"scope"`
	CreatedAt     time.Time                   `json:"created_at"`
	CutoffAt      time.Time                   `json:"cutoff_at"`
	Consistency   string                      `json:"consistency"`
	Datasets      []publicDataset             `json:"datasets"`
}

func equalJSON(a, b any) bool {
	left, _ := json.Marshal(a)
	right, _ := json.Marshal(b)
	return bytes.Equal(left, right)
}

func (s *Store) header(r *os.Root, scope accountexport.ArtifactScope) (archiveHeader, bool, error) {
	encoded, err := readPrivate(r, "archive.gcm", 128<<10)
	if errors.Is(err, os.ErrNotExist) {
		return archiveHeader{}, false, nil
	}
	if err != nil {
		return archiveHeader{}, false, err
	}
	plain, err := s.cipher.open(scope, "ARTIFACT_HEADER", "archive", encoded)
	var header archiveHeader
	if err != nil || json.Unmarshal(plain, &header) != nil || len(header.Parts) == 0 || len(header.Parts) > 32 || header.Info.ByteLength <= 0 || header.Info.ByteLength > accountexport.MaxArtifactBytes || header.Info.ContentType != accountexport.ArtifactContentType || len(header.Info.SHA256) != 64 || len(header.SealFingerprint) != 64 {
		return header, false, accountexport.ErrUnavailable
	}
	var total int64
	for _, part := range header.Parts {
		if !strings.HasPrefix(part.Name, "zip-") || !strings.HasSuffix(part.Name, ".gcm") || strings.ContainsAny(part.Name, "/\\\x00") || len(part.Name) > 100 || part.Length < 1 || part.Length > archiveChunkBytes {
			return header, false, accountexport.ErrUnavailable
		}
		total += part.Length
	}
	if total != header.Info.ByteLength {
		return header, false, accountexport.ErrUnavailable
	}
	return header, true, nil
}

func (s *Store) Seal(ctx context.Context, scope accountexport.ArtifactScope, manifest accountexport.Manifest, expiresAt time.Time) (accountexport.ArtifactInfo, error) {
	if manifest.Scope != scope || manifest.FormatVersion != accountexport.FormatVersion || manifest.Consistency != accountexport.Consistency || manifest.CreatedAt.IsZero() || manifest.CutoffAt.IsZero() || !expiresAt.After(manifest.CreatedAt) || len(manifest.Datasets) == 0 || len(manifest.Datasets) > 128 || len(manifest.Chunks) == 0 || len(manifest.Chunks) > maxChunks {
		return accountexport.ArtifactInfo{}, accountexport.ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.jobRoot(ctx, scope, true)
	if err != nil {
		return accountexport.ArtifactInfo{}, err
	}
	defer r.Close()
	sealInput, _ := json.Marshal(struct {
		Manifest accountexport.Manifest `json:"manifest"`
		Expiry   time.Time              `json:"expiry"`
	}{manifest, expiresAt})
	sealHash := digest(sealInput)
	if header, found, err := s.header(r, scope); err != nil {
		return accountexport.ArtifactInfo{}, err
	} else if found {
		if header.SealFingerprint != sealHash {
			return accountexport.ArtifactInfo{}, accountexport.ErrArtifactConflict
		}
		return header.Info, nil
	}
	groups := make(map[string][]accountexport.ChunkReceipt)
	for _, chunk := range manifest.Chunks {
		if !validChunkKey(chunk.Key) {
			return accountexport.ArtifactInfo{}, accountexport.ErrInvalid
		}
		groups[chunk.Key.Dataset] = append(groups[chunk.Key.Dataset], chunk)
	}
	public := publicManifest{FormatVersion: manifest.FormatVersion, Scope: scope, CreatedAt: manifest.CreatedAt, CutoffAt: manifest.CutoffAt, Consistency: manifest.Consistency}
	seen := map[string]bool{}
	var rawTotal int64
	for _, dataset := range manifest.Datasets {
		if !datasetID.MatchString(dataset.ID) || dataset.SchemaVersion == "" || len(dataset.SchemaVersion) > 64 || (dataset.Membership != "creation-cutoff" && dataset.Membership != "current-retained-state") || (dataset.Scope != "tenant-account" && dataset.Scope != "tenant-country-account") || seen[dataset.ID] || len(groups[dataset.ID]) == 0 {
			return accountexport.ArtifactInfo{}, accountexport.ErrInvalid
		}
		seen[dataset.ID] = true
		chunks := groups[dataset.ID]
		slices.SortFunc(chunks, func(a, b accountexport.ChunkReceipt) int { return int(a.Key.Index - b.Key.Index) })
		item := publicDataset{Dataset: dataset, Pages: int64(len(chunks))}
		hash := sha256.New()
		cursor := ""
		cursors := map[string]bool{"": true}
		for i, wanted := range chunks {
			if err := ctx.Err(); err != nil {
				return accountexport.ArtifactInfo{}, err
			}
			chunk, actual, found, err := s.lookup(r, scope, wanted.Key)
			if err != nil || !found || !equalJSON(actual, wanted) || wanted.Key.Index != int64(i) || wanted.Metadata.SchemaVersion != dataset.SchemaVersion || !wanted.Metadata.CutoffAt.Equal(manifest.CutoffAt) || wanted.Metadata.RequestCursor != cursor || wanted.Metadata.Complete != (i == len(chunks)-1) {
				return accountexport.ArtifactInfo{}, accountexport.ErrArtifactConflict
			}
			cursor = wanted.Metadata.NextCursor
			if cursor != "" && cursors[cursor] {
				return accountexport.ArtifactInfo{}, accountexport.ErrArtifactConflict
			}
			cursors[cursor] = true
			item.Records += actual.RecordCount
			rawTotal += actual.ByteLength
			if rawTotal > maxRawBytes {
				return accountexport.ArtifactInfo{}, accountexport.ErrTooLarge
			}
			for _, record := range chunk.Records {
				_, _ = hash.Write(record)
				_, _ = hash.Write([]byte{'\n'})
			}
		}
		item.SHA256 = hex.EncodeToString(hash.Sum(nil))
		public.Datasets = append(public.Datasets, item)
	}
	if len(seen) != len(groups) {
		return accountexport.ArtifactInfo{}, accountexport.ErrInvalid
	}
	publicBytes, err := json.MarshalIndent(public, "", "  ")
	if err != nil {
		return accountexport.ArtifactInfo{}, err
	}
	publicBytes = append(publicBytes, '\n')
	writer := &encryptedWriter{ctx: ctx, store: s, root: r, scope: scope, generation: uuid.NewString(), hash: sha256.New()}
	committed := false
	defer func() {
		clear(writer.buffer)
		if !committed {
			for _, part := range writer.parts {
				_ = r.Remove(part.Name)
			}
		}
	}()
	archive := zip.NewWriter(writer)
	writeEntry := func(name string, write func(io.Writer) error) error {
		header := &zip.FileHeader{Name: name, Method: zip.Deflate}
		header.SetModTime(manifest.CreatedAt.UTC())
		header.SetMode(0o600)
		entry, err := archive.CreateHeader(header)
		if err != nil {
			return err
		}
		return write(entry)
	}
	if err = writeEntry("manifest.json", func(w io.Writer) error { _, err := w.Write(publicBytes); return err }); err != nil {
		return accountexport.ArtifactInfo{}, err
	}
	for _, dataset := range manifest.Datasets {
		if err = writeEntry("data/"+dataset.ID+".jsonl", func(w io.Writer) error {
			for _, wanted := range groups[dataset.ID] {
				if err := ctx.Err(); err != nil {
					return err
				}
				chunk, actual, found, err := s.lookup(r, scope, wanted.Key)
				if err != nil || !found || actual.SHA256 != wanted.SHA256 {
					return accountexport.ErrUnavailable
				}
				for _, record := range chunk.Records {
					if _, err := w.Write(record); err != nil {
						return err
					}
					if _, err := w.Write([]byte{'\n'}); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			return accountexport.ArtifactInfo{}, err
		}
	}
	if err = archive.Close(); err != nil {
		return accountexport.ArtifactInfo{}, err
	}
	if err = writer.flush(); err != nil {
		return accountexport.ArtifactInfo{}, err
	}
	info := accountexport.ArtifactInfo{SHA256: hex.EncodeToString(writer.hash.Sum(nil)), ByteLength: writer.length, ContentType: accountexport.ArtifactContentType, FileName: "p4u-account-data-" + scope.Country + "-" + scope.JobID + ".zip", ExpiresAt: expiresAt.UTC(), ManifestSHA256: digest(publicBytes)}
	value := archiveHeader{SealFingerprint: sealHash, Info: info, Parts: writer.parts}
	plain, _ := json.Marshal(value)
	sealed, err := s.cipher.seal(scope, "ARTIFACT_HEADER", "archive", plain)
	if err != nil {
		return info, err
	}
	if won, err := writeExclusive(r, "archive.gcm", sealed); err != nil {
		return info, err
	} else if !won {
		prior, found, err := s.header(r, scope)
		if err != nil || !found || prior.SealFingerprint != sealHash {
			return info, accountexport.ErrArtifactConflict
		}
		return prior.Info, nil
	}
	committed = true
	return info, nil
}

// Expiry is authorized by the coordinator's database clock. Storage metadata
// does not grant access and does not substitute a host clock for that decision.
func (s *Store) Stat(ctx context.Context, scope accountexport.ArtifactScope) (accountexport.ArtifactInfo, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, err := s.jobRoot(ctx, scope, false)
	if errors.Is(err, accountexport.ErrNotFound) {
		return accountexport.ArtifactInfo{}, false, nil
	}
	if err != nil {
		return accountexport.ArtifactInfo{}, false, err
	}
	defer r.Close()
	header, found, err := s.header(r, scope)
	return header.Info, found, err
}

func (s *Store) Open(ctx context.Context, scope accountexport.ArtifactScope) (io.ReadCloser, accountexport.ArtifactInfo, error) {
	s.mu.RLock()
	r, err := s.jobRoot(ctx, scope, false)
	if err != nil {
		s.mu.RUnlock()
		return nil, accountexport.ArtifactInfo{}, err
	}
	header, found, err := s.header(r, scope)
	if err != nil || !found {
		_ = r.Close()
		s.mu.RUnlock()
		if err != nil {
			return nil, accountexport.ArtifactInfo{}, err
		}
		return nil, accountexport.ArtifactInfo{}, accountexport.ErrNotFound
	}
	reader := &archiveReader{ctx: ctx, store: s, root: r, scope: scope, parts: header.Parts}
	hash := sha256.New()
	length, err := io.Copy(hash, reader)
	if err != nil || length != header.Info.ByteLength || hex.EncodeToString(hash.Sum(nil)) != header.Info.SHA256 {
		_ = r.Close()
		s.mu.RUnlock()
		return nil, header.Info, accountexport.ErrUnavailable
	}
	reader.index, reader.buffer = 0, nil
	reader.unlock = s.mu.RUnlock
	return reader, header.Info, nil
}

func (s *Store) Delete(ctx context.Context, scope accountexport.ArtifactScope) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !validScope(scope) {
		return accountexport.ErrInvalid
	}
	if err := s.Ready(ctx); err != nil {
		return err
	}
	// The permanent opaque tombstone precedes removal. Job IDs are never reused;
	// late writers cannot recreate sensitive pages after cleanup acknowledged.
	// Deletion does not depend on an old encryption key remaining available.
	if _, err := writeExclusive(s.root, scopeName(scope)+".deleted", []byte("p4u-export-deleted-v1\n")); err != nil {
		return err
	}
	if err := s.root.RemoveAll(scopeName(scope)); err != nil {
		return accountexport.ErrUnavailable
	}
	return nil
}

var _ accountexport.ArtifactStore = (*Store)(nil)

// Kept below the store operations so streaming state is never exported as an
// alternate plaintext API or a user-supplied filesystem path.
type encryptedWriter struct {
	ctx        context.Context
	store      *Store
	root       *os.Root
	scope      accountexport.ArtifactScope
	generation string
	hash       interface {
		Write([]byte) (int, error)
		Sum([]byte) []byte
	}
	length int64
	buffer []byte
	parts  []archivePart
}

func (w *encryptedWriter) Write(data []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	if int64(len(data)) > accountexport.MaxArtifactBytes-w.length {
		return 0, accountexport.ErrTooLarge
	}
	w.length += int64(len(data))
	_, _ = w.hash.Write(data)
	written := len(data)
	for len(data) > 0 {
		count := min(len(data), archiveChunkBytes-len(w.buffer))
		w.buffer = append(w.buffer, data[:count]...)
		data = data[count:]
		if len(w.buffer) == archiveChunkBytes {
			if err := w.flush(); err != nil {
				return 0, err
			}
		}
	}
	return written, nil
}

func (w *encryptedWriter) flush() error {
	if len(w.buffer) == 0 {
		return nil
	}
	if err := w.ctx.Err(); err != nil {
		return err
	}
	name := fmt.Sprintf("zip-%s-%02d.gcm", w.generation, len(w.parts))
	sealed, err := w.store.cipher.seal(w.scope, "ARTIFACT_PART", name, w.buffer)
	if err != nil {
		return err
	}
	if won, err := writeExclusive(w.root, name, sealed); err != nil || !won {
		return accountexport.ErrUnavailable
	}
	w.parts = append(w.parts, archivePart{Name: name, Length: int64(len(w.buffer))})
	clear(w.buffer)
	w.buffer = w.buffer[:0]
	return nil
}

type archiveReader struct {
	ctx    context.Context
	store  *Store
	root   *os.Root
	scope  accountexport.ArtifactScope
	parts  []archivePart
	index  int
	buffer []byte
	unlock func()
	closed bool
}

func (r *archiveReader) Read(destination []byte) (int, error) {
	if r.closed {
		return 0, os.ErrClosed
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if len(destination) == 0 {
		return 0, nil
	}
	if len(r.buffer) == 0 {
		if r.index == len(r.parts) {
			return 0, io.EOF
		}
		part := r.parts[r.index]
		encoded, err := readPrivate(r.root, part.Name, 3<<20)
		if err != nil {
			return 0, accountexport.ErrUnavailable
		}
		plain, err := r.store.cipher.open(r.scope, "ARTIFACT_PART", part.Name, encoded)
		if err != nil || int64(len(plain)) != part.Length {
			return 0, accountexport.ErrUnavailable
		}
		r.index++
		r.buffer = plain
	}
	count := copy(destination, r.buffer)
	clear(r.buffer[:count])
	r.buffer = r.buffer[count:]
	return count, nil
}

func (r *archiveReader) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	clear(r.buffer)
	r.buffer = nil
	err := r.root.Close()
	if r.unlock != nil {
		r.unlock()
		r.unlock = nil
	}
	return err
}
