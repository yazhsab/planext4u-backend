//go:build linux || darwin

package mediaerasurejournal

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type recoveryCompletionGuardFixture struct {
	pin          RestorePin
	inventorySHA string
	verifiedSHA  string
	check        func(context.Context, RestorePin) error
	withRelease  func(context.Context, func(context.Context) error) error
}

func (g recoveryCompletionGuardFixture) CheckRecoveryPin(ctx context.Context, pin RestorePin) error {
	if pin != g.pin {
		return ErrCheckpointMismatch
	}
	if g.check != nil {
		return g.check(ctx, pin)
	}
	return ctx.Err()
}

func (g recoveryCompletionGuardFixture) WithReconciledRecoverySuccessor(ctx context.Context, pin RestorePin, inventorySHA, verifiedSHA string, apply func(context.Context) error) error {
	if pin != g.pin || inventorySHA != g.inventorySHA || verifiedSHA != g.verifiedSHA {
		return ErrConflict
	}
	if g.withRelease != nil {
		return g.withRelease(ctx, apply)
	}
	return apply(ctx)
}

func verifiedRecoveryCompletion(t *testing.T) (reservedVerificationFixture, RestorePin, recoveryCompletionGuardFixture) {
	t.Helper()
	f := setupReservedVerification(t)
	ref, err := f.authority.RecoverReservedVerifiedReceipt(t.Context(), f.pendingRequest, f.protected, recoverySuccessorID,
		f.guardPending(t), f.observeFresh(t, f.fresh.Pending.AuthorizedAt.Add(time.Second)))
	if err != nil {
		t.Fatal(err)
	}
	pin := f.pendingRequest.Pin
	pin.RestoreID = recoverySuccessorID
	pin.Checkpoint = ref
	head, latest := mustLatest(t, f.store)
	if latest != ref {
		t.Fatal("fixture did not publish exact completion")
	}
	status, err := f.journal.Read(t.Context(), f.fresh.Pending.Lookup())
	if err != nil || status.Verified == nil {
		t.Fatalf("fixture lacks exact fresh VERIFIED receipt: %v", err)
	}
	return f, pin, recoveryCompletionGuardFixture{pin: pin, inventorySHA: head.Checkpoint.InventorySHA256, verifiedSHA: status.Verified.SHA256}
}

func TestRecoveryCompletionStagedRestoreAndExactAdoption(t *testing.T) {
	f, pin, guard := verifiedRecoveryCompletion(t)
	ctx := t.Context()
	if _, err := f.store.PinnedLatest(ctx, pin); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("ordinary startup accepted unadopted completion: %v", err)
	}
	if _, err := f.store.PinnedRestoreLatest(ctx, pin); err != nil {
		t.Fatalf("exact successor could not stage restore reconciliation: %v", err)
	}
	for _, other := range []RestorePin{
		f.pendingRequest.Pin,
		{RestoreID: f.pendingRequest.Pin.RestoreID, Scope: pin.Scope, Checkpoint: pin.Checkpoint, JournalID: pin.JournalID, JournalSHA256: pin.JournalSHA256},
		{RestoreID: pin.RestoreID, Scope: RestoreScope{TenantID: pin.Scope.TenantID, Country: "NG", NamespaceID: pin.Scope.NamespaceID, NamespaceSHA256: pin.Scope.NamespaceSHA256},
			Checkpoint: pin.Checkpoint, JournalID: pin.JournalID, JournalSHA256: pin.JournalSHA256},
	} {
		if _, err := f.store.PinnedRestoreLatest(ctx, other); !errors.Is(err, ErrCheckpointMismatch) {
			t.Fatalf("wrong successor incident passed staged restore: %v", err)
		}
	}
	incorrectProof := guard
	incorrectProof.verifiedSHA = strings.Repeat("2", 64)
	if err := f.authority.AdoptVerifiedRecoveryCompletion(ctx, pin, incorrectProof); !errors.Is(err, ErrConflict) {
		t.Fatalf("unrelated owner receipt removed completion fence: %v", err)
	}
	unreleased := guard
	unreleased.withRelease = func(context.Context, func(context.Context) error) error { return ErrConflict }
	if err := f.authority.AdoptVerifiedRecoveryCompletion(ctx, pin, unreleased); !errors.Is(err, ErrConflict) {
		t.Fatalf("unreleased owner incident removed completion fence: %v", err)
	}
	if hasRecoveryLink(t, f.store.root, completionAdoptionName(pin.Checkpoint)) {
		t.Fatal("unreleased adoption wrote independent intent")
	}
	missing := guard
	missing.check = func(context.Context, RestorePin) error { return ErrUnavailable }
	if err := f.authority.AdoptVerifiedRecoveryCompletion(ctx, pin, missing); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("missing independent pin removed completion fence: %v", err)
	}
	changedPin := pin
	changedPin.RestoreID = "6ea99626-64f7-488d-b73e-b06de7714cb7"
	changed := guard
	changed.pin = changedPin
	if err := f.authority.AdoptVerifiedRecoveryCompletion(ctx, changedPin, changed); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("wrong incident removed completion fence: %v", err)
	}
	lost := errors.New("synthetic adoption acknowledgement lost")
	lostGuard := guard
	lostGuard.withRelease = func(ctx context.Context, apply func(context.Context) error) error {
		if err := apply(ctx); err != nil {
			return err
		}
		return lost
	}
	if err := f.authority.AdoptVerifiedRecoveryCompletion(ctx, pin, lostGuard); !errors.Is(err, lost) {
		t.Fatalf("fixture did not lose adoption acknowledgement: %v", err)
	}
	if err := f.authority.AdoptVerifiedRecoveryCompletion(ctx, pin, guard); err != nil {
		t.Fatalf("exact adoption did not replay: %v", err)
	}
	if head, ref := mustLatest(t, f.store); ref != pin.Checkpoint || head.Checkpoint.InventorySHA256 != guard.inventorySHA {
		t.Fatal("adoption advanced or replaced checkpoint")
	}
	if _, err := f.store.PinnedLatest(ctx, pin); err != nil {
		t.Fatalf("ordinary startup remained fenced after owner reconciliation and adoption: %v", err)
	}
	if err := f.authority.ProtectReceipt(ctx, journalID, fixtureJournalDescriptor, f.pending.Pending.Lookup(), f.pending.SHA256, ""); err != nil {
		t.Fatalf("ordinary signing did not resume after adoption: %v", err)
	}
}

