//go:build linux || darwin

package mediawriterfence

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	syntheticAttempt   = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	replacementAttempt = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
)

type fenceFixture struct {
	now   time.Time
	scope Scope
	claim Attestation
	key   ed25519.PrivateKey
	path  string
}

func newFenceFixture(t *testing.T) *fenceFixture {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 6, 12, 30, 0, 0, time.UTC)
	scope := Scope{
		TenantID: "2b45a64b-9c62-469b-91a3-78fb0dc6efd0", Country: "IN", NamespaceID: "6ea99626-64f7-488d-b73e-b06de7714cb7",
		ProviderBindingSHA256: strings.Repeat("1", 64), BucketPolicySHA256: strings.Repeat("2", 64),
		UploadRoleARN:   "arn:aws:iam::123456789012:role/synthetic-upload",
		WorkerRoleARN:   "arn:aws:iam::123456789012:role/synthetic-worker",
		RecoveryRoleARN: "arn:aws:iam::123456789012:role/synthetic-recovery",
		RestoreID:       "39f236ce-470e-47ac-ac52-70ed9cb60058", SourceCheckpointSHA256: strings.Repeat("3", 64),
		SourceInventorySHA256: strings.Repeat("4", 64), PendingCheckpointSHA256: strings.Repeat("5", 64),
		ReservationSHA256: strings.Repeat("6", 64), AnchorSHA256: strings.Repeat("7", 64), ObjectKeySHA256: strings.Repeat("8", 64),
		OriginalPendingSHA256: strings.Repeat("9", 64), PendingSHA256: strings.Repeat("a", 64), DrainSeconds: 45,
	}
	claim := Attestation{Scope: scope, FenceActivatedAt: now.Add(-time.Minute), DrainedAt: now.Add(-15 * time.Second),
		IssuedAt: now, ExpiresAt: now.Add(3 * time.Minute), PriorWritersDrained: true, ConfigurationLocked: true}
	return &fenceFixture{now: now, scope: scope, claim: claim, key: testSigningKey(17), path: filepath.Join(dir, "writer-fence.json")}
}

func testSigningKey(value byte) ed25519.PrivateKey {
	var seed [ed25519.SeedSize]byte
	seed[0] = value
	return ed25519.NewKeyFromSeed(seed[:])
}

func signedBody(t *testing.T, claim Attestation, key ed25519.PrivateKey) []byte {
	t.Helper()
	data, err := claim.SigningBytes()
	if err != nil {
		t.Fatal(err)
	}
	return encodedEnvelope(t, claim, ed25519.Sign(key, data))
}

func encodedEnvelope(t *testing.T, claim Attestation, signature []byte) []byte {
	t.Helper()
	encoded, err := json.Marshal(Envelope{Attestation: claim, Signature: hex.EncodeToString(signature)})
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func writeFence(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *fenceFixture) open(ctx context.Context, lease time.Time) (*Verifier, error) {
	return Open(ctx, f.path, f.key.Public().(ed25519.PublicKey), f.scope, syntheticAttempt, lease, func() time.Time { return f.now })
}

func TestFenceExactDispatchAndLeaseRenewal(t *testing.T) {
	f := newFenceFixture(t)
	ctx := t.Context()
	body := signedBody(t, f.claim, f.key)
	writeFence(t, f.path, body)
	firstLease := f.now.Add(90 * time.Second)
	fence, err := f.open(ctx, firstLease)
	if err != nil || fence.Check(ctx, syntheticAttempt, firstLease) != nil {
		t.Fatalf("valid independent proof did not admit exact dispatch: %v", err)
	}
	if err := fence.Check(ctx, replacementAttempt, firstLease); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("changed lease attempt was accepted: %v", err)
	}
	if err := fence.Check(ctx, syntheticAttempt, firstLease.Add(time.Minute)); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("lease extension was accepted: %v", err)
	}
	f.now = firstLease.Add(time.Second)
	if err := fence.Check(ctx, syntheticAttempt, firstLease); !errors.Is(err, ErrStale) {
		t.Fatalf("expired lease carried old verifier forward: %v", err)
	}
	nextLease := f.now.Add(90 * time.Second)
	next, err := Open(ctx, f.path, f.key.Public().(ed25519.PublicKey), f.scope, replacementAttempt, nextLease, func() time.Time { return f.now })
	if err != nil || next.Check(ctx, replacementAttempt, nextLease) != nil {
		t.Fatalf("same signed durable proof could not authorize a fresh owner lease: %v", err)
	}
	if err := fence.Check(ctx, replacementAttempt, nextLease); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("old verifier accepted a new lease: %v", err)
	}
	f.now = f.claim.ExpiresAt.Add(-DispatchMargin)
	if err := next.Check(ctx, replacementAttempt, nextLease); !errors.Is(err, ErrStale) {
		t.Fatalf("proof without sufficient dispatch margin was accepted: %v", err)
	}
}

