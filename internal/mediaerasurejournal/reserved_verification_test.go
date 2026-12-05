//go:build linux || darwin

package mediaerasurejournal

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const recoverySuccessorID = "2b45a64b-9c62-469b-91a3-78fb0dc6efd0"

type reservedVerificationFixture struct {
	*pendingRecoveryFixture
	fresh      PendingReceipt
	protected  CheckpointRef
	checkpoint SignedCheckpoint
}

func setupReservedVerification(t *testing.T) reservedVerificationFixture {
	t.Helper()
	f := setupPendingRecovery(t)
	ref, err := f.authority.RecoverPendingReceipt(t.Context(), f.pendingRequest, f.guardPending(t))
	if err != nil {
		t.Fatal(err)
	}
	head, current := mustLatest(t, f.store)
	if ref != current {
		t.Fatal("fixture lacks independently protected fresh pending head")
	}
	prior, fresh, err := f.store.ReadProtectedPendingRecovery(t.Context(), f.journal, fixtureInventoryBound, f.pendingRequest, ref,
		f.guardPending(t).CheckRecoveryPin)
	if err != nil || prior != f.pending {
		t.Fatalf("fixture cannot resolve exact dual PENDING: %v", err)
	}
	return reservedVerificationFixture{pendingRecoveryFixture: f, fresh: fresh, protected: ref, checkpoint: head}
}

func (f reservedVerificationFixture) observation(at time.Time) Verified {
	return Verified{Lookup: f.fresh.Pending.Lookup(), PendingSHA256: f.fresh.SHA256, ObservedAt: at, ProofSHA256: strings.Repeat("f", 64)}
}

func (f reservedVerificationFixture) observeFresh(t *testing.T, at time.Time) recoveryObserver {
	t.Helper()
	return func(_ context.Context, got PendingReceipt) (Verified, error) {
		if got != f.fresh {
			t.Fatal("provider observer received the old or another pending receipt")
		}
		return f.observation(at), nil
	}
}

func (f reservedVerificationFixture) assertReserved(t *testing.T) {
	t.Helper()
	if _, ref := mustLatest(t, f.store); ref != f.protected {
		t.Fatal("failed VERIFIED operation changed protected latest")
	}
	if err := f.authority.ProtectReceipt(t.Context(), journalID, fixtureJournalDescriptor, f.fresh.Pending.Lookup(), f.fresh.SHA256, ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("generic protection bypassed pending recovery reservation: %v", err)
	}
}

func TestReservedVerificationDurableIntentExactReplayAndKeepsCompletionFence(t *testing.T) {
	for _, stage := range []string{"intent", "receipt"} {
		t.Run(stage, func(t *testing.T) {
			f := setupReservedVerification(t)
			ctx := t.Context()
			verifiedIndex := receiptName(f.fresh.Pending.Lookup(), "verified")
			intentName := recoveryIntentIndex(f.protected)
			first := f.fresh.Pending.AuthorizedAt.Add(time.Second)
			stopped := errors.New("synthetic failure at verified durability boundary")
			guard := f.guardPending(t)
			guard.check = func(ctx context.Context, _ RestorePin) error {
				name, root := intentName, f.store.root
				if stage == "receipt" {
					name, root = verifiedIndex, f.journal.root
				}
				if hasRecoveryLink(t, root, name) {
					return stopped
				}
				return ctx.Err()
			}
			if ref, err := f.authority.RecoverReservedVerifiedReceipt(ctx, f.pendingRequest, f.protected, recoverySuccessorID, guard, f.observeFresh(t, first)); !errors.Is(err, stopped) || ref != (CheckpointRef{}) {
				t.Fatalf("verified crash fixture failed: %v", err)
			}
			f.assertReserved(t)
			if !hasRecoveryLink(t, f.store.root, intentName) || hasRecoveryLink(t, f.journal.root, verifiedIndex) != (stage == "receipt") {
				t.Fatal("durable verification interruption did not reach its intended boundary")
			}

			reopened, err := OpenCheckpointStore(ctx, f.store.path, journalID, fixtureJournalDescriptor, f.signer.Public().(ed25519.PublicKey))
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			restarted, err := NewProtectionAuthority(f.journal, reopened, fixtureInventoryBound, f.signer)
			if err != nil {
				t.Fatal(err)
			}
			lost := errors.New("synthetic exact verified acknowledgement lost")
			guard = f.guardPending(t)
			guard.with = func(ctx context.Context, apply func(context.Context) error) error {
				if err := apply(ctx); err != nil {
					return err
				}
				return lost
			}
			if ref, err := restarted.RecoverReservedVerifiedReceipt(ctx, f.pendingRequest, f.protected, recoverySuccessorID, guard, f.observeFresh(t, first.Add(time.Second))); !errors.Is(err, lost) || ref != (CheckpointRef{}) {
				t.Fatalf("fixture did not lose exact verified acknowledgement: %v", err)
			}
			signed, ref := mustLatest(t, reopened)
			verified, err := f.journal.Read(ctx, f.fresh.Pending.Lookup())
			if err != nil || verified.Verified == nil || verified.Verified.Verified != f.observation(first) ||
				ref.Generation != f.protected.Generation+1 || signed.Checkpoint.PreviousSHA256 != f.protected.SHA256 ||
				!exactVerificationDelta(f.checkpoint.Checkpoint.Commitments, signed.Checkpoint.Commitments, verifiedIndex, verified.Verified.SHA256) {
				t.Fatalf("sealed final transition changed durable proof, fresh scope or exact delta: %v", err)
			}
			if err := restarted.ProtectReceipt(ctx, journalID, fixtureJournalDescriptor, f.pending.Pending.Lookup(), f.pending.SHA256, ""); !errors.Is(err, ErrConflict) {
				t.Fatalf("unrelated generic signer entered during the lost VERIFIED acknowledgement: %v", err)
			}
			if replay, err := restarted.RecoverReservedVerifiedReceipt(ctx, f.pendingRequest, f.protected, recoverySuccessorID, f.guardPending(t), f.observeFresh(t, first.Add(2*time.Second))); err != nil || replay != ref {
				t.Fatalf("lost acknowledgement did not replay exact verified successor: %v", err)
			}
			if err := restarted.ProtectReceipt(ctx, journalID, fixtureJournalDescriptor, f.fresh.Pending.Lookup(), f.fresh.SHA256, verified.Verified.SHA256); !errors.Is(err, ErrConflict) {
				t.Fatalf("generic signer bypassed final completion fence: %v", err)
			}
			if _, err := reopened.PinnedLatest(ctx, f.pendingRequest.Pin); !errors.Is(err, ErrCheckpointMismatch) {
				t.Fatalf("verified CAS moved the external original pin: %v", err)
			}
		})
	}
}