func TestRecoveryCompletionAdoptionRechecksPinUnderStoreLock(t *testing.T) {
	f, pin, guard := verifiedRecoveryCompletion(t)
	ctx := t.Context()
	path := filepath.Join(privateFixtureDirectory(t), "successor-pin")
	writePin := func(pin RestorePin) {
		t.Helper()
		data, err := json.Marshal(pin)
		if err != nil {
			t.Fatal(err)
		}
		staging := path + ".new"
		if err := os.WriteFile(staging, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(staging, path); err != nil {
			t.Fatal(err)
		}
	}
	writePin(pin)
	guard.check = (mountedRecoveryGuard{path: path}).CheckRecoveryPin
	locked, unlock := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(unlock) })
	defer release()
	holder := make(chan error, 1)
	guard.withRelease = func(ctx context.Context, apply func(context.Context) error) error {
		go func() {
			holder <- f.store.locked(ctx, true, func(ctx context.Context) error {
				close(locked)
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-unlock:
					return nil
				}
			})
		}()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-locked:
			return apply(ctx)
		}
	}
	result := make(chan error, 1)
	go func() { result <- f.authority.AdoptVerifiedRecoveryCompletion(ctx, pin, guard) }()
	select {
	case err := <-result:
		t.Fatalf("adoption returned before lock contention: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("adoption did not reach lock contention")
	case <-locked:
	}
	revoked := pin
	revoked.RestoreID = "6ea99626-64f7-488d-b73e-b06de7714cb7"
	writePin(revoked)
	release()
	if err := <-holder; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, ErrCheckpointMismatch) {
			t.Fatalf("revoked pin did not stop adoption: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("adoption did not exit after unlocking")
	}
	if hasRecoveryLink(t, f.store.root, completionAdoptionName(pin.Checkpoint)) {
		t.Fatal("revoked pin left adoption intent")
	}
	if _, err := f.store.PinnedLatest(ctx, pin); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("revoked pin cleared final completion fence: %v", err)
	}
}

func TestRecoveryCompletionRejectsUnrelatedTailAndTargetSwap(t *testing.T) {
	f, pin, guard := verifiedRecoveryCompletion(t)
	ctx := t.Context()
	otherID := "6ea99626-64f7-488d-b73e-b06de7714cb7"
	observer := recoveryObserver(func(context.Context, PendingReceipt) (Verified, error) {
		t.Fatal("different recovery target reached provider")
		return Verified{}, nil
	})
	if _, err := f.authority.RecoverReservedVerifiedReceipt(ctx, f.pendingRequest, f.protected, otherID, f.guardPending(t), observer); !errors.Is(err, ErrConflict) {
		t.Fatalf("other successor target replaced durable intent: %v", err)
	}
	other := f.pending.Pending
	other.Anchor.Scope.AssetID = "00fe5c26-0137-407c-a9b5-dfe13142389f"
	mustPending(t, f.journal, other)
	if err := f.authority.AdoptVerifiedRecoveryCompletion(ctx, pin, guard); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("adoption accepted an unrelated journal tail: %v", err)
	}
	if _, err := f.store.PinnedLatest(ctx, pin); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("unrelated tail cleared final completion fence: %v", err)
	}
}

