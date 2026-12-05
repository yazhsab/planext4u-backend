//go:build linux || darwin

package mediaerasurejournal

import (
	"context"
	"encoding/json"
	"math"
)

// VerifiedRecoveryRequest selects one latest approval in the exact current
// independently pinned quarantine incident.
type VerifiedRecoveryRequest struct {
	Pin           RestorePin
	Lookup        Lookup
	PendingSHA256 string
}

// RecoveryQuarantineGuard holds the exact owner restore fence throughout
// apply. The operator must independently re-read the current pin and verify
// the exact unreleased incident, rather than infer quarantine from an absent
// or failed release check.
type RecoveryQuarantineGuard interface {
	WithRecoveryQuarantine(ctx context.Context, pin RestorePin, inventorySHA256 string, apply func(context.Context) error) error
	// CheckRecoveryPin rereads the independently mounted pin without
	// acquiring the checkpoint store lock. Recovery calls it while holding
	// that lock to reject revocation during the lock wait.
	CheckRecoveryPin(context.Context, RestorePin) error
}

// RecoveryProviderObserver verifies the current exact provider barrier
// without mutating storage. It returns the original worker proof digest
// that a VERIFIED journal receipt binds. Its observation time is separate.
type RecoveryProviderObserver interface {
	VerifyPendingSignatureOriginalRestore(context.Context, PendingReceipt) (Verified, error)
}

func (request VerifiedRecoveryRequest) valid() bool {
	scope, pin := request.Lookup.Scope, request.Pin
	return pin.Valid() && request.Lookup.valid() && validDigest(request.PendingSHA256) &&
		scope.TenantID == pin.Scope.TenantID && scope.Country == pin.Scope.Country && scope.NamespaceID == pin.Scope.NamespaceID
}

type recoveryState struct {
	head        protectedHead
	predecessor SignedCheckpoint
	intent      *recoveryIntent
}

func (a *ProtectionAuthority) RecoverVerifiedReceipt(ctx context.Context, request VerifiedRecoveryRequest, guard RecoveryQuarantineGuard, observer RecoveryProviderObserver) (CheckpointRef, error) {
	if ctx == nil || a == nil || a.journal == nil || a.journal.cohort != CohortUnusedDeliverySignature || guard == nil || observer == nil || !request.valid() {
		return CheckpointRef{}, ErrInvalid
	}
	return a.recoverVerifiedReceipt(ctx, request, guard, observer)
}

func (a *ProtectionAuthority) recoverVerifiedReceipt(ctx context.Context, request VerifiedRecoveryRequest, guard RecoveryQuarantineGuard, observer RecoveryProviderObserver) (CheckpointRef, error) {
	if request.Pin.JournalID != a.store.journalID || request.Pin.JournalSHA256 != a.store.descriptor ||
		request.Pin.Checkpoint.Generation >= math.MaxInt64 {
		return CheckpointRef{}, ErrCheckpointMismatch
	}
	if err := guard.CheckRecoveryPin(ctx, request.Pin); err != nil {
		return CheckpointRef{}, err
	}

	initial, err := a.loadRecovery(ctx, request)
	if err != nil {
		return CheckpointRef{}, err
	}
	var result CheckpointRef
	err = guard.WithRecoveryQuarantine(ctx, request.Pin, initial.predecessor.Checkpoint.InventorySHA256, func(ctx context.Context) error {
		state, err := a.loadRecovery(ctx, request)
		if err != nil {
			return err
		}
		_, status, err := a.recoveryInventory(ctx, request, state)
		if err != nil {
			return err
		}
		observation, err := observer.VerifyPendingSignatureOriginalRestore(ctx, status.Pending)
		if err != nil {
			return err
		}
		candidate, candidateSHA, err := recoveryCandidate(status, state.intent, observation.normalized())
		if err != nil {
			return err
		}
		ref, err := a.commitRecovery(ctx, request, state.predecessor, candidate, candidateSHA, guard)
		if err != nil {
			return err
		}
		result = ref
		return nil
	})
	if err != nil {
		return CheckpointRef{}, err
	}
	if !result.valid() {
		return CheckpointRef{}, ErrUnavailable
	}
	return result, nil
}

