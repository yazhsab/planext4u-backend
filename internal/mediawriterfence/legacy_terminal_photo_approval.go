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

// LegacyTerminalPhotoErasureApproval binds independent review to a stable
// plan and the current signed archive and writer fence.
type LegacyTerminalPhotoErasureApproval struct {
	ApprovalID        string    `json:"approval_id"`
	PlanSHA256        string    `json:"plan_sha256"`
	WriterFenceSHA256 string    `json:"writer_fence_sha256"`
	IssuedAt          time.Time `json:"issued_at"`
	ExpiresAt         time.Time `json:"expires_at"`
}

type LegacyTerminalPhotoErasureEnvelope struct {
	Approval  LegacyTerminalPhotoErasureApproval `json:"approval"`
	Signature string                             `json:"signature"`
}

func (a LegacyTerminalPhotoErasureApproval) SigningBytes() ([]byte, error) {
	if !canonicalID(a.ApprovalID) || !validDigest(a.PlanSHA256) || !validDigest(a.WriterFenceSHA256) ||
		!utcTime(a.IssuedAt) || !utcTime(a.ExpiresAt) ||
		a.ExpiresAt.Sub(a.IssuedAt) <= DispatchMargin || a.ExpiresAt.Sub(a.IssuedAt) > MaxLifetime {
		return nil, ErrInvalid
	}
	body, err := json.Marshal(a)
	if err != nil {
		return nil, ErrInvalid
	}
	return append([]byte("p4u-media-legacy-terminal-photo-erasure-approval-v1\n"), body...), nil
}

// LegacyTerminalPhotoErasureReview pins the exact plan and both authorities
// for one bounded owner transaction.
type LegacyTerminalPhotoErasureReview struct {
	scope         LegacyTerminalPhotoScope
	fence         func(context.Context) error
	verifier      *Verifier
	writerTrust   string
	reviewerTrust string
	fenceSHA256   string
}

// WriterFenceSHA256 identifies the current approved fence.
func (r *LegacyTerminalPhotoErasureReview) WriterFenceSHA256() string { return r.fenceSHA256 }

func (r *LegacyTerminalPhotoErasureReview) Check(ctx context.Context, scope LegacyTerminalPhotoScope,
	plan, writerTrust, reviewerTrust string) error {
	if ctx == nil || r == nil || r.verifier == nil || r.scope != scope || r.writerTrust != writerTrust ||
		r.reviewerTrust != reviewerTrust || r.verifier.attemptSHA != plan {
		return ErrUnauthorized
	}
	if err := r.fence(ctx); err != nil {
		return err
	}
	return r.verifier.Check(ctx, plan, r.verifier.leaseUntil)
}

func OpenLegacyTerminalPhotoErasureReview(ctx context.Context, approvalPath string, reviewer ed25519.PublicKey,
	fencePath string, issuer ed25519.PublicKey, scope LegacyTerminalPhotoScope, plan string, until time.Time,
	clock func() time.Time) (*LegacyTerminalPhotoErasureReview, error) {
	if !canonicalPath(approvalPath) || !validDigest(plan) ||
		len(reviewer) != ed25519.PublicKeySize || len(issuer) != ed25519.PublicKeySize ||
		bytes.Equal(reviewer, make([]byte, ed25519.PublicKeySize)) {
		return nil, ErrInvalid
	}
	if bytes.Equal(reviewer, issuer) ||
		bytes.Equal(ed25519.NewKeyFromSeed(reviewer).Public().(ed25519.PublicKey), issuer) ||
		bytes.Equal(ed25519.NewKeyFromSeed(issuer).Public().(ed25519.PublicKey), reviewer) {
		return nil, ErrUnauthorized
	}
	fence, checkFence, err := OpenLegacyTerminalPhoto(ctx, fencePath, issuer, scope, until, clock)
	if err != nil {
		return nil, err
	}
	fenceBody, err := json.Marshal(fence)
	if err != nil {
		return nil, ErrInvalid
	}
	body, info, err := readAttestation(approvalPath)
	if err != nil {
		return nil, err
	}
	var envelope LegacyTerminalPhotoErasureEnvelope
	if json.Unmarshal(body, &envelope) != nil {
		return nil, ErrUnauthorized
	}
	a := envelope.Approval
	encoded, err := json.Marshal(envelope)
	fenceSHA := sha256.Sum256(fenceBody)
	if err != nil || !bytes.Equal(body, encoded) || a.PlanSHA256 != plan ||
		a.WriterFenceSHA256 != hex.EncodeToString(fenceSHA[:]) ||
		a.IssuedAt.Before(fence.Attestation.IssuedAt) || a.ExpiresAt.After(fence.Attestation.ExpiresAt) {
		return nil, ErrUnauthorized
	}
	message, err := a.SigningBytes()
	sig, sigErr := hex.DecodeString(envelope.Signature)
	if err != nil || sigErr != nil || envelope.Signature != hex.EncodeToString(sig) || !ed25519.Verify(reviewer, message, sig) {
		return nil, ErrUnauthorized
	}
	writerSHA, reviewerSHA := sha256.Sum256(issuer), sha256.Sum256(reviewer)
	review := &LegacyTerminalPhotoErasureReview{
		scope: scope, fence: checkFence,
		verifier: &Verifier{path: approvalPath, file: info, fileSHA256: sha256.Sum256(body), attemptSHA: plan,
			leaseUntil: until, issuedAt: a.IssuedAt, expiresAt: a.ExpiresAt, clock: clock},
		writerTrust: hex.EncodeToString(writerSHA[:]), reviewerTrust: hex.EncodeToString(reviewerSHA[:]),
		fenceSHA256: a.WriterFenceSHA256,
	}
	if err := review.Check(ctx, scope, plan, review.writerTrust, review.reviewerTrust); err != nil {
		return nil, err
	}
	return review, nil
}
