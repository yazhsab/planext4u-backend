//go:build linux || darwin

package mediaerasurejournal

import (
	"context"
	"crypto/ed25519"
	"errors"
	"strings"
	"testing"
	"time"
)

type photoPendingGuardFixture struct{ pendingRecoveryGuardFixture }

func (g photoPendingGuardFixture) CheckPhotoRecoveryPin(ctx context.Context, pin RestorePin) error {
	return g.CheckRecoveryPin(ctx, pin)
}
func (g photoPendingGuardFixture) WithPhotoPendingRecoveryAuthorization(ctx context.Context, request PhotoPendingRecoveryRequest, inventory string, apply func(context.Context) error) error {
	return g.WithPendingRecoveryAuthorization(ctx, PendingRecoveryRequest(request), inventory, apply)
}

type photoCompletionGuardFixture struct{ recoveryCompletionGuardFixture }

func (g photoCompletionGuardFixture) CheckPhotoRecoveryPin(ctx context.Context, pin RestorePin) error {
	return g.CheckRecoveryPin(ctx, pin)
}
func (g photoCompletionGuardFixture) WithPhotoReconciledRecoverySuccessor(ctx context.Context, pin RestorePin, inventory, verified string, apply func(context.Context) error) error {
	return g.WithReconciledRecoverySuccessor(ctx, pin, inventory, verified, apply)
}

func setupPhotoPendingRecovery(t *testing.T) *pendingRecoveryFixture {
	t.Helper()
	base := setupPhotoRecovery(t)
	candidate := base.pending.Pending
	candidate.ApprovalChangeID = "change-" + strings.Repeat("7", 64)
	candidate.PolicyRevision++
	candidate.AuthorizedAt = candidate.AuthorizedAt.Add(time.Second)
	candidate.EvidenceID = "39f236ce-470e-47ac-ac52-70ed9cb60058"
	return &pendingRecoveryFixture{recoveryFixture: base, pendingRequest: PendingRecoveryRequest{
		Pin: base.request.Pin, PriorLookup: base.request.Lookup, PriorPendingSHA256: base.pending.SHA256,
		ReservationSHA256: strings.Repeat("9", 64), Candidate: candidate,
	}}
}

func photoReservedFixture(t *testing.T) reservedVerificationFixture {
	t.Helper()
	f := setupPhotoPendingRecovery(t)
	request := PhotoPendingRecoveryRequest(f.pendingRequest)
	guard := photoPendingGuardFixture{f.guardPending(t)}
	ref, err := f.authority.RecoverPhotoPendingReceipt(t.Context(), request, guard)
	if err != nil {
		t.Fatal(err)
	}
	head, current := mustLatest(t, f.store)
	if ref != current || head.Checkpoint.Cohort != CohortUnusedDeliveryPhoto {
		t.Fatal("photo reservation lacks its exact protected successor")
	}
	prior, fresh, err := f.store.ReadProtectedPhotoPendingRecovery(t.Context(), f.journal, fixtureInventoryBound, request, ref, guard.CheckPhotoRecoveryPin)
	if err != nil || prior != f.pending || fresh.Pending != request.Candidate {
		t.Fatal("photo reservation did not retain both exact approvals", err)
	}
	return reservedVerificationFixture{pendingRecoveryFixture: f, fresh: fresh, protected: ref, checkpoint: head}
}

