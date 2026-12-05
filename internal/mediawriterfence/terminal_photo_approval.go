//go:build linux || darwin

package mediawriterfence

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"
)

// TerminalPhotoErasureApproval reviews the exact inventory and signed writer
// fence. It is separate from checkpoint authority and bound-photo recovery.
type TerminalPhotoErasureApproval struct {
	ApprovalID             string             `json:"approval_id"`
	Scope                  TerminalPhotoScope `json:"scope"`
	VersionInventorySHA256 string             `json:"version_inventory_sha256"`
	WriterFenceSHA256      string             `json:"writer_fence_sha256"`
	IssuedAt               time.Time          `json:"issued_at"`
	ExpiresAt              time.Time          `json:"expires_at"`
}

type TerminalPhotoErasureEnvelope struct {
	Approval  TerminalPhotoErasureApproval `json:"approval"`
	Signature string                       `json:"signature"`
}

func (a TerminalPhotoErasureApproval) SigningBytes() ([]byte, error) {
	if !canonicalID(a.ApprovalID) || !a.Scope.Valid() ||
		!validDigest(a.VersionInventorySHA256) || !validDigest(a.WriterFenceSHA256) ||
		!utcTime(a.IssuedAt) || !utcTime(a.ExpiresAt) ||
		a.ExpiresAt.Sub(a.IssuedAt) <= DispatchMargin || a.ExpiresAt.Sub(a.IssuedAt) > MaxLifetime {
		return nil, ErrInvalid
	}
	body, err := json.Marshal(a)
	if err != nil {
		return nil, ErrInvalid
	}
	return append([]byte("p4u-media-terminal-photo-version-erasure-approval-v1\n"), body...), nil
}

type TerminalPhotoErasureReview struct {
	Approval       TerminalPhotoErasureApproval
	EnvelopeSHA256 string
	verifier       *Verifier
	fence          *TerminalPhotoFence
}

// Check pins both reviewed bytes and the writer fence to the same attempt.
func (r *TerminalPhotoErasureReview) Check(ctx context.Context) error {
	if r == nil || r.verifier == nil {
		return ErrInvalid
	}
	if err := r.fence.Check(ctx); err != nil {
		return err
	}
	return r.verifier.Check(ctx, r.Approval.VersionInventorySHA256, r.verifier.leaseUntil)
}

func OpenTerminalPhotoErasureReview(ctx context.Context, path string, key ed25519.PublicKey,
	fence *TerminalPhotoFence, inventorySHA256 string) (*TerminalPhotoErasureReview, error) {
	if ctx == nil || !canonicalPath(path) || len(key) != ed25519.PublicKeySize ||
		bytes.Equal(key, make([]byte, ed25519.PublicKeySize)) ||
		!validDigest(inventorySHA256) || fence == nil || fence.verifier == nil {
		return nil, ErrInvalid
	}
	if bytes.Equal(key, fence.issuer[:]) ||
		bytes.Equal(ed25519.NewKeyFromSeed(key).Public().(ed25519.PublicKey), fence.issuer[:]) ||
		bytes.Equal(ed25519.NewKeyFromSeed(fence.issuer[:]).Public().(ed25519.PublicKey), key) {
		return nil, ErrUnauthorized
	}
	if err := fence.Check(ctx); err != nil {
		return nil, err
	}
	body, info, err := readAttestation(path)
	if err != nil {
		return nil, err
	}
	var envelope TerminalPhotoErasureEnvelope
	if json.Unmarshal(body, &envelope) != nil {
		return nil, ErrUnauthorized
	}
	a := envelope.Approval
	encoded, err := json.Marshal(envelope)
	if err != nil || !bytes.Equal(body, encoded) || a.Scope != fence.scope ||
		a.VersionInventorySHA256 != inventorySHA256 ||
		a.WriterFenceSHA256 != hex.EncodeToString(fence.verifier.fileSHA256[:]) ||
		a.IssuedAt.Before(fence.verifier.issuedAt) || a.ExpiresAt.After(fence.verifier.expiresAt) {
		return nil, ErrUnauthorized
	}
	message, err := a.SigningBytes()
	signature, sigErr := hex.DecodeString(envelope.Signature)
	if err != nil || sigErr != nil || len(signature) != ed25519.SignatureSize ||
		envelope.Signature != hex.EncodeToString(signature) || !ed25519.Verify(key, message, signature) {
		return nil, ErrUnauthorized
	}
	sum := sha256.Sum256(body)
	v := &Verifier{path: path, file: info, fileSHA256: sum, attemptSHA: inventorySHA256,
		leaseUntil: fence.verifier.leaseUntil, issuedAt: a.IssuedAt, expiresAt: a.ExpiresAt, clock: fence.verifier.clock}
	review := &TerminalPhotoErasureReview{Approval: a, EnvelopeSHA256: hex.EncodeToString(sum[:]), verifier: v, fence: fence}
	if err := review.Check(ctx); err != nil {
		return nil, err
	}
	return review, nil
}
