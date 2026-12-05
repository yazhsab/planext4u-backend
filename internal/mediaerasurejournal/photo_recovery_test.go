//go:build linux || darwin

package mediaerasurejournal

import (
	"context"
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type photoRecoveryGuardFixture struct {
	with  recoveryGuard
	check func(context.Context, RestorePin) error
}

func (g photoRecoveryGuardFixture) WithPhotoRecoveryQuarantine(ctx context.Context, pin RestorePin, inventory string, apply func(context.Context) error) error {
	return g.with(ctx, pin, inventory, apply)
}
func (g photoRecoveryGuardFixture) CheckPhotoRecoveryPin(ctx context.Context, pin RestorePin) error {
	if g.check != nil {
		return g.check(ctx, pin)
	}
	return ctx.Err()
}

type photoRecoveryObserverFixture func(context.Context, PendingReceipt) (Verified, error)

func (o photoRecoveryObserverFixture) VerifyPendingPhotoBundleRestore(ctx context.Context, pending PendingReceipt) (Verified, error) {
	return o(ctx, pending)
}

func setupPhotoRecovery(t *testing.T) recoveryFixture {
	t.Helper()
	_, _, journal := provisionedPhoto(t)
	authority, store, signer := fixtureAuthority(t, journal)
	p := fixturePhotoPending()
	pending := mustPending(t, journal, p)
	protectFixture(t, authority, pending, "")
	head, ref := mustLatest(t, store)
	scope := p.Anchor.Scope
	pin := RestorePin{RestoreID: "99f236ce-470e-47ac-ac52-70ed9cb60058", JournalID: journalID, JournalSHA256: fixtureJournalDescriptor,
		Checkpoint: ref, Scope: RestoreScope{TenantID: scope.TenantID, Country: scope.Country, NamespaceID: scope.NamespaceID, NamespaceSHA256: p.Anchor.NamespaceSHA256}}
	return recoveryFixture{journal: journal, store: store, authority: authority, signer: signer,
		request: VerifiedRecoveryRequest{Pin: pin, Lookup: p.Lookup(), PendingSHA256: pending.SHA256}, pending: pending, predecessor: head}
}

func TestPhotoReadOnlyRecoveryPreservesExactReceiptAcrossRestartAndLostReply(t *testing.T) {
	for _, tail := range []bool{false, true} {
		t.Run(map[bool]string{false: "pending only", true: "unsealed verified tail"}[tail], func(t *testing.T) {
			f := setupPhotoRecovery(t)
			request := PhotoVerifiedRecoveryRequest(f.request)
			original := f.pending.Pending.AuthorizedAt.Add(time.Second)
			proof := strings.Repeat("f", 64)
			if tail {
				if _, err := f.journal.AppendVerified(t.Context(), Verified{Lookup: f.request.Lookup, PendingSHA256: f.pending.SHA256, ObservedAt: original, ProofSHA256: proof}); err != nil {
					t.Fatal(err)
				}
			}
			observer := photoRecoveryObserverFixture(func(_ context.Context, p PendingReceipt) (Verified, error) {
				if p != f.pending || p.Pending.Anchor.PhotoBundle != fixturePhotoPending().Anchor.PhotoBundle {
					t.Fatal("observer did not receive both exact object identities")
				}
				return Verified{Lookup: p.Pending.Lookup(), PendingSHA256: p.SHA256, ProofSHA256: proof, ObservedAt: original.Add(time.Second)}, nil
			})
			lost := errors.New("synthetic recovery reply lost")
			guard := photoRecoveryGuardFixture{with: func(ctx context.Context, pin RestorePin, inventory string, apply func(context.Context) error) error {
				if err := f.guard(t)(ctx, pin, inventory, apply); err != nil {
					return err
				}
				return lost
			}}
			if ref, err := f.authority.RecoverPhotoVerifiedReceipt(t.Context(), request, guard, observer); !errors.Is(err, lost) || ref != (CheckpointRef{}) {
				t.Fatal("lost reply was reported as a successful operator response", ref, err)
			}
			head, durable := mustLatest(t, f.store)
			status, err := f.journal.Read(t.Context(), f.request.Lookup)
			if err != nil || status.Verified == nil || head.Checkpoint.Cohort != CohortUnusedDeliveryPhoto ||
				durable.Generation != request.Pin.Checkpoint.Generation+1 ||
				!exactVerificationDelta(f.predecessor.Checkpoint.Commitments, head.Checkpoint.Commitments, receiptName(f.request.Lookup, "verified"), status.Verified.SHA256) {
				t.Fatal("recovery changed more than the exact photo verification", err)
			}
			retained := *status.Verified
			if tail && !retained.Verified.ObservedAt.Equal(original) {
				t.Fatal("recovery changed the existing verified timestamp")
			}
			reopened, err := OpenCheckpointStore(t.Context(), f.store.path, journalID, fixtureJournalDescriptor, f.signer.Public().(ed25519.PublicKey))
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			restarted, err := NewProtectionAuthority(f.journal, reopened, 64, f.signer)
			if err != nil {
				t.Fatal(err)
			}
			guard.with = f.guard(t)
			if ref, err := restarted.RecoverPhotoVerifiedReceipt(t.Context(), request, guard, observer); err != nil || ref != durable {
				t.Fatal("exact retry after restart did not recover the durable successor", ref, err)
			}
			status, err = f.journal.Read(t.Context(), f.request.Lookup)
			if err != nil || status.Verified == nil || *status.Verified != retained {
				t.Fatal("retry replaced the existing photo verification")
			}
			if _, err := reopened.PinnedLatest(t.Context(), request.Pin); !errors.Is(err, ErrCheckpointMismatch) {
				t.Fatal("recovery silently adopted its successor as the incident pin", err)
			}
		})
	}
}

func TestPhotoReadOnlyRecoveryRejectsWrongAuthorityAndUnrelatedHistory(t *testing.T) {
	for _, name := range []string{"owner denied", "revoked pin", "unrelated tail", "different proof", "corrupt intent", "signature checkpoint", "signature API", "photo API on signature"} {
		t.Run(name, func(t *testing.T) {
			f := setupPhotoRecovery(t)
			request := PhotoVerifiedRecoveryRequest(f.request)
			guard := photoRecoveryGuardFixture{with: f.guard(t)}
			calls := 0
			observer := photoRecoveryObserverFixture(func(_ context.Context, p PendingReceipt) (Verified, error) {
				calls++
				return Verified{Lookup: p.Pending.Lookup(), PendingSHA256: p.SHA256, ProofSHA256: strings.Repeat("f", 64), ObservedAt: p.Pending.AuthorizedAt.Add(time.Second)}, nil
			})
			switch name {
			case "owner denied":
				guard.with = func(context.Context, RestorePin, string, func(context.Context) error) error { return ErrConflict }
			case "revoked pin":
				guard.check = func(context.Context, RestorePin) error { return ErrCheckpointMismatch }
			case "unrelated tail":
				p := fixturePhotoPending()
				p.Anchor.Scope.AssetID = "3f4264d7-7ebf-47eb-b368-c5cc16971078"
				p.ApprovalChangeID = "change-" + strings.Repeat("2", 64)
				mustPending(t, f.journal, p)
			case "different proof":
				retained := mustVerified(t, f.journal, f.pending)
				different := strings.Repeat("f", 64)
				if different == retained.Verified.ProofSHA256 {
					different = strings.Repeat("d", 64)
				}
				observer = photoRecoveryObserverFixture(func(_ context.Context, p PendingReceipt) (Verified, error) {
					calls++
					return Verified{Lookup: p.Pending.Lookup(), PendingSHA256: p.SHA256, ProofSHA256: different, ObservedAt: p.Pending.AuthorizedAt.Add(time.Hour)}, nil
				})
			case "corrupt intent":
				if err := os.WriteFile(filepath.Join(f.store.path, recoveryIntentName(f.request)), []byte(`{"corrupt":true}`), 0600); err != nil {
					t.Fatal(err)
				}
			case "signature checkpoint":
				sig := setupRecovery(t)
				var err error
				f.authority, err = NewProtectionAuthority(f.journal, sig.store, 64, sig.signer)
				if err != nil {
					t.Fatal(err)
				}
			case "signature API":
				if _, err := f.authority.RecoverVerifiedReceipt(t.Context(), f.request, f.guard(t), f.observer(t, f.pending.Pending.AuthorizedAt.Add(time.Second))); !errors.Is(err, ErrInvalid) {
					t.Fatal("signature API accepted a photo journal", err)
				}
				return
			case "photo API on signature":
				sig := setupRecovery(t)
				f.authority = sig.authority
				request = PhotoVerifiedRecoveryRequest(sig.request)
			}
			if ref, err := f.authority.RecoverPhotoVerifiedReceipt(t.Context(), request, guard, observer); err == nil || ref != (CheckpointRef{}) {
				t.Fatal("unsafe photo recovery succeeded", ref, err)
			}
			if name != "different proof" && calls != 0 {
				t.Fatal("invalid history reached read-only provider observation")
			}
			if _, ref := mustLatest(t, f.store); ref != f.request.Pin.Checkpoint {
				t.Fatal("rejected recovery moved the independent checkpoint")
			}
		})
	}
}