func TestReservedVerificationRejectsOldOrUnrelatedEvidence(t *testing.T) {
	t.Run("old receipt proof", func(t *testing.T) {
		f := setupReservedVerification(t)
		observer := recoveryObserver(func(context.Context, PendingReceipt) (Verified, error) {
			return Verified{Lookup: f.pending.Pending.Lookup(), PendingSHA256: f.pending.SHA256, ObservedAt: f.fresh.Pending.AuthorizedAt.Add(time.Second), ProofSHA256: strings.Repeat("f", 64)}, nil
		})
		if _, err := f.authority.RecoverReservedVerifiedReceipt(t.Context(), f.pendingRequest, f.protected, recoverySuccessorID, f.guardPending(t), observer); !errors.Is(err, ErrInvalid) {
			t.Fatalf("proof for old pending accepted: %v", err)
		}
		f.assertReserved(t)
		if hasRecoveryLink(t, f.store.root, recoveryIntentIndex(f.protected)) {
			t.Fatal("old receipt proof created signed intent")
		}
	})
	t.Run("changed proof after durable verified intent", func(t *testing.T) {
		f := setupReservedVerification(t)
		ctx := t.Context()
		state, err := f.authority.loadReservedVerification(ctx, f.pendingRequest, f.protected, recoverySuccessorID)
		if err != nil {
			t.Fatal(err)
		}
		original := f.observation(f.fresh.Pending.AuthorizedAt.Add(time.Second))
		raw, err := json.Marshal(original)
		if err != nil {
			t.Fatal(err)
		}
		if err = f.store.locked(ctx, true, func(context.Context) error {
			return f.store.writeReservedVerificationIntent(state, recoverySuccessorID, original, digest(raw), f.signer)
		}); err != nil {
			t.Fatal(err)
		}
		observer := recoveryObserver(func(context.Context, PendingReceipt) (Verified, error) {
			changed := original
			changed.ProofSHA256 = strings.Repeat("a", 64)
			return changed, nil
		})
		if _, err := f.authority.RecoverReservedVerifiedReceipt(ctx, f.pendingRequest, f.protected, recoverySuccessorID, f.guardPending(t), observer); !errors.Is(err, ErrConflict) {
			t.Fatalf("different proof replaced immutable verified intent: %v", err)
		}
		f.assertReserved(t)
	})
	for _, label := range []string{"unrelated tail", "verified without signed intent", "unrelated signed successor"} {
		t.Run(label, func(t *testing.T) {
			f := setupReservedVerification(t)
			ctx := t.Context()
			if label == "unrelated signed successor" {
				state, err := f.authority.loadReservedVerification(ctx, f.pendingRequest, f.protected, recoverySuccessorID)
				if err != nil {
					t.Fatal(err)
				}
				candidate := f.observation(f.fresh.Pending.AuthorizedAt.Add(time.Second))
				raw, err := json.Marshal(candidate)
				if err != nil {
					t.Fatal(err)
				}
				if err = f.store.locked(ctx, true, func(context.Context) error {
					return f.store.writeReservedVerificationIntent(state, recoverySuccessorID, candidate, digest(raw), f.signer)
				}); err != nil {
					t.Fatal(err)
				}
			}
			if label != "unrelated tail" {
				if _, err := f.journal.AppendVerified(ctx, f.observation(f.fresh.Pending.AuthorizedAt.Add(time.Second))); err != nil {
					t.Fatal(err)
				}
			}
			if label != "verified without signed intent" {
				other := f.pending.Pending
				other.Anchor.Scope.AssetID = "00fe5c26-0137-407c-a9b5-dfe13142389f"
				mustPending(t, f.journal, other)
			}
			var unrelated CheckpointRef
			if label == "unrelated signed successor" {
				if err := f.store.locked(ctx, true, func(ctx context.Context) error {
					inventory, err := f.journal.captureForCheckpoint(ctx, fixtureInventoryBound)
					if err != nil {
						return err
					}
					sealed := sealInventory(inventory, f.protected, f.signer, nil)
					unrelated = sealed.ref()
					return f.store.publish(sealed, unrelated, f.signer)
				}); err != nil {
					t.Fatal(err)
				}
			}
			observer := recoveryObserver(func(context.Context, PendingReceipt) (Verified, error) {
				t.Fatal("unrelated tail/head reached the provider")
				return Verified{}, nil
			})
			if _, err := f.authority.RecoverReservedVerifiedReceipt(ctx, f.pendingRequest, f.protected, recoverySuccessorID, f.guardPending(t), observer); !errors.Is(err, ErrCheckpointMismatch) {
				t.Fatalf("unrelated or unsigned tail accepted: %v", err)
			}
			if label == "unrelated signed successor" {
				if _, head := mustLatest(t, f.store); head != unrelated {
					t.Fatal("verified recovery rewrote competing signed head")
				}
			} else {
				f.assertReserved(t)
			}
		})
	}
}

