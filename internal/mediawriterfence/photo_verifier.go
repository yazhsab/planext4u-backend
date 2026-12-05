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

// PhotoVerifier uses the same pinned-file and bounded-dispatch checks as the
// signature verifier, after authenticating the separate two-object protocol.
type PhotoVerifier struct {
	verifier *Verifier
}

func OpenPhoto(ctx context.Context, path string, key ed25519.PublicKey, expected PhotoScope, attemptSHA256 string,
	leaseUntil time.Time, clock func() time.Time) (*PhotoVerifier, error) {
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
	var envelope PhotoEnvelope
	if json.Unmarshal(body, &envelope) != nil {
		return nil, ErrUnauthorized
	}
	encoded, err := json.Marshal(envelope)
	if err != nil || !bytes.Equal(body, encoded) || envelope.Attestation.Scope != expected {
		return nil, ErrUnauthorized
	}
	message, err := envelope.Attestation.SigningBytes()
	signature, sigErr := hex.DecodeString(envelope.Signature)
	if err != nil || sigErr != nil || len(signature) != ed25519.SignatureSize || envelope.Signature != hex.EncodeToString(signature) || !ed25519.Verify(key, message, signature) {
		return nil, ErrUnauthorized
	}
	a := envelope.Attestation
	v := &Verifier{path: path, file: info, fileSHA256: sha256.Sum256(body), attemptSHA: attemptSHA256,
		leaseUntil: leaseUntil, issuedAt: a.IssuedAt, expiresAt: a.ExpiresAt, clock: clock}
	if err := v.checkWindow(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &PhotoVerifier{verifier: v}, nil
}

func (v *PhotoVerifier) Check(ctx context.Context, attemptSHA256 string, leaseUntil time.Time) error {
	if v == nil || v.verifier == nil {
		return ErrInvalid
	}
	return v.verifier.Check(ctx, attemptSHA256, leaseUntil)
}