func TestPhotoApprovedPendingRecoveryCrashStagesAndExactRestart(t *testing.T) {
	for _, stage := range []string{"signed intent", "approval index", "complete journal tail"} {
		t.Run(stage, func(t *testing.T) {
			f := setupPhotoPendingRecovery(t)
			request := PhotoPendingRecoveryRequest(f.pendingRequest)
			if !request.Valid() || f.pendingRequest.valid() {
				t.Fatal("photo and signature recovery request admission overlapped")
			}
			delta := pendingDelta(request.Candidate)
			stop := errors.New("synthetic photo preparation interrupted")
			guard := photoPendingGuardFixture{f.guardPending(t)}
			guard.check = func(ctx context.Context, _ RestorePin) error {
				name, root := recoveryIntentIndex(request.Pin.Checkpoint), f.store.root
				if stage == "approval index" {
					name, root = delta.approval.Index, f.journal.root
				}
				if stage == "complete journal tail" {
					name, root = delta.pending.Index, f.journal.root
				}
				if hasRecoveryLink(t, root, name) {
					return stop
				}
				return ctx.Err()
			}
			if ref, err := f.authority.RecoverPhotoPendingReceipt(t.Context(), request, guard); !errors.Is(err, stop) || ref != (CheckpointRef{}) {
				t.Fatal("photo crash did not stop at exact durability boundary", ref, err)
			}
			f.assertOriginalHead(t)
			if err := f.authority.ProtectReceipt(t.Context(), journalID, fixtureJournalDescriptor, f.request.Lookup, f.pending.SHA256, ""); !errors.Is(err, ErrConflict) {
				t.Fatal("ordinary signer bypassed photo recovery intent", err)
			}
			reopened, err := OpenCheckpointStore(t.Context(), f.store.path, journalID, fixtureJournalDescriptor, f.signer.Public().(ed25519.PublicKey))
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			restarted, err := NewProtectionAuthority(f.journal, reopened, fixtureInventoryBound, f.signer)
			if err != nil {
				t.Fatal(err)
			}
			lost := errors.New("synthetic photo preparation reply lost")
			guard = photoPendingGuardFixture{f.guardPending(t)}
			guard.with = func(ctx context.Context, apply func(context.Context) error) error {
				if err := apply(ctx); err != nil {
					return err
				}
				return lost
			}
			if ref, err := restarted.RecoverPhotoPendingReceipt(t.Context(), request, guard); !errors.Is(err, lost) || ref != (CheckpointRef{}) {
				t.Fatal("lost preparation reply was reported as acknowledged", ref, err)
			}
			head, durable := mustLatest(t, reopened)
			if durable.Generation != request.Pin.Checkpoint.Generation+1 || head.Checkpoint.Cohort != CohortUnusedDeliveryPhoto ||
				!preservesCommitments(f.predecessor.Checkpoint.Commitments, head.Checkpoint.Commitments) ||
				len(head.Checkpoint.Commitments) != len(f.predecessor.Checkpoint.Commitments)+2 {
				t.Fatal("photo recovery replaced unrelated commitments")
			}
			guard = photoPendingGuardFixture{f.guardPending(t)}
			if ref, err := restarted.RecoverPhotoPendingReceipt(t.Context(), request, guard); err != nil || ref != durable {
				t.Fatal("photo restart did not return exact prepared successor", ref, err)
			}
			prior, fresh, err := reopened.ReadProtectedPhotoPendingRecovery(t.Context(), f.journal, fixtureInventoryBound, request, durable, guard.CheckPhotoRecoveryPin)
			if err != nil || prior != f.pending || fresh.Pending != request.Candidate || fresh.SHA256 != delta.pending.SHA256 {
				t.Fatal("protected photo receipt pair changed", err)
			}
			if _, _, err := reopened.ReadProtectedPendingRecovery(t.Context(), f.journal, fixtureInventoryBound, f.pendingRequest, durable, guard.CheckPhotoRecoveryPin); !errors.Is(err, ErrInvalid) {
				t.Fatal("signature resolver accepted photo recovery", err)
			}
			if _, err := reopened.PinnedLatest(t.Context(), request.Pin); !errors.Is(err, ErrCheckpointMismatch) {
				t.Fatal("preparation moved the independent pin", err)
			}
			repinned := request.Pin
			repinned.Checkpoint = durable
			if _, err := reopened.PinnedLatest(t.Context(), repinned); !errors.Is(err, ErrCheckpointMismatch) {
				t.Fatal("ordinary restore accepted a reserved photo PENDING head", err)
			}
			readonly := PhotoVerifiedRecoveryRequest{Pin: repinned, Lookup: fresh.Pending.Lookup(), PendingSHA256: fresh.SHA256}
			if _, err := restarted.RecoverPhotoVerifiedReceipt(t.Context(), readonly, photoRecoveryGuardFixture{with: func(context.Context, RestorePin, string, func(context.Context) error) error {
				t.Fatal("read-only recovery consumed a reserved fresh approval")
				return nil
			}}, photoRecoveryObserverFixture(func(context.Context, PendingReceipt) (Verified, error) {
				t.Fatal("read-only observer consumed a reserved fresh approval")
				return Verified{}, nil
			})); !errors.Is(err, ErrConflict) {
				t.Fatal("ordinary photo verification bypassed reservation", err)
			}
		})
	}
}

