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

// LegacyTerminalPhotoScope fixes the owner record and the independently
// archived deployment history for a grant without a stored storage binding.
type LegacyTerminalPhotoScope struct {
	TenantID             string    `json:"tenant_id"`
	Country              string    `json:"country"`
	NamespaceID          string    `json:"namespace_id"`
	RestoreID            string    `json:"restore_id"`
	CheckpointSHA256     string    `json:"checkpoint_sha256"`
	StorageBindingSHA256 string    `json:"storage_binding_sha256"`
	ArchiveSHA256        string    `json:"archive_sha256"`
	OwnerEvidenceSHA256  string    `json:"owner_evidence_sha256"`
	RootKeySHA256        string    `json:"root_key_sha256"`
	ProcessedKeySHA256   string    `json:"processed_key_sha256,omitempty"`
	GrantCreatedAt       time.Time `json:"grant_created_at"`
	RetainedAt           time.Time `json:"retained_at"`
	CutoffAt             time.Time `json:"cutoff_at"`
	DrainSeconds         int       `json:"drain_seconds"`
}

func (s LegacyTerminalPhotoScope) Valid() bool {
	if s.Country != "IN" || !canonicalID(s.TenantID) || !canonicalID(s.NamespaceID) || !canonicalID(s.RestoreID) ||
		!utcTime(s.GrantCreatedAt) || !utcTime(s.RetainedAt) || !utcTime(s.CutoffAt) ||
		!s.RetainedAt.After(s.GrantCreatedAt) || s.CutoffAt.Before(s.RetainedAt) ||
		s.DrainSeconds < 1 || s.DrainSeconds > 86400 || s.RootKeySHA256 == s.ProcessedKeySHA256 ||
		s.ProcessedKeySHA256 != "" && !validDigest(s.ProcessedKeySHA256) {
		return false
	}
	for _, digest := range []string{s.CheckpointSHA256, s.StorageBindingSHA256, s.ArchiveSHA256,
		s.OwnerEvidenceSHA256, s.RootKeySHA256} {
		if !validDigest(digest) {
			return false
		}
	}
	return true
}

type LegacyTerminalPhotoAttestation struct {
	Scope                  LegacyTerminalPhotoScope `json:"scope"`
	CoverageStartedAt      time.Time                `json:"coverage_started_at"`
	CoverageThrough        time.Time                `json:"coverage_through"`
	FenceActivatedAt       time.Time                `json:"fence_activated_at"`
	DrainedAt              time.Time                `json:"drained_at"`
	IssuedAt               time.Time                `json:"issued_at"`
	ExpiresAt              time.Time                `json:"expires_at"`
	CompleteStorageHistory bool                     `json:"complete_storage_history"`
	PriorWritersDrained    bool                     `json:"prior_writers_drained"`
	ConfigurationLocked    bool                     `json:"configuration_locked"`
}

func (a LegacyTerminalPhotoAttestation) SigningBytes() ([]byte, error) {
	if !a.Scope.Valid() || !a.CompleteStorageHistory || !a.PriorWritersDrained || !a.ConfigurationLocked ||
		!utcTime(a.CoverageStartedAt) || !utcTime(a.CoverageThrough) || a.CoverageStartedAt.After(a.Scope.GrantCreatedAt) ||
		a.CoverageThrough.Before(a.Scope.CutoffAt) || a.CoverageThrough.Before(a.FenceActivatedAt) ||
		a.CoverageThrough.After(a.IssuedAt) || a.DrainedAt.Before(a.Scope.CutoffAt) ||
		!validFenceTimes(a.FenceActivatedAt, a.DrainedAt, a.IssuedAt, a.ExpiresAt, a.Scope.DrainSeconds) {
		return nil, ErrInvalid
	}
	body, err := json.Marshal(a)
	if err != nil {
		return nil, ErrInvalid
	}
	return append([]byte("p4u-media-legacy-terminal-photo-provenance-v1\n"), body...), nil
}

type LegacyTerminalPhotoEnvelope struct {
	Attestation LegacyTerminalPhotoAttestation `json:"attestation"`
	Signature   string                         `json:"signature"`
}

// OpenLegacyTerminalPhoto authenticates the archive statement and current
// writer fence. The returned check pins both for the bounded read.
func OpenLegacyTerminalPhoto(ctx context.Context, path string, key ed25519.PublicKey, expected LegacyTerminalPhotoScope,
	until time.Time, clock func() time.Time) (LegacyTerminalPhotoEnvelope, func(context.Context) error, error) {
	var envelope LegacyTerminalPhotoEnvelope
	if ctx == nil || !canonicalPath(path) || len(key) != ed25519.PublicKeySize ||
		bytes.Equal(key, make([]byte, ed25519.PublicKeySize)) || !expected.Valid() || !utcTime(until.UTC()) || clock == nil {
		return envelope, nil, ErrInvalid
	}
	body, info, err := readAttestation(path)
	if err != nil {
		return envelope, nil, err
	}
	if json.Unmarshal(body, &envelope) != nil || envelope.Attestation.Scope != expected {
		return LegacyTerminalPhotoEnvelope{}, nil, ErrUnauthorized
	}
	encoded, err := json.Marshal(envelope)
	if err != nil || !bytes.Equal(body, encoded) {
		return LegacyTerminalPhotoEnvelope{}, nil, ErrUnauthorized
	}
	a := envelope.Attestation
	message, err := a.SigningBytes()
	sig, sigErr := hex.DecodeString(envelope.Signature)
	if err != nil || sigErr != nil || envelope.Signature != hex.EncodeToString(sig) || !ed25519.Verify(key, message, sig) {
		return LegacyTerminalPhotoEnvelope{}, nil, ErrUnauthorized
	}
	v := &Verifier{path: path, file: info, fileSHA256: sha256.Sum256(body), attemptSHA: expected.OwnerEvidenceSHA256,
		leaseUntil: until, issuedAt: a.IssuedAt, expiresAt: a.ExpiresAt, clock: clock}
	if err := v.checkWindow(); err != nil {
		return LegacyTerminalPhotoEnvelope{}, nil, err
	}
	if err := ctx.Err(); err != nil {
		return LegacyTerminalPhotoEnvelope{}, nil, err
	}
	return envelope, func(ctx context.Context) error {
		return v.Check(ctx, expected.OwnerEvidenceSHA256, until)
	}, nil
}