func TestReservedVerificationRejectsPinRevokedAfterObservation(t *testing.T) {
	f := setupReservedVerification(t)
	ctx := t.Context()
	path := filepath.Join(privateFixtureDirectory(t), "pin")
	writePin := func(pin RestorePin) {
		t.Helper()
		body, err := json.Marshal(pin)
		if err != nil {
			t.Fatal(err)
		}
		staged := path + ".new"
		if err = os.WriteFile(staged, body, 0o600); err != nil {
			t.Fatal(err)
		}
		if err = os.Rename(staged, path); err != nil {
			t.Fatal(err)
		}
	}
	writePin(f.pendingRequest.Pin)
	guard := f.guardPending(t)
	mounted := mountedRecoveryGuard{path: path}
	guard.check = mounted.CheckRecoveryPin
	locked, releaseLock := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseLock) })
	defer release()
	lockedResult := make(chan error, 1)
	observer := recoveryObserver(func(ctx context.Context, pending PendingReceipt) (Verified, error) {
		go func() {
			lockedResult <- f.store.locked(ctx, true, func(ctx context.Context) error {
				close(locked)
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-releaseLock:
					return nil
				}
			})
		}()
		select {
		case <-ctx.Done():
			return Verified{}, ctx.Err()
		case <-locked:
		}
		return f.observeFresh(t, f.fresh.Pending.AuthorizedAt.Add(time.Second))(ctx, pending)
	})
	result := make(chan error, 1)
	go func() {
		_, err := f.authority.RecoverReservedVerifiedReceipt(ctx, f.pendingRequest, f.protected, recoverySuccessorID, guard, observer)
		result <- err
	}()
	select {
	case err := <-result:
		t.Fatalf("verification returned before lock test: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("verification did not reach lock wait")
	case <-locked:
	}
	revoked := f.pendingRequest.Pin
	revoked.RestoreID = "88f236ce-470e-47ac-ac52-70ed9cb60058"
	writePin(revoked)
	release()
	if err := <-lockedResult; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, ErrCheckpointMismatch) {
			t.Fatalf("revoked pin did not deny VERIFIED: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("verification did not return")
	}
	if hasRecoveryLink(t, f.store.root, recoveryIntentIndex(f.protected)) || hasRecoveryLink(t, f.journal.root, receiptName(f.fresh.Pending.Lookup(), "verified")) {
		t.Fatal("revoked pin created verified intent or link")
	}
	f.assertReserved(t)
}