func TestPhotoApprovedVerificationCrashKeepsCompletionFenceUntilExactAdoption(t *testing.T) {
	for _, stage := range []string{"intent", "receipt"} {
		t.Run(stage, func(t *testing.T) {
			f := photoReservedFixture(t)
			request := PhotoPendingRecoveryRequest(f.pendingRequest)
			verifiedIndex := receiptName(f.fresh.Pending.Lookup(), "verified")
			first := f.fresh.Pending.AuthorizedAt.Add(time.Second)
			stop := errors.New("synthetic photo verification interrupted")
			guard := photoPendingGuardFixture{f.guardPending(t)}
			guard.check = func(ctx context.Context, _ RestorePin) error {
				name, root := recoveryIntentIndex(f.protected), f.store.root
				if stage == "receipt" {
					name, root = verifiedIndex, f.journal.root
				}
				if hasRecoveryLink(t, root, name) {
					return stop
				}
				return ctx.Err()
			}
			observe := photoRecoveryObserverFixture(func(_ context.Context, pending PendingReceipt) (Verified, error) {
				if pending != f.fresh {
					t.Fatal("photo verification observed the old approval")
				}
				return f.observation(first), nil
			})
			if ref, err := f.authority.RecoverPhotoReservedVerifiedReceipt(t.Context(), request, f.protected, recoverySuccessorID, guard, observe); !errors.Is(err, stop) || ref != (CheckpointRef{}) {
				t.Fatal("verification interruption missed durable boundary", ref, err)
			}
			f.assertReserved(t)
			guard = photoPendingGuardFixture{f.guardPending(t)}
			ref, err := f.authority.RecoverPhotoReservedVerifiedReceipt(t.Context(), request, f.protected, recoverySuccessorID, guard, observe)
			if err != nil {
				t.Fatal(err)
			}
			head, latest := mustLatest(t, f.store)
			status, err := f.journal.Read(t.Context(), f.fresh.Pending.Lookup())
			if err != nil || latest != ref || status.Verified == nil || status.Verified.Verified != f.observation(first) ||
				head.Checkpoint.Cohort != CohortUnusedDeliveryPhoto ||
				!exactVerificationDelta(f.checkpoint.Checkpoint.Commitments, head.Checkpoint.Commitments, verifiedIndex, status.Verified.SHA256) {
				t.Fatal("photo verification changed exact proof or unrelated history", err)
			}
			if replay, err := f.authority.RecoverPhotoReservedVerifiedReceipt(t.Context(), request, f.protected, recoverySuccessorID, guard, observe); err != nil || replay != ref {
				t.Fatal("verified successor reply did not replay exactly", replay, err)
			}
			pin := request.Pin
			pin.Checkpoint, pin.RestoreID = ref, recoverySuccessorID
			if _, err := f.store.PinnedLatest(t.Context(), pin); !errors.Is(err, ErrCheckpointMismatch) {
				t.Fatal("ordinary startup bypassed photo completion fence", err)
			}
			if _, err := f.store.PinnedRestoreLatest(t.Context(), pin); err != nil {
				t.Fatal("exact successor could not stage owner reconciliation", err)
			}
			completion := photoCompletionGuardFixture{recoveryCompletionGuardFixture{pin: pin, inventorySHA: head.Checkpoint.InventorySHA256, verifiedSHA: status.Verified.SHA256}}
			completion.withRelease = func(context.Context, func(context.Context) error) error { return ErrConflict }
			if err := f.authority.AdoptPhotoVerifiedRecoveryCompletion(t.Context(), pin, completion); !errors.Is(err, ErrConflict) {
				t.Fatal("unreconciled owner cleared photo completion fence", err)
			}
			if err := f.authority.AdoptVerifiedRecoveryCompletion(t.Context(), pin, completion.recoveryCompletionGuardFixture); !errors.Is(err, ErrInvalid) {
				t.Fatal("signature adoption cleared a photo completion fence", err)
			}
			lost := errors.New("synthetic photo adoption reply lost")
			completion.withRelease = func(ctx context.Context, apply func(context.Context) error) error {
				if err := apply(ctx); err != nil {
					return err
				}
				return lost
			}
			if err := f.authority.AdoptPhotoVerifiedRecoveryCompletion(t.Context(), pin, completion); !errors.Is(err, lost) {
				t.Fatal("lost adoption response was reported as acknowledged", err)
			}
			completion.withRelease = nil
			if err := f.authority.AdoptPhotoVerifiedRecoveryCompletion(t.Context(), pin, completion); err != nil {
				t.Fatal("exact photo adoption retry failed", err)
			}
			if _, err := f.store.PinnedLatest(t.Context(), pin); err != nil {
				t.Fatal("reconciled photo successor was not admitted", err)
			}
			if err := f.authority.ProtectReceipt(t.Context(), journalID, fixtureJournalDescriptor, f.fresh.Pending.Lookup(), f.fresh.SHA256, status.Verified.SHA256); err != nil {
				t.Fatal("completed photo reservation could not acknowledge existing receipt", err)
			}
		})
	}
}

