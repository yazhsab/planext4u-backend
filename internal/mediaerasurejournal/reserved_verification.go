//go:build linux || darwin

package mediaerasurejournal

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"math"
	"time"
)

// RecoverReservedVerifiedReceipt completes the exact retained-original
// transition. The external pin remains on the original quarantine incident.
// Only an independent read-only proof for the fresh protected PENDING receipt
// can append VERIFIED. The successor remains fenced until the exact new
// incident is independently adopted and released.
func (a *ProtectionAuthority) RecoverReservedVerifiedReceipt(ctx context.Context, request PendingRecoveryRequest, expectedPending CheckpointRef,
	successorRestoreID string, guard PendingRecoveryGuard, observer RecoveryProviderObserver) (CheckpointRef, error) {
	if a == nil || a.journal == nil || a.journal.cohort != CohortUnusedDeliverySignature || !request.valid() {
		return CheckpointRef{}, ErrInvalid
	}
	return a.recoverReservedVerifiedReceipt(ctx, request, expectedPending, successorRestoreID, guard, observer)
}

func (a *ProtectionAuthority) recoverReservedVerifiedReceipt(ctx context.Context, request PendingRecoveryRequest, expectedPending CheckpointRef,
	successorRestoreID string, guard PendingRecoveryGuard, observer RecoveryProviderObserver) (CheckpointRef, error) {
	if ctx == nil || guard == nil || observer == nil || !request.validForCohort(a.journal.cohort) || !expectedPending.valid() ||
		request.Pin.Checkpoint.Generation >= math.MaxInt64-1 || expectedPending.Generation != request.Pin.Checkpoint.Generation+1 ||
		!canonicalUUID(successorRestoreID) || successorRestoreID == request.Pin.RestoreID {
		return CheckpointRef{}, ErrInvalid
	}
	request.Candidate = request.Candidate.normalized()
	if request.Pin.JournalID != a.store.journalID || request.Pin.JournalSHA256 != a.store.descriptor {
		return CheckpointRef{}, ErrCheckpointMismatch
	}
	if err := guard.CheckRecoveryPin(ctx, request.Pin); err != nil {
		return CheckpointRef{}, err
	}
	initial, err := a.loadReservedVerification(ctx, request, expectedPending, successorRestoreID)
	if err != nil {
		return CheckpointRef{}, err
	}
	var result CheckpointRef
	err = guard.WithPendingRecoveryAuthorization(ctx, request, initial.source.Predecessor.Checkpoint.InventorySHA256, func(ctx context.Context) error {
		state, err := a.loadReservedVerification(ctx, request, expectedPending, successorRestoreID)
		if err != nil {
			return err
		}
		_, status, err := a.reservedVerificationInventory(ctx, request, state)
		if err != nil {
			return err
		}
		if err := guard.CheckRecoveryPin(ctx, request.Pin); err != nil {
			return err
		}
		observation, err := observer.VerifyPendingSignatureOriginalRestore(ctx, status.Pending)
		if err != nil {
			return err
		}
		result, err = a.commitReservedVerification(ctx, request, expectedPending, successorRestoreID, observation.normalized(), guard)
		return err
	})
	if err != nil {
		return CheckpointRef{}, err
	}
	if !result.valid() {
		return CheckpointRef{}, ErrUnavailable
	}
	return result, nil
}

type reservedVerificationState struct {
	head        protectedHead
	source      *pendingRecoveryIntent
	predecessor SignedCheckpoint
	intent      *reservedVerificationIntent
}

func (a *ProtectionAuthority) loadReservedVerification(ctx context.Context, request PendingRecoveryRequest, expectedPending CheckpointRef, successorRestoreID string) (reservedVerificationState, error) {
	var state reservedVerificationState
	err := a.store.locked(ctx, false, func(context.Context) error {
		var err error
		state, err = a.readReservedVerification(request, expectedPending, successorRestoreID)
		return err
	})
	return state, err
}