func TestFenceRejectsDifferentDurableScopeAndKey(t *testing.T) {
	for label, change := range map[string]func(*Scope){
		"provider":            func(s *Scope) { s.ProviderBindingSHA256 = strings.Repeat("b", 64) },
		"policy":              func(s *Scope) { s.BucketPolicySHA256 = strings.Repeat("b", 64) },
		"original object key": func(s *Scope) { s.ObjectKeySHA256 = strings.Repeat("b", 64) },
		"original anchor":     func(s *Scope) { s.AnchorSHA256 = strings.Repeat("b", 64) },
		"original receipt":    func(s *Scope) { s.OriginalPendingSHA256 = strings.Repeat("b", 64) },
		"fresh receipt":       func(s *Scope) { s.PendingSHA256 = strings.Repeat("b", 64) },
		"source checkpoint":   func(s *Scope) { s.SourceCheckpointSHA256 = strings.Repeat("b", 64) },
		"source inventory":    func(s *Scope) { s.SourceInventorySHA256 = strings.Repeat("b", 64) },
		"fresh checkpoint":    func(s *Scope) { s.PendingCheckpointSHA256 = strings.Repeat("b", 64) },
		"reservation":         func(s *Scope) { s.ReservationSHA256 = strings.Repeat("b", 64) },
		"jurisdiction":        func(s *Scope) { s.Country = "NG" },
		"tenant":              func(s *Scope) { s.TenantID = "19f236ce-470e-47ac-ac52-70ed9cb60058" },
		"namespace":           func(s *Scope) { s.NamespaceID = "19f236ce-470e-47ac-ac52-70ed9cb60058" },
		"restore incident":    func(s *Scope) { s.RestoreID = "19f236ce-470e-47ac-ac52-70ed9cb60058" },
		"upload role":         func(s *Scope) { s.UploadRoleARN += "-other" },
		"worker role":         func(s *Scope) { s.WorkerRoleARN += "-other" },
		"recovery role":       func(s *Scope) { s.RecoveryRoleARN += "-other" },
		"configured drain":    func(s *Scope) { s.DrainSeconds-- },
	} {
		t.Run(label, func(t *testing.T) {
			f := newFenceFixture(t)
			change(&f.claim.Scope)
			writeFence(t, f.path, signedBody(t, f.claim, f.key))
			if _, err := f.open(t.Context(), f.now.Add(time.Minute)); !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("different signed scope accepted: %v", err)
			}
		})
	}
	t.Run("wrong independently pinned public key", func(t *testing.T) {
		f := newFenceFixture(t)
		writeFence(t, f.path, signedBody(t, f.claim, testSigningKey(18)))
		if _, err := f.open(t.Context(), f.now.Add(time.Minute)); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("untrusted issuer accepted: %v", err)
		}
	})
	t.Run("reused or foreign role", func(t *testing.T) {
		f := newFenceFixture(t)
		for _, role := range []string{f.scope.UploadRoleARN, f.scope.WorkerRoleARN, "arn:aws:iam::012345678901:role/foreign"} {
			bad := f.scope
			bad.RecoveryRoleARN = role
			if bad.Valid() {
				t.Fatal("invalid recovery principal passed scope validation")
			}
		}
	})
}

func TestFenceRejectsNoDrainAndInvalidTimeEvenWhenSigned(t *testing.T) {
	for label, change := range map[string]func(*Attestation){
		"unconfirmed earlier writers":            func(a *Attestation) { a.PriorWritersDrained = false },
		"unlocked configuration":                 func(a *Attestation) { a.ConfigurationLocked = false },
		"drain shorter than trusted lower bound": func(a *Attestation) { a.DrainedAt = a.DrainedAt.Add(-time.Second) },
		"drain after issuance":                   func(a *Attestation) { a.DrainedAt = a.IssuedAt.Add(time.Second) },
		"expiry too distant":                     func(a *Attestation) { a.ExpiresAt = a.IssuedAt.Add(MaxLifetime + time.Second) },
		"offset timestamp":                       func(a *Attestation) { a.IssuedAt = a.IssuedAt.In(time.FixedZone("test", 60*60)) },
	} {
		t.Run(label, func(t *testing.T) {
			f := newFenceFixture(t)
			change(&f.claim)
			if _, err := f.claim.SigningBytes(); !errors.Is(err, ErrInvalid) {
				t.Fatalf("invalid authority claim was signable: %v", err)
			}
			// A dishonest signer can sign arbitrary bytes. Signature
			// verification alone must not authorize an invalid claim.
			claim, err := json.Marshal(f.claim)
			if err != nil {
				t.Fatal(err)
			}
			signature := ed25519.Sign(f.key, append([]byte("p4u-media-provider-writer-fence-v1\n"), claim...))
			writeFence(t, f.path, encodedEnvelope(t, f.claim, signature))
			if _, err := f.open(t.Context(), f.now.Add(time.Minute)); !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("invalid signed drain or time accepted: %v", err)
			}
		})
	}
	t.Run("future and stale window", func(t *testing.T) {
		f := newFenceFixture(t)
		f.claim.IssuedAt = f.now.Add(time.Second)
		writeFence(t, f.path, signedBody(t, f.claim, f.key))
		if _, err := f.open(t.Context(), f.now.Add(time.Minute)); !errors.Is(err, ErrStale) {
			t.Fatalf("future proof accepted: %v", err)
		}
		f.now = f.claim.ExpiresAt
		if _, err := f.open(t.Context(), f.now.Add(time.Minute)); !errors.Is(err, ErrStale) {
			t.Fatalf("expired proof accepted: %v", err)
		}
	})
	t.Run("lease at dispatch margin", func(t *testing.T) {
		f := newFenceFixture(t)
		writeFence(t, f.path, signedBody(t, f.claim, f.key))
		if _, err := f.open(t.Context(), f.now.Add(DispatchMargin)); !errors.Is(err, ErrStale) {
			t.Fatalf("lease margin boundary accepted: %v", err)
		}
	})
}