func TestPhotoApprovedRecoveryRejectsAlteredBundleAndAuthority(t *testing.T) {
	for name, alter := range map[string]func(*PhotoPendingRecoveryRequest){
		"original version": func(r *PhotoPendingRecoveryRequest) { r.Candidate.Anchor.ProviderVersionID = "another-original" },
		"derived version": func(r *PhotoPendingRecoveryRequest) {
			r.Candidate.Anchor.PhotoBundle.DerivedVersionID = "another-derived"
		},
		"derived checksum": func(r *PhotoPendingRecoveryRequest) {
			r.Candidate.Anchor.PhotoBundle.DerivedSHA256 = strings.Repeat("c", 64)
		},
		"order": func(r *PhotoPendingRecoveryRequest) {
			r.Candidate.Anchor.PhotoBundle.OrderID = "39f236ce-470e-47ac-ac52-70ed9cb60058"
		},
		"used evidence": func(r *PhotoPendingRecoveryRequest) {
			r.Candidate.Anchor.PhotoBundle.UsedPhotoID = "39f236ce-470e-47ac-ac52-70ed9cb60058"
		},
		"reservation":          func(r *PhotoPendingRecoveryRequest) { r.ReservationSHA256 = strings.Repeat("c", 64) },
		"prior receipt":        func(r *PhotoPendingRecoveryRequest) { r.PriorPendingSHA256 = strings.Repeat("c", 64) },
		"foreign launch scope": func(r *PhotoPendingRecoveryRequest) { r.Pin.Scope.Country = "NG" },
		"old approval":         func(r *PhotoPendingRecoveryRequest) { r.Candidate.ApprovalChangeID = r.PriorLookup.ApprovalChangeID },
	} {
		t.Run(name, func(t *testing.T) {
			f := setupPhotoPendingRecovery(t)
			request := PhotoPendingRecoveryRequest(f.pendingRequest)
			alter(&request)
			if ref, err := f.authority.RecoverPhotoPendingReceipt(t.Context(), request, photoPendingGuardFixture{f.guardPending(t)}); err == nil || ref != (CheckpointRef{}) {
				t.Fatal("altered photo recovery was accepted", ref, err)
			}
			f.assertOriginalHead(t)
		})
	}
	t.Run("signature APIs and photo APIs remain disjoint", func(t *testing.T) {
		f := setupPhotoPendingRecovery(t)
		if _, err := f.authority.RecoverPendingReceipt(t.Context(), f.pendingRequest, f.guardPending(t)); !errors.Is(err, ErrInvalid) {
			t.Fatal("signature prepare accepted a photo bundle", err)
		}
		sig := setupPendingRecovery(t)
		if _, err := sig.authority.RecoverPhotoPendingReceipt(t.Context(), PhotoPendingRecoveryRequest(sig.pendingRequest), photoPendingGuardFixture{sig.guardPending(t)}); !errors.Is(err, ErrInvalid) {
			t.Fatal("photo prepare accepted a signature journal", err)
		}
		fresh := photoReservedFixture(t)
		if _, err := fresh.authority.RecoverReservedVerifiedReceipt(t.Context(), fresh.pendingRequest, fresh.protected, recoverySuccessorID, fresh.guardPending(t), fresh.observeFresh(t, fresh.fresh.Pending.AuthorizedAt.Add(time.Second))); !errors.Is(err, ErrInvalid) {
			t.Fatal("signature verification accepted a reserved photo approval", err)
		}
	})
}