func (a *ProtectionAuthority) loadRecovery(ctx context.Context, request VerifiedRecoveryRequest) (recoveryState, error) {
	var state recoveryState
	err := a.store.locked(ctx, false, func(context.Context) error {
		var err error
		state, err = a.readRecovery(request)
		return err
	})
	return state, err
}

func (a *ProtectionAuthority) readRecovery(request VerifiedRecoveryRequest) (recoveryState, error) {
	head, err := a.store.readHead()
	if err != nil {
		return recoveryState{}, err
	}
	if head.Checkpoint.Checkpoint.Cohort != a.journal.checkpointCohort() {
		return recoveryState{}, ErrCheckpointMismatch
	}
	if head.recoveryFenced() {
		return recoveryState{}, ErrConflict
	}
	intent, err := a.store.readRecoveryIntent(request)
	if err != nil {
		return recoveryState{}, err
	}
	predecessor := head.Checkpoint
	ref := request.Pin.Checkpoint
	if intent == nil {
		if head.Reference != ref {
			return recoveryState{}, ErrCheckpointMismatch
		}
	} else {
		predecessor = intent.Predecessor
		if predecessor.Checkpoint.Cohort != a.journal.checkpointCohort() {
			return recoveryState{}, ErrCheckpointMismatch
		}
		if head.Reference != ref && (head.Reference.Generation != ref.Generation+1 || head.Checkpoint.Checkpoint.PreviousSHA256 != ref.SHA256) {
			return recoveryState{}, ErrCheckpointMismatch
		}
	}
	pendingIndex := receiptName(request.Lookup, "pending")
	verifiedIndex := receiptName(request.Lookup, "verified")
	previous := predecessor.Checkpoint.Commitments
	if commitmentDigest(previous, pendingIndex) != request.PendingSHA256 || commitmentDigest(previous, verifiedIndex) != "" {
		return recoveryState{}, ErrConflict
	}
	return recoveryState{head: head, predecessor: predecessor, intent: intent}, nil
}

func (a *ProtectionAuthority) recoveryInventory(ctx context.Context, request VerifiedRecoveryRequest, state recoveryState) (Inventory, Status, error) {
	inventory, err := a.journal.captureForCheckpoint(ctx, a.maxFiles)
	if err != nil {
		return Inventory{}, Status{}, err
	}
	status, found := latestRecoveryStatus(inventory, request)
	if !found {
		return Inventory{}, Status{}, ErrConflict
	}
	previous := state.predecessor.Checkpoint.Commitments
	verifiedIndex := receiptName(request.Lookup, "verified")
	if status.Verified == nil {
		if state.head.Reference != request.Pin.Checkpoint || len(inventory.commitments) != len(previous) ||
			!preservesCommitments(previous, inventory.commitments) {
			return Inventory{}, Status{}, ErrCheckpointMismatch
		}
	} else if !exactVerificationDelta(previous, inventory.commitments, verifiedIndex, status.Verified.SHA256) ||
		state.intent != nil && state.intent.VerifiedSHA256 != status.Verified.SHA256 {
		return Inventory{}, Status{}, ErrCheckpointMismatch
	}
	return inventory, status, nil
}

func latestRecoveryStatus(inventory Inventory, request VerifiedRecoveryRequest) (Status, bool) {
	for _, history := range inventory.Assets {
		if history.Anchor.Scope != request.Lookup.Scope || history.Anchor.NamespaceSHA256 != request.Pin.Scope.NamespaceSHA256 {
			continue
		}
		status := history.Approvals[len(history.Approvals)-1]
		return status, status.Pending.Pending.Lookup() == request.Lookup && status.Pending.SHA256 == request.PendingSHA256
	}
	return Status{}, false
}

