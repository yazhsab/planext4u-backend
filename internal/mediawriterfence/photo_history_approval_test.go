//go:build linux || darwin

package mediawriterfence

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPhotoHistoryApprovalRequiresExactFreshReview(t *testing.T) {
	f, fence := photoFenceFixture(t)
	key := testSigningKey(27)
	digest := strings.Repeat("e", 64)
	approval := PhotoHistoryApproval{
		ApprovalID: uuid.NewString(), Scope: fence.Scope, VersionInventorySHA256: digest,
		IssuedAt: f.now, ExpiresAt: f.now.Add(2 * time.Minute),
	}
	sign := func(value PhotoHistoryApproval) []byte {
		t.Helper()
		message, err := value.SigningBytes()
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(PhotoHistoryEnvelope{Approval: value, Signature: hex.EncodeToString(ed25519.Sign(key, message))})
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	lease := f.now.Add(time.Minute)
	open := func(expected string, authorized time.Time) (*Verifier, error) {
		return OpenPhotoHistoryApproval(t.Context(), f.path, key.Public().(ed25519.PublicKey), fence.Scope,
			expected, syntheticAttempt, authorized, lease, func() time.Time { return f.now })
	}
	writeFence(t, f.path, sign(approval))
	verified, err := open(digest, f.now.Add(-time.Second))
	if err != nil || verified.Check(t.Context(), syntheticAttempt, lease) != nil {
		t.Fatal("exact independently signed review did not open", err)
	}
	if _, err := open(strings.Repeat("1", 64), f.now); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("signed review authorized another inventory", err)
	}
	if _, err := open(digest, f.now.Add(time.Second)); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("review issued before current owner authorization was accepted", err)
	}
	approval.ApprovalID = uuid.NewString()
	writeFence(t, f.path, sign(approval))
	if err := verified.Check(t.Context(), syntheticAttempt, lease); !errors.Is(err, ErrReplaced) {
		t.Fatal("review replacement was accepted within the attempt", err)
	}
	if _, err := open(digest, f.now); err != nil {
		t.Fatal("a separately opened valid review was rejected", err)
	}
	f.now = lease.Add(-DispatchMargin)
	if _, err := open(digest, approval.IssuedAt); !errors.Is(err, ErrStale) {
		t.Fatal("short lease was accepted for provider dispatch", err)
	}
	writeFence(t, f.path, photoEnvelopeBytes(t, fence, key))
	if _, err := open(digest, approval.IssuedAt); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("writer fence signature was accepted as historical approval", err)
	}
}