func (a *ProtectionAuthority) readReservedVerification(request PendingRecoveryRequest, expectedPending CheckpointRef, successorRestoreID string) (reservedVerificationState, error) {
	head, err := a.store.readHead()
	if err != nil {
		return reservedVerificationState{}, err
	}
	if head.Checkpoint.Checkpoint.Cohort != a.journal.checkpointCohort() || head.TerminalPhotoErasure != nil {
		return reservedVerificationState{}, ErrCheckpointMismatch
	}
	source, err := a.store.readPendingRecoveryIntent(request)
	if err != nil {
		return reservedVerificationState{}, err
	}
	if source == nil || source.Successor != expectedPending || source.Predecessor.Checkpoint.Cohort != a.journal.checkpointCohort() {
		return reservedVerificationState{}, ErrCheckpointMismatch
	}
	intent, err := a.store.readReservedVerificationIntent(source, expectedPending, successorRestoreID)
	if err != nil {
		return reservedVerificationState{}, err
	}
	predecessor := head.Checkpoint
	if head.Reference == expectedPending {
		if head.PendingRecoveryReservationSHA != source.RequestSHA256 || head.RecoveryCompletion != nil {
			return reservedVerificationState{}, ErrCheckpointMismatch
		}
	} else {
		if intent == nil || head.PendingRecoveryReservationSHA != "" ||
			head.Reference.Generation != expectedPending.Generation+1 || head.Checkpoint.Checkpoint.PreviousSHA256 != expectedPending.SHA256 {
			return reservedVerificationState{}, ErrCheckpointMismatch
		}
		completion := recoveryCompletionFor(request.Pin, successorRestoreID, head.Reference, source.RequestSHA256, intent.VerifiedSHA256)
		if !sameRecoveryCompletion(head.RecoveryCompletion, &completion) {
			return reservedVerificationState{}, ErrCheckpointMismatch
		}
		predecessor = intent.Predecessor
	}
	want, err := expectedPendingRecoveryCheckpoint(source.Predecessor.Checkpoint, request, a.maxFiles)
	if err != nil {
		return reservedVerificationState{}, err
	}
	if !bytes.Equal(checkpointBytes(want), checkpointBytes(predecessor.Checkpoint)) {
		return reservedVerificationState{}, ErrCheckpointMismatch
	}
	previous := predecessor.Checkpoint.Commitments
	if len(previous)+2 > a.maxFiles {
		return reservedVerificationState{}, ErrInventoryLimit
	}
	if head.Reference != expectedPending && !exactVerificationDelta(previous, head.Checkpoint.Checkpoint.Commitments,
		receiptName(request.Candidate.Lookup(), "verified"), intent.VerifiedSHA256) {
		return reservedVerificationState{}, ErrCheckpointMismatch
	}
	return reservedVerificationState{head: head, source: source, predecessor: predecessor, intent: intent}, nil
}

func (a *ProtectionAuthority) reservedVerificationInventory(ctx context.Context, request PendingRecoveryRequest, state reservedVerificationState) (Inventory, Status, error) {
	inventory, err := a.journal.captureForCheckpoint(ctx, a.maxFiles)
	if err != nil {
		return Inventory{}, Status{}, err
	}
	current := VerifiedRecoveryRequest{Pin: request.Pin, Lookup: request.Candidate.Lookup(), PendingSHA256: pendingDelta(request.Candidate).pending.SHA256}
	status, found := latestRecoveryStatus(inventory, current)
	if !found || status.Pending.Pending != request.Candidate {
		return Inventory{}, Status{}, ErrConflict
	}
	predecessor := state.predecessor.Checkpoint
	if status.Verified == nil {
		if state.head.Reference != state.predecessor.ref() || !inventoryMatchesPendingCheckpoint(inventory, predecessor) {
			return Inventory{}, Status{}, ErrCheckpointMismatch
		}
		if inventory.physicalFiles+1 > a.maxFiles {
			return Inventory{}, Status{}, ErrInventoryLimit
		}
	} else if state.intent == nil || state.intent.VerifiedSHA256 != status.Verified.SHA256 ||
		!exactVerificationDelta(predecessor.Commitments, inventory.commitments, receiptName(current.Lookup, "verified"), status.Verified.SHA256) {
		return Inventory{}, Status{}, ErrCheckpointMismatch
	}
	return inventory, status, nil
}