func TestFenceRejectsNoncanonicalFileAndSignature(t *testing.T) {
	for label, change := range map[string]func([]byte) []byte{
		"leading whitespace": func(body []byte) []byte { return append([]byte(" "), body...) },
		"trailing newline":   func(body []byte) []byte { return append(body, '\n') },
		"unknown field":      func(body []byte) []byte { return append([]byte(`{"extra":true,`), body[1:]...) },
		"duplicate field":    func(body []byte) []byte { return append([]byte(`{"signature":"not-canonical",`), body[1:]...) },
		"altered signature": func(body []byte) []byte {
			offset := len(body) - 3
			if body[offset] == '1' {
				body[offset] = '2'
			} else {
				body[offset] = '1'
			}
			return body
		},
		"uppercase signature": func(body []byte) []byte {
			start := strings.LastIndex(string(body), `"signature":"`) + len(`"signature":"`)
			return append(body[:start], []byte(strings.ToUpper(string(body[start:])))...)
		},
	} {
		t.Run(label, func(t *testing.T) {
			f := newFenceFixture(t)
			writeFence(t, f.path, change(signedBody(t, f.claim, f.key)))
			if _, err := f.open(t.Context(), f.now.Add(time.Minute)); !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("noncanonical or invalid attestation accepted: %v", err)
			}
		})
	}
	t.Run("unsafe file modes and aliases", func(t *testing.T) {
		f := newFenceFixture(t)
		body := signedBody(t, f.claim, f.key)
		writeFence(t, f.path, body)
		if err := os.Chmod(f.path, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := f.open(t.Context(), f.now.Add(time.Minute)); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("public proof file accepted: %v", err)
		}
		if err := os.Chmod(f.path, 0o400); err != nil {
			t.Fatal(err)
		}
		if _, err := f.open(t.Context(), f.now.Add(time.Minute)); err != nil {
			t.Fatalf("read-only fixture refused: %v", err)
		}
		alias := f.path + ".link"
		if err := os.Symlink(f.path, alias); err != nil {
			t.Fatal(err)
		}
		f.path = alias
		if _, err := f.open(t.Context(), f.now.Add(time.Minute)); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("symlink proof accepted: %v", err)
		}
		f.path = filepath.Join(filepath.Dir(alias), "pipe")
		if err := syscall.Mkfifo(f.path, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := f.open(t.Context(), f.now.Add(time.Minute)); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("nonregular proof accepted: %v", err)
		}
		f.path = filepath.Join(filepath.Dir(alias), "large")
		writeFence(t, f.path, make([]byte, maxFileBytes+1))
		if _, err := f.open(t.Context(), f.now.Add(time.Minute)); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("oversized proof accepted: %v", err)
		}
	})
}

func TestFenceRejectsFileReplacementAndCancellationAtDispatch(t *testing.T) {
	for _, mode := range []string{"same bytes new inode", "same bytes modified in place", "different signed content", "file removed"} {
		t.Run(mode, func(t *testing.T) {
			f := newFenceFixture(t)
			ctx := t.Context()
			body := signedBody(t, f.claim, f.key)
			writeFence(t, f.path, body)
			lease := f.now.Add(time.Minute)
			v, err := f.open(ctx, lease)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "same bytes new inode":
				writeFence(t, f.path+".new", body)
				if err := os.Rename(f.path+".new", f.path); err != nil {
					t.Fatal(err)
				}
			case "same bytes modified in place":
				info, err := os.Stat(f.path)
				if err != nil {
					t.Fatal(err)
				}
				changedAt := info.ModTime().Add(time.Second)
				if err := os.Chtimes(f.path, changedAt, changedAt); err != nil {
					t.Fatal(err)
				}
			case "different signed content":
				f.claim.ExpiresAt = f.claim.ExpiresAt.Add(time.Second)
				writeFence(t, f.path, signedBody(t, f.claim, f.key))
			case "file removed":
				if err := os.Remove(f.path); err != nil {
					t.Fatal(err)
				}
			}
			want := ErrReplaced
			if mode == "file removed" {
				want = ErrUnavailable
			}
			if err := v.Check(ctx, syntheticAttempt, lease); !errors.Is(err, want) {
				t.Fatalf("changed fence file accepted: %v", err)
			}
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			if err := v.Check(canceled, syntheticAttempt, lease); !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled dispatch accepted: %v", err)
			}
		})
	}
}
