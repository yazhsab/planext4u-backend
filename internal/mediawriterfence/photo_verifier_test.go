//go:build linux || darwin

package mediawriterfence

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func photoFenceFixture(t *testing.T) (*fenceFixture, PhotoAttestation) {
	t.Helper()
	f := newFenceFixture(t)
	a := f.claim
	return f, PhotoAttestation{Scope: PhotoScope{Scope: f.scope, Cohort: PhotoRecoveryCohort,
		ProcessorRoleARN: "arn:aws:iam::123456789012:role/synthetic-processor", ProcessedObjectKeySHA256: strings.Repeat("b", 64)},
		FenceActivatedAt: a.FenceActivatedAt, DrainedAt: a.DrainedAt, IssuedAt: a.IssuedAt, ExpiresAt: a.ExpiresAt,
		PriorWritersDrained: true, ConfigurationLocked: true}
}

func photoEnvelopeBytes(t *testing.T, a PhotoAttestation, key ed25519.PrivateKey) []byte {
	t.Helper()
	message, err := a.SigningBytes()
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(PhotoEnvelope{Attestation: a, Signature: hex.EncodeToString(ed25519.Sign(key, message))})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestPhotoFenceAuthenticatesBothKeysAndFourWriters(t *testing.T) {
	f, a := photoFenceFixture(t)
	body := photoEnvelopeBytes(t, a, f.key)
	writeFence(t, f.path, body)
	lease := f.now.Add(90 * time.Second)
	v, err := OpenPhoto(t.Context(), f.path, f.key.Public().(ed25519.PublicKey), a.Scope, syntheticAttempt, lease, func() time.Time { return f.now })
	if err != nil || v.Check(t.Context(), syntheticAttempt, lease) != nil {
		t.Fatal("exact photo evidence was rejected", err)
	}
	if err := v.Check(t.Context(), replacementAttempt, lease); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("photo evidence escaped its exact current attempt", err)
	}
	if err := v.Check(t.Context(), syntheticAttempt, lease.Add(time.Minute)); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("photo verifier extended a lease", err)
	}
	if err := os.WriteFile(f.path+".new", body, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f.path+".new", f.path); err != nil {
		t.Fatal(err)
	}
	if err := v.Check(t.Context(), syntheticAttempt, lease); !errors.Is(err, ErrReplaced) {
		t.Fatal("photo verifier accepted a replaced evidence file", err)
	}
}

func TestPhotoFenceCannotCrossLegacySignatureProtocol(t *testing.T) {
	f, photo := photoFenceFixture(t)
	lease := f.now.Add(90 * time.Second)
	key := f.key.Public().(ed25519.PublicKey)
	writeFence(t, f.path, signedBody(t, f.claim, f.key))
	if _, err := OpenPhoto(t.Context(), f.path, key, photo.Scope, syntheticAttempt, lease, func() time.Time { return f.now }); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("signature attestation admitted photo recovery", err)
	}
	writeFence(t, f.path, photoEnvelopeBytes(t, photo, f.key))
	if _, err := Open(t.Context(), f.path, key, photo.Scope.Scope, syntheticAttempt, lease, func() time.Time { return f.now }); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("photo attestation admitted signature recovery", err)
	}
	// Even a canonical photo envelope signed with the legacy domain is invalid.
	raw, err := json.Marshal(photo)
	if err != nil {
		t.Fatal(err)
	}
	wrong := ed25519.Sign(f.key, append([]byte("p4u-media-provider-writer-fence-v1\n"), raw...))
	body, _ := json.Marshal(PhotoEnvelope{Attestation: photo, Signature: hex.EncodeToString(wrong)})
	writeFence(t, f.path, body)
	if _, err := OpenPhoto(t.Context(), f.path, key, photo.Scope, syntheticAttempt, lease, func() time.Time { return f.now }); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("legacy signing domain authenticated photo evidence", err)
	}
}