func (a *ProtectionAuthority) commitReservedVerification(ctx context.Context, request PendingRecoveryRequest, expectedPending CheckpointRef,
	successorRestoreID string, observation Verified, guard PendingRecoveryGuard) (CheckpointRef, error) {
	var result CheckpointRef
	err := a.store.locked(ctx, true, func(ctx context.Context) error {
		checkPin := func() error { return guard.CheckRecoveryPin(ctx, request.Pin) }
		if err := checkPin(); err != nil {
			return err
		}
		state, err := a.readReservedVerification(request, expectedPending, successorRestoreID)
		if err != nil {
			return err
		}
		inventory, status, err := a.reservedVerificationInventory(ctx, request, state)
		if err != nil {
			return err
		}
		candidate, candidateSHA, err := recoveryCandidate(status, state.intent.replayCandidate(), observation)
		if err != nil {
			return err
		}
		if state.head.Reference != expectedPending {
			exact := sealInventory(inventory, expectedPending, a.key, state.predecessor.Checkpoint.TerminalPhotos).ref()
			if state.head.Reference != exact {
				return ErrCheckpointMismatch
			}
			if err := checkPin(); err != nil {
				return err
			}
			if err := a.store.confirmHead(state.head); err != nil {
				return err
			}
			result = exact
			return nil
		}
		if err := checkPin(); err != nil {
			return err
		}
		if state.intent == nil {
			if err := a.store.writeReservedVerificationIntent(state, successorRestoreID, candidate, candidateSHA, a.key); err != nil {
				return err
			}
		} else if err := syncRoot(a.store.root); err != nil {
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
		if !exactVerificationDelta(state.predecessor.Checkpoint.Commitments, inventory.commitments, receiptName(candidate.Lookup, "verified"), candidateSHA) {
			return ErrCheckpointMismatch
		}
		sealed := sealInventory(inventory, expectedPending, a.key, state.predecessor.Checkpoint.TerminalPhotos)
		if err := checkPin(); err != nil {
			return err
		}
		ref := sealed.ref()
		completion := recoveryCompletionFor(request.Pin, successorRestoreID, ref, state.source.RequestSHA256, candidateSHA)
		if err := a.store.publishHead(protectedHead{Checkpoint: sealed, Reference: ref, RecoveryCompletion: &completion}, a.key); err != nil {
			return err
		}
		result = ref
		return nil
	})
	if err != nil {
		return CheckpointRef{}, err
	}
	return result, nil
}

type reservedVerificationIntent struct {
	RequestSHA256      string           `json:"request_sha256"`
	SuccessorRestoreID string           `json:"successor_restore_id"`
	Predecessor        SignedCheckpoint `json:"predecessor"`
	VerifiedSHA256     string           `json:"verified_sha256"`
	ProofSHA256        string           `json:"proof_sha256"`
	ObservedAt         time.Time        `json:"observed_at"`
	Signature          string           `json:"signature"`
}

func (i *reservedVerificationIntent) replayCandidate() *recoveryIntent {
	if i == nil {
		return nil
	}
	return &recoveryIntent{VerifiedSHA256: i.VerifiedSHA256, ProofSHA256: i.ProofSHA256, ObservedAt: i.ObservedAt}
}

func reservedVerificationIntentBytes(intent reservedVerificationIntent) []byte {
	intent.Signature = ""
	encoded, _ := json.Marshal(intent)
	return append([]byte("p4u-media-erasure-reserved-verification-intent-v1\n"), encoded...)
}

func (s *CheckpointStore) readReservedVerificationIntent(source *pendingRecoveryIntent, predecessor CheckpointRef, successorRestoreID string) (*reservedVerificationIntent, error) {
	var intent reservedVerificationIntent
	found, err := s.readIndependentRecoveryRecord(recoveryIntentIndex(predecessor), &intent)
	if err != nil || !found {
		return nil, err
	}
	signature, err := hex.DecodeString(intent.Signature)
	if err != nil || intent.Signature != hex.EncodeToString(signature) ||
		!ed25519.Verify(s.verifier, reservedVerificationIntentBytes(intent), signature) ||
		intent.Predecessor.Checkpoint.JournalID != s.journalID || verifyCheckpoint(intent.Predecessor, predecessor, s.verifier) != nil ||
		!validDigest(intent.VerifiedSHA256) || !validDigest(intent.ProofSHA256) || !validTime(intent.ObservedAt) ||
		intent.ObservedAt != intent.ObservedAt.UTC() {
		return nil, ErrIntegrity
	}
	if intent.RequestSHA256 != source.RequestSHA256 || intent.SuccessorRestoreID != successorRestoreID {
		return nil, ErrConflict
	}
	return &intent, nil
}

func (s *CheckpointStore) writeReservedVerificationIntent(state reservedVerificationState, successorRestoreID string, candidate Verified, candidateSHA string, signer ed25519.PrivateKey) error {
	intent := reservedVerificationIntent{
		RequestSHA256: state.source.RequestSHA256, SuccessorRestoreID: successorRestoreID, Predecessor: state.predecessor, VerifiedSHA256: candidateSHA,
		ProofSHA256: candidate.ProofSHA256, ObservedAt: candidate.ObservedAt,
	}
	intent.Signature = hex.EncodeToString(ed25519.Sign(signer, reservedVerificationIntentBytes(intent)))
	data, err := json.Marshal(intent)
	if err != nil || len(data) > maxRecoveryIntentBytes {
		return ErrIntegrity
	}
	predecessor := state.predecessor.ref()
	if err := s.writeIndependentRecoveryRecord(recoveryIntentIndex(predecessor), data); err != nil {
		return err
	}
	stored, err := s.readReservedVerificationIntent(state.source, predecessor, successorRestoreID)
	if err != nil {
		return err
	}
	if stored == nil || stored.Signature != intent.Signature {
		return ErrIntegrity
	}
	return nil
}
