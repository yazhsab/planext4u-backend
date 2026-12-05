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

// PhotoHistoryApproval is signed by a separate review authority after it
// reviews the exact private inventory. It confers no writer-fence authority.
type PhotoHistoryApproval struct {
	ApprovalID             string     `json:"approval_id"`
	Scope                  PhotoScope `json:"scope"`
	VersionInventorySHA256 string     `json:"version_inventory_sha256"`
	IssuedAt               time.Time  `json:"issued_at"`
	ExpiresAt              time.Time  `json:"expires_at"`
}

type PhotoHistoryEnvelope struct {
	Approval  PhotoHistoryApproval `json:"approval"`
	Signature string               `json:"signature"`
}

func (a PhotoHistoryApproval) SigningBytes() ([]byte, error) {
	if !canonicalID(a.ApprovalID) || !a.Scope.Valid() || !validDigest(a.VersionInventorySHA256) ||
		!utcTime(a.IssuedAt) || !utcTime(a.ExpiresAt) || a.ExpiresAt.Sub(a.IssuedAt) <= DispatchMargin ||
		a.ExpiresAt.Sub(a.IssuedAt) > MaxLifetime {
		return nil, ErrInvalid
	}
	body, err := json.Marshal(a)
	if err != nil {
		return nil, ErrInvalid
	}
	return append([]byte("p4u-media-photo-historical-inventory-approval-v1\n"), body...), nil
}

// OpenPhotoHistoryApproval pins the exact signed review for this owner
// attempt. The independent writer fence must also be held and checked.
func OpenPhotoHistoryApproval(ctx context.Context, path string, key ed25519.PublicKey, expected PhotoScope,
	inventorySHA256, attemptSHA256 string, authorizedAt, leaseUntil time.Time, clock func() time.Time) (*Verifier, error) {
	if ctx == nil || !canonicalPath(path) || len(key) != ed25519.PublicKeySize || bytes.Equal(key, make([]byte, ed25519.PublicKeySize)) ||
		!expected.Valid() || !validDigest(inventorySHA256) || !validDigest(attemptSHA256) || !utcTime(authorizedAt.UTC()) ||
		!utcTime(leaseUntil.UTC()) || clock == nil {
		return nil, ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	body, info, err := readAttestation(path)
	if err != nil {
		return nil, err
	}
	var envelope PhotoHistoryEnvelope
	if json.Unmarshal(body, &envelope) != nil {
		return nil, ErrUnauthorized
	}
	a := envelope.Approval
	encoded, err := json.Marshal(envelope)
	if err != nil || !bytes.Equal(body, encoded) || a.Scope != expected || a.VersionInventorySHA256 != inventorySHA256 ||
		a.IssuedAt.Before(authorizedAt) {
		return nil, ErrUnauthorized
	}
	message, err := a.SigningBytes()
	signature, sigErr := hex.DecodeString(envelope.Signature)
	if err != nil || sigErr != nil || len(signature) != ed25519.SignatureSize || envelope.Signature != hex.EncodeToString(signature) ||
		!ed25519.Verify(key, message, signature) {
		return nil, ErrUnauthorized
	}
	v := &Verifier{path: path, file: info, fileSHA256: sha256.Sum256(body), attemptSHA: attemptSHA256,
		leaseUntil: leaseUntil, issuedAt: a.IssuedAt, expiresAt: a.ExpiresAt, clock: clock}
	if err := v.checkWindow(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return v, nil
}