func TestPhotoFenceRejectsChangedTwoObjectScope(t *testing.T) {
	for label, change := range map[string]func(*PhotoScope){
		"original key":        func(s *PhotoScope) { s.ObjectKeySHA256 = strings.Repeat("c", 64) },
		"processed key":       func(s *PhotoScope) { s.ProcessedObjectKeySHA256 = strings.Repeat("c", 64) },
		"processor":           func(s *PhotoScope) { s.ProcessorRoleARN += "-other" },
		"uploader":            func(s *PhotoScope) { s.UploadRoleARN += "-other" },
		"eraser":              func(s *PhotoScope) { s.WorkerRoleARN += "-other" },
		"recovery":            func(s *PhotoScope) { s.RecoveryRoleARN += "-other" },
		"both-bucket policy":  func(s *PhotoScope) { s.BucketPolicySHA256 = strings.Repeat("c", 64) },
		"both-bucket binding": func(s *PhotoScope) { s.ProviderBindingSHA256 = strings.Repeat("c", 64) },
		"original receipt":    func(s *PhotoScope) { s.OriginalPendingSHA256 = strings.Repeat("c", 64) },
		"fresh receipt":       func(s *PhotoScope) { s.PendingSHA256 = strings.Repeat("c", 64) },
		"incident":            func(s *PhotoScope) { s.RestoreID = "19f236ce-470e-47ac-ac52-70ed9cb60058" },
	} {
		t.Run(label, func(t *testing.T) {
			f, a := photoFenceFixture(t)
			expected := a.Scope
			change(&a.Scope)
			writeFence(t, f.path, photoEnvelopeBytes(t, a, f.key))
			if _, err := OpenPhoto(t.Context(), f.path, f.key.Public().(ed25519.PublicKey), expected, syntheticAttempt, f.now.Add(time.Minute), func() time.Time { return f.now }); !errors.Is(err, ErrUnauthorized) {
				t.Fatal("changed signed photo scope was accepted", err)
			}
		})
	}
}

func TestPhotoFenceRejectsForeignOrIncompleteScope(t *testing.T) {
	_, a := photoFenceFixture(t)
	for name, change := range map[string]func(*PhotoScope){
		"foreign launch":        func(s *PhotoScope) { s.Country = "NG" },
		"signature cohort":      func(s *PhotoScope) { s.Cohort = "UNUSED_DELIVERY_SIGNATURE" },
		"missing cohort":        func(s *PhotoScope) { s.Cohort = "" },
		"same key":              func(s *PhotoScope) { s.ProcessedObjectKeySHA256 = s.ObjectKeySHA256 },
		"missing processed key": func(s *PhotoScope) { s.ProcessedObjectKeySHA256 = "" },
		"missing processor":     func(s *PhotoScope) { s.ProcessorRoleARN = "" },
		"reused uploader":       func(s *PhotoScope) { s.ProcessorRoleARN = s.UploadRoleARN },
		"reused eraser":         func(s *PhotoScope) { s.ProcessorRoleARN = s.WorkerRoleARN },
		"reused recovery":       func(s *PhotoScope) { s.ProcessorRoleARN = s.RecoveryRoleARN },
		"foreign account":       func(s *PhotoScope) { s.ProcessorRoleARN = "arn:aws:iam::999999999999:role/foreign" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := a
			change(&bad.Scope)
			if bad.Scope.Valid() {
				t.Fatal("incomplete photo fence scope was accepted")
			}
			if _, err := bad.SigningBytes(); !errors.Is(err, ErrInvalid) {
				t.Fatal("invalid photo fence could be issued", err)
			}
		})
	}
}

func TestPhotoFenceRequiresLiveIndependentEvidenceAndDispatchMargin(t *testing.T) {
	f, a := photoFenceFixture(t)
	writeFence(t, f.path, photoEnvelopeBytes(t, a, f.key))
	lease := f.now.Add(90 * time.Second)
	key := f.key.Public().(ed25519.PublicKey)
	if _, err := OpenPhoto(t.Context(), f.path, testSigningKey(19).Public().(ed25519.PublicKey), a.Scope, syntheticAttempt, lease, func() time.Time { return f.now }); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("untrusted photo fence issuer accepted", err)
	}
	v, err := OpenPhoto(t.Context(), f.path, key, a.Scope, syntheticAttempt, lease, func() time.Time { return f.now })
	if err != nil {
		t.Fatal(err)
	}
	f.now = lease.Add(-DispatchMargin)
	if err := v.Check(t.Context(), syntheticAttempt, lease); !errors.Is(err, ErrStale) {
		t.Fatal("photo lease without dispatch margin accepted", err)
	}
	for _, fault := range []string{"drain", "unlocked", "short-drain"} {
		bad := a
		switch fault {
		case "drain":
			bad.PriorWritersDrained = false
		case "unlocked":
			bad.ConfigurationLocked = false
		case "short-drain":
			bad.DrainedAt = bad.FenceActivatedAt.Add(time.Second)
		}
		if _, err := bad.SigningBytes(); !errors.Is(err, ErrInvalid) {
			t.Fatal("incomplete two-bucket drain/configuration evidence accepted", fault, err)
		}
	}
}