func TestPendingRecoveryPreflightsPhysicalCapacityForBothPhases(t *testing.T) {
	for _, tc := range []struct {
		name    string
		slots   int
		staging bool
		success bool
	}{
		{"PENDING only fits", 3, false, false},
		{"existing staging consumes VERIFIED slot", 4, true, false},
		{"both phases exactly fit", 4, false, true},
		{"both phases and staging exactly fit", 5, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupPendingRecovery(t)
			ctx := t.Context()
			if tc.staging {
				if err := os.WriteFile(filepath.Join(f.journal.path, ".tmp-2b45a64b-9c62-469b-91a3-78fb0dc6efd0"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			bound := len(f.predecessor.Checkpoint.Commitments) + tc.slots
			authority, err := NewProtectionAuthority(f.journal, f.store, bound, f.signer)
			if err != nil {
				t.Fatal(err)
			}
			before, err := f.journal.inventoryNames(bound)
			if err != nil {
				t.Fatal(err)
			}
			ref, err := authority.RecoverPendingReceipt(ctx, f.pendingRequest, f.guardPending(t))
			if !tc.success {
				if !errors.Is(err, ErrInventoryLimit) || ref != (CheckpointRef{}) {
					t.Fatalf("incomplete recovery capacity admitted PENDING: %v", err)
				}
				after, err := f.journal.inventoryNames(bound)
				if err != nil || !slices.Equal(before, after) || hasRecoveryLink(t, f.store.root, recoveryIntentIndex(f.pendingRequest.Pin.Checkpoint)) {
					t.Fatalf("capacity failure mutated durable records: %v", err)
				}
				f.assertOriginalHead(t)
				return
			}
			if err != nil {
				t.Fatalf("valid capacity denied PENDING: %v", err)
			}
			observer := recoveryObserver(func(_ context.Context, pending PendingReceipt) (Verified, error) {
				return Verified{Lookup: pending.Pending.Lookup(), PendingSHA256: pending.SHA256,
					ObservedAt: pending.Pending.AuthorizedAt.Add(time.Second), ProofSHA256: strings.Repeat("f", 64)}, nil
			})
			if _, err := authority.RecoverReservedVerifiedReceipt(ctx, f.pendingRequest, ref, recoverySuccessorID, f.guardPending(t), observer); err != nil {
				t.Fatalf("reserved capacity failed to complete VERIFIED: %v", err)
			}
			files, err := f.journal.inventoryNames(bound)
			if err != nil || len(files) != bound {
				t.Fatalf("fixture did not consume exact physical capacity: %d/%d %v", len(files), bound, err)
			}
		})
	}
}

func TestRecoveryCompletionAllowsNextAssetWhileScopeIsQuarantined(t *testing.T) {
	f := setupPendingRecovery(t)
	ctx := t.Context()
	other := f.pending.Pending
	other.Anchor.Scope.AssetID = "00fe5c26-0137-407c-a9b5-dfe13142389f"
	otherPending := mustPending(t, f.journal, other)
	protectFixture(t, f.authority, otherPending, "")
	head, ref := mustLatest(t, f.store)
	f.predecessor = head
	f.pendingRequest.Pin.Checkpoint = ref
	protected, err := f.authority.RecoverPendingReceipt(ctx, f.pendingRequest, f.guardPending(t))
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := f.journal.Read(ctx, f.pendingRequest.Candidate.Lookup())
	if err != nil {
		t.Fatal(err)
	}
	verifiedFixture := reservedVerificationFixture{pendingRecoveryFixture: f, fresh: fresh.Pending, protected: protected}
	verified, err := f.authority.RecoverReservedVerifiedReceipt(ctx, f.pendingRequest, protected, recoverySuccessorID, f.guardPending(t),
		verifiedFixture.observeFresh(t, fresh.Pending.Pending.AuthorizedAt.Add(time.Second)))
	if err != nil {
		t.Fatal(err)
	}
	fresh, err = f.journal.Read(ctx, f.pendingRequest.Candidate.Lookup())
	if err != nil || fresh.Verified == nil {
		t.Fatalf("first recovered asset is unverified: %v", err)
	}
	head, latest := mustLatest(t, f.store)
	if latest != verified {
		t.Fatal("expected final checkpoint")
	}
	pin := f.pendingRequest.Pin
	pin.RestoreID, pin.Checkpoint = recoverySuccessorID, verified
	guard := recoveryCompletionGuardFixture{pin: pin, inventorySHA: head.Checkpoint.InventorySHA256, verifiedSHA: fresh.Verified.SHA256}
	if err := f.authority.AdoptVerifiedRecoveryCompletion(ctx, pin, guard); err != nil {
		t.Fatalf("exact reconciled asset could not be adopted with other PENDING asset: %v", err)
	}
	status, err := f.journal.Read(ctx, other.Lookup())
	if err != nil || status.Verified != nil || status.Pending != otherPending {
		t.Fatalf("adoption changed other unresolved asset: %v", err)
	}

	candidate := other
	candidate.PolicyRevision++
	candidate.ApprovalChangeID = "change-" + strings.Repeat("8", 64)
	candidate.AuthorizedAt = candidate.AuthorizedAt.Add(time.Second)
	f.predecessor = head
	f.pendingRequest = PendingRecoveryRequest{Pin: pin, PriorLookup: other.Lookup(), PriorPendingSHA256: otherPending.SHA256,
		ReservationSHA256: strings.Repeat("6", 64), Candidate: candidate}
	if next, err := f.authority.RecoverPendingReceipt(ctx, f.pendingRequest, f.guardPending(t)); err != nil || next.Generation != pin.Checkpoint.Generation+1 {
		t.Fatalf("first completion stranded the next exact recovery: %v", err)
	}
}
