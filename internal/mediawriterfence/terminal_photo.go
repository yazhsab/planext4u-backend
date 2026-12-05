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

// TerminalPhotoScope binds inspection to two keys of an independently pinned
// terminal grant. It never substitutes for an approved recovery receipt.
type TerminalPhotoScope struct {
	TenantID                 string `json:"tenant_id"`
	Country                  string `json:"country"`
	NamespaceID              string `json:"namespace_id"`
	RestoreID                string `json:"restore_id"`
	CheckpointSHA256         string `json:"checkpoint_sha256"`
	ProviderBindingSHA256    string `json:"provider_binding_sha256"`
	BucketPolicySHA256       string `json:"bucket_policy_sha256"`
	TerminalEvidenceSHA256   string `json:"terminal_evidence_sha256"`
	OriginalObjectKeySHA256  string `json:"original_object_key_sha256"`
	ProcessedObjectKeySHA256 string `json:"processed_object_key_sha256"`
	UploadRoleARN            string `json:"upload_role_arn"`
	ProcessorRoleARN         string `json:"processor_role_arn"`
	ErasureRoleARN           string `json:"erasure_role_arn"`
	RecoveryRoleARN          string `json:"recovery_role_arn"`
	DrainSeconds             int    `json:"drain_seconds"`
}

func (s TerminalPhotoScope) Valid() bool {
	if s.Country != "IN" || !canonicalID(s.TenantID) || !canonicalID(s.NamespaceID) || !canonicalID(s.RestoreID) ||
		s.DrainSeconds < 1 || s.DrainSeconds > 86400 || s.OriginalObjectKeySHA256 == s.ProcessedObjectKeySHA256 {
		return false
	}
	for _, digest := range []string{s.CheckpointSHA256, s.ProviderBindingSHA256, s.BucketPolicySHA256,
		s.TerminalEvidenceSHA256, s.OriginalObjectKeySHA256, s.ProcessedObjectKeySHA256} {
		if !validDigest(digest) {
			return false
		}
	}
	seen := make(map[string]bool, 4)
	upload := rolePattern.FindStringSubmatch(s.UploadRoleARN)
	if len(upload) == 0 {
		return false
	}
	for _, role := range []string{s.UploadRoleARN, s.ProcessorRoleARN, s.ErasureRoleARN, s.RecoveryRoleARN} {
		parts := rolePattern.FindStringSubmatch(role)
		if len(parts) == 0 || seen[role] || parts[1] != upload[1] || parts[2] != upload[2] {
			return false
		}
		seen[role] = true
	}
	return true
}

type TerminalPhotoAttestation struct {
	Scope               TerminalPhotoScope `json:"scope"`
	FenceActivatedAt    time.Time          `json:"fence_activated_at"`
	DrainedAt           time.Time          `json:"drained_at"`
	IssuedAt            time.Time          `json:"issued_at"`
	ExpiresAt           time.Time          `json:"expires_at"`
	PriorWritersDrained bool               `json:"prior_writers_drained"`
	ConfigurationLocked bool               `json:"configuration_locked"`
}

func (a TerminalPhotoAttestation) SigningBytes() ([]byte, error) {
	if !a.Scope.Valid() || !a.PriorWritersDrained || !a.ConfigurationLocked ||
		!validFenceTimes(a.FenceActivatedAt, a.DrainedAt, a.IssuedAt, a.ExpiresAt, a.Scope.DrainSeconds) {
		return nil, ErrInvalid
	}
	body, err := json.Marshal(a)
	if err != nil {
		return nil, ErrInvalid
	}
	return append([]byte("p4u-media-terminal-photo-inspection-fence-v1\n"), body...), nil
}

type TerminalPhotoEnvelope struct {
	Attestation TerminalPhotoAttestation `json:"attestation"`
	Signature   string                   `json:"signature"`
}

// TerminalPhotoFence is a verified terminal grant fence for one owner
// transaction. Preserve its scope and signed file identity for review.
type TerminalPhotoFence struct {
	scope    TerminalPhotoScope
	issuer   [ed25519.PublicKeySize]byte
	verifier *Verifier
}

func (f *TerminalPhotoFence) Check(ctx context.Context) error {
	if f == nil || f.verifier == nil {
		return ErrInvalid
	}
	return f.verifier.Check(ctx, f.scope.TerminalEvidenceSHA256, f.verifier.leaseUntil)
}

// OpenTerminalPhoto pins the canonical independently signed inspection fence
// for the bounded owner transaction. It provides no mutation authority.
func OpenTerminalPhoto(ctx context.Context, path string, key ed25519.PublicKey, expected TerminalPhotoScope,
	closedAt, grantExpiresAt, until time.Time, clock func() time.Time) (*TerminalPhotoFence, error) {
	if ctx == nil || !canonicalPath(path) || len(key) != ed25519.PublicKeySize || bytes.Equal(key, make([]byte, ed25519.PublicKeySize)) ||
		!expected.Valid() || !utcTime(closedAt) || !utcTime(grantExpiresAt) || !utcTime(until.UTC()) || clock == nil {
		return nil, ErrInvalid
	}
	body, info, err := readAttestation(path)
	if err != nil {
		return nil, err
	}
	var envelope TerminalPhotoEnvelope
	if json.Unmarshal(body, &envelope) != nil || envelope.Attestation.Scope != expected {
		return nil, ErrUnauthorized
	}
	encoded, err := json.Marshal(envelope)
	if err != nil || !bytes.Equal(body, encoded) {
		return nil, ErrUnauthorized
	}
	a := envelope.Attestation
	if a.DrainedAt.Before(closedAt) || a.DrainedAt.Before(grantExpiresAt) {
		return nil, ErrUnauthorized
	}
	message, err := a.SigningBytes()
	sig, sigErr := hex.DecodeString(envelope.Signature)
	if err != nil || sigErr != nil || envelope.Signature != hex.EncodeToString(sig) || !ed25519.Verify(key, message, sig) {
		return nil, ErrUnauthorized
	}
	v := &Verifier{path: path, file: info, fileSHA256: sha256.Sum256(body), attemptSHA: expected.TerminalEvidenceSHA256,
		leaseUntil: until, issuedAt: a.IssuedAt, expiresAt: a.ExpiresAt, clock: clock}
	if err := v.checkWindow(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &TerminalPhotoFence{scope: expected, issuer: [ed25519.PublicKeySize]byte(key), verifier: v}, nil
}
