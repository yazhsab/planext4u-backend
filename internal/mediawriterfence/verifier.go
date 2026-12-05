//go:build linux || darwin

package mediawriterfence

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const maxFileBytes = 8 << 10

// Verifier pins the exact attestation bytes and file identity for a single
// recovery attempt. A new attempt, proof, or replacement needs a fresh Open.
type Verifier struct {
	path       string
	file       os.FileInfo
	fileSHA256 [sha256.Size]byte
	attemptSHA string
	leaseUntil time.Time
	issuedAt   time.Time
	expiresAt  time.Time
	clock      func() time.Time
}

// Open authenticates one private, bounded, canonical attestation with an
// independently pinned Ed25519 key. expected and leaseUntil must come from
// trusted deployment, pinned journal and current owner-lease facts.
func Open(ctx context.Context, path string, key ed25519.PublicKey, expected Scope, attemptSHA256 string, leaseUntil time.Time, clock func() time.Time) (*Verifier, error) {
	if ctx == nil || !canonicalPath(path) || len(key) != ed25519.PublicKeySize || bytes.Equal(key, make([]byte, ed25519.PublicKeySize)) ||
		!expected.Valid() || !validDigest(attemptSHA256) || !utcTime(leaseUntil.UTC()) || clock == nil {
		return nil, ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	body, info, err := readAttestation(path)
	if err != nil {
		return nil, err
	}
	var envelope Envelope
	if json.Unmarshal(body, &envelope) != nil {
		return nil, ErrUnauthorized
	}
	encoded, err := json.Marshal(envelope)
	if err != nil || !bytes.Equal(body, encoded) || envelope.Attestation.Scope != expected {
		return nil, ErrUnauthorized
	}
	message, err := envelope.Attestation.SigningBytes()
	signature, sigErr := hex.DecodeString(envelope.Signature)
	if err != nil || sigErr != nil || len(signature) != ed25519.SignatureSize || envelope.Signature != hex.EncodeToString(signature) ||
		!ed25519.Verify(key, message, signature) {
		return nil, ErrUnauthorized
	}
	a := envelope.Attestation
	v := &Verifier{
		path: path, file: info, fileSHA256: sha256.Sum256(body), attemptSHA: attemptSHA256,
		leaseUntil: leaseUntil, issuedAt: a.IssuedAt, expiresAt: a.ExpiresAt, clock: clock,
	}
	if err := v.checkWindow(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return v, nil
}

// Check must run immediately before provider dispatch, after the held owner
// transaction has revalidated the exact lease. It rejects changed files,
// expired evidence and any different or extended lease attempt.
func (v *Verifier) Check(ctx context.Context, currentAttemptSHA256 string, currentLeaseUntil time.Time) error {
	if v == nil || v.clock == nil || ctx == nil {
		return ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if v.attemptSHA != currentAttemptSHA256 || !v.leaseUntil.Equal(currentLeaseUntil) {
		return ErrUnauthorized
	}
	body, info, err := readAttestation(v.path)
	if err != nil {
		return err
	}
	if !os.SameFile(v.file, info) || !v.file.ModTime().Equal(info.ModTime()) || v.file.Mode() != info.Mode() ||
		v.fileSHA256 != sha256.Sum256(body) {
		return ErrReplaced
	}
	if err := v.checkWindow(); err != nil {
		return err
	}
	return ctx.Err()
}

func (v *Verifier) checkWindow() error {
	now := v.clock().UTC()
	if !utcTime(now) || now.Before(v.issuedAt) ||
		!v.expiresAt.After(now.Add(DispatchMargin)) || !v.leaseUntil.After(now.Add(DispatchMargin)) {
		return ErrStale
	}
	return nil
}

func canonicalPath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path
}

func privateRegular(info os.FileInfo) bool {
	return info.Mode().IsRegular() && (info.Mode().Perm() == 0o400 || info.Mode().Perm() == 0o600)
}

func readAttestation(path string) ([]byte, os.FileInfo, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		return nil, nil, ErrUnavailable
	}
	before, err := os.Lstat(path)
	if err != nil || !privateRegular(before) || before.Size() <= 0 || before.Size() > maxFileBytes {
		return nil, nil, ErrUnavailable
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, ErrUnavailable
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !privateRegular(opened) || !os.SameFile(before, opened) || before.Size() != opened.Size() {
		return nil, nil, ErrReplaced
	}
	data, err := io.ReadAll(io.LimitReader(file, maxFileBytes+1))
	if err != nil || int64(len(data)) != opened.Size() {
		return nil, nil, ErrUnavailable
	}
	after, err := os.Lstat(path)
	if err != nil || !privateRegular(after) || !os.SameFile(opened, after) || opened.Size() != after.Size() || !opened.ModTime().Equal(after.ModTime()) {
		return nil, nil, ErrReplaced
	}
	return data, opened, nil
}