func recoveryCandidate(status Status, intent *recoveryIntent, observation Verified) (Verified, string, error) {
	if !observation.valid() || !observation.matches(status.Pending) {
		return Verified{}, "", ErrInvalid
	}
	candidate := observation
	if status.Verified != nil {
		candidate = status.Verified.Verified
	} else if intent != nil {
		candidate.ObservedAt = intent.ObservedAt
		candidate.ProofSHA256 = intent.ProofSHA256
	}
	if !candidate.valid() || !candidate.matches(status.Pending) || candidate.ProofSHA256 != observation.ProofSHA256 ||
		observation.ObservedAt.Before(candidate.ObservedAt) {
		return Verified{}, "", ErrConflict
	}
	encoded, err := json.Marshal(candidate)
	if err != nil {
		return Verified{}, "", ErrIntegrity
	}
	sum := digest(encoded)
	if status.Verified != nil && status.Verified.SHA256 != sum ||
		intent != nil && (intent.VerifiedSHA256 != sum || intent.ProofSHA256 != observation.ProofSHA256 || intent.ObservedAt != candidate.ObservedAt) {
		return Verified{}, "", ErrConflict
	}
	return candidate, sum, nil
}

func (a *ProtectionAuthority) commitRecovery(ctx context.Context, request VerifiedRecoveryRequest, predecessor SignedCheckpoint, candidate Verified, candidateSHA string, guard RecoveryQuarantineGuard) (CheckpointRef, error) {
	var recovered CheckpointRef
	err := a.store.locked(ctx, true, func(ctx context.Context) error {
		checkPin := func() error { return guard.CheckRecoveryPin(ctx, request.Pin) }
		if err := checkPin(); err != nil {
			return err
		}
		state, err := a.readRecovery(request)
		if err != nil {
			return err
		}
		if state.predecessor.ref() != predecessor.ref() {
			return ErrCheckpointMismatch
		}
		inventory, status, err := a.recoveryInventory(ctx, request, state)
		if err != nil {
			return err
		}
		if status.Verified != nil && status.Verified.SHA256 != candidateSHA {
			return ErrConflict
		}
		if state.intent != nil && (state.intent.VerifiedSHA256 != candidateSHA || state.intent.ObservedAt != candidate.ObservedAt ||
			state.intent.ProofSHA256 != candidate.ProofSHA256) {
			return ErrConflict
		}
		if state.head.Reference != request.Pin.Checkpoint {
			expected := sealInventory(inventory, request.Pin.Checkpoint, a.key, predecessor.Checkpoint.TerminalPhotos).ref()
			if state.intent == nil || state.head.Reference != expected {
				return ErrCheckpointMismatch
			}
			if err := checkPin(); err != nil {
				return err
			}
			if err := a.store.confirm(expected); err != nil {
				return err
			}
			recovered = expected
			return nil
		}
		if state.intent == nil {
			if err := checkPin(); err != nil {
				return err
			}
			if err := a.store.writeRecoveryIntent(request, predecessor, candidate, candidateSHA, a.key); err != nil {
				return err
			}
		} else if err := syncRoot(a.store.root); err != nil {
			// A prior writer may have linked the intent just before a
			// directory-sync failure. Make it durable before appending.
			return err
		}
		if err := checkPin(); err != nil {
			return err
		}
		appended, err := a.journal.AppendVerified(ctx, candidate)
		if err != nil {
			return err
		}
		if appended.SHA256 != candidateSHA {
			return ErrIntegrity
		}
		inventory, err = a.journal.captureForCheckpoint(ctx, a.maxFiles)
		if err != nil {
			return err
		}
		if !exactVerificationDelta(predecessor.Checkpoint.Commitments, inventory.commitments,
			receiptName(request.Lookup, "verified"), candidateSHA) {
			return ErrCheckpointMismatch
		}
		sealed := sealInventory(inventory, request.Pin.Checkpoint, a.key, predecessor.Checkpoint.TerminalPhotos)
		ref := sealed.ref()
		if err := checkPin(); err != nil {
			return err
		}
		if err := a.store.publish(sealed, ref, a.key); err != nil {
			return err
		}
		recovered = ref
		return nil
	})
	if err != nil {
		return CheckpointRef{}, err
	}
	return recovered, nil
}

func exactVerificationDelta(previous, current []RecordCommitment, index, sum string) bool {
	return len(current) == len(previous)+1 && commitmentDigest(previous, index) == "" && commitmentDigest(current, index) == sum &&
		preservesCommitments(previous, current)
}

func commitmentDigest(records []RecordCommitment, index string) string {
	for _, record := range records {
		if record.Index == index {
			return record.SHA256
		}
	}
	return ""
}
