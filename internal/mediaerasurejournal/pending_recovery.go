//go:build linux || darwin

package mediaerasurejournal

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"math"
	"slices"
)

// PendingRecoveryRequest binds a fresh owner-approved reservation to the
// exact unresolved receipt in the original independently pinned incident.
type PendingRecoveryRequest struct {
	Pin                RestorePin `json:"pin"`
	PriorLookup        Lookup     `json:"prior_lookup"`
	PriorPendingSHA256 string     `json:"prior_pending_sha256"`
	ReservationSHA256  string     `json:"reservation_sha256"`
	Candidate          Pending    `json:"candidate"`
}

// PendingRecoveryGuard authenticates all request fields against the current
// owner reservation and lease, including approved evidence, canonical anchor,
// stable authorization time/cutoff and exact quarantined incident. It holds
// those authorities and quiesces all other journal writers throughout apply.
// The caller must separately quiesce writers of the independent pin. The pin
// check rereads it without taking the checkpoint store lock.
type PendingRecoveryGuard interface {
	WithPendingRecoveryAuthorization(ctx context.Context, request PendingRecoveryRequest, pinnedInventorySHA256 string, apply func(context.Context) error) error
	CheckRecoveryPin(context.Context, RestorePin) error
}

func (r PendingRecoveryRequest) valid() bool {
	return r.validForCohort(CohortUnusedDeliverySignature)
}

func (r PendingRecoveryRequest) validForCohort(cohort Cohort) bool {
	prior := VerifiedRecoveryRequest{Pin: r.Pin, Lookup: r.PriorLookup, PendingSHA256: r.PriorPendingSHA256}
	return (cohort == CohortUnusedDeliverySignature || cohort == CohortUnusedDeliveryPhoto) &&
		prior.valid() && validDigest(r.ReservationSHA256) && r.Candidate.valid() && r.Candidate.Anchor.Cohort == cohort &&
		r.Candidate.Anchor.Scope == r.PriorLookup.Scope && r.Candidate.Anchor.NamespaceSHA256 == r.Pin.Scope.NamespaceSHA256 &&
		r.Candidate.ApprovalChangeID != r.PriorLookup.ApprovalChangeID
}

type pendingRecoveryDelta struct {
	approval, pending RecordCommitment
}

func pendingDelta(candidate Pending) pendingRecoveryDelta {
	body, _ := json.Marshal(candidate)
	return pendingRecoveryDelta{
		approval: RecordCommitment{Index: approvalName(candidate.Anchor.Scope.AssetID, candidate.PolicyRevision), SHA256: approvalCommitmentDigest(candidate.ApprovalChangeID)},
		pending:  RecordCommitment{Index: receiptName(candidate.Lookup(), "pending"), SHA256: digest(body)},
	}
}

func approvalCommitmentDigest(change string) string {
	encoded, _ := json.Marshal(change)
	return digest(encoded)
}

// RecoverPendingReceipt publishes a signed successor with exactly one new
// approval index and PENDING receipt. It reserves the successor against generic
// signing. It does not change the operator's pin, mutate storage or release
// quarantine.
func (a *ProtectionAuthority) RecoverPendingReceipt(ctx context.Context, request PendingRecoveryRequest, guard PendingRecoveryGuard) (CheckpointRef, error) {
	if ctx == nil || a == nil || a.journal == nil || guard == nil || !request.valid() || !a.journal.acceptsAnchor(request.Candidate.Anchor) {
		return CheckpointRef{}, ErrInvalid
	}
	return a.recoverPendingReceipt(ctx, request, guard)
}

func (a *ProtectionAuthority) recoverPendingReceipt(ctx context.Context, request PendingRecoveryRequest, guard PendingRecoveryGuard) (CheckpointRef, error) {
	request.Candidate = request.Candidate.normalized()
	pin := request.Pin
	if pin.JournalID != a.store.journalID || pin.JournalSHA256 != a.store.descriptor || pin.Checkpoint.Generation >= math.MaxInt64-1 {
		return CheckpointRef{}, ErrCheckpointMismatch
	}
	if err := guard.CheckRecoveryPin(ctx, pin); err != nil {
		return CheckpointRef{}, err
	}
	initial, err := a.loadPendingRecovery(ctx, request)
	if err != nil {
		return CheckpointRef{}, err
	}
	var result CheckpointRef
	err = guard.WithPendingRecoveryAuthorization(ctx, request, initial.predecessor.Checkpoint.InventorySHA256, func(ctx context.Context) error {
		var err error
		result, err = a.commitPendingRecovery(ctx, request, initial.predecessor.ref(), guard)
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

type pendingRecoveryState struct {
	head        CheckpointRef
	predecessor SignedCheckpoint
	successor   SignedCheckpoint
	intent      *pendingRecoveryIntent
}

func (a *ProtectionAuthority) loadPendingRecovery(ctx context.Context, request PendingRecoveryRequest) (pendingRecoveryState, error) {
	var state pendingRecoveryState
	err := a.store.locked(ctx, false, func(context.Context) error {
		var err error
		state, err = a.readPendingRecovery(request)
		return err
	})
	return state, err
}

func (a *ProtectionAuthority) readPendingRecovery(request PendingRecoveryRequest) (pendingRecoveryState, error) {
	head, err := a.store.readHead()
	if err != nil {
		return pendingRecoveryState{}, err
	}
	if head.Checkpoint.Checkpoint.Cohort != a.journal.checkpointCohort() {
		return pendingRecoveryState{}, ErrCheckpointMismatch
	}
	pinned := request.Pin.Checkpoint
	if head.TerminalPhotoErasure != nil || head.Reference == pinned && head.recoveryFenced() {
		return pendingRecoveryState{}, ErrConflict
	}
	intent, err := a.store.readPendingRecoveryIntent(request)
	if err != nil {
		return pendingRecoveryState{}, err
	}
	predecessor := head.Checkpoint
	if intent != nil {
		predecessor = intent.Predecessor
		if predecessor.Checkpoint.Cohort != a.journal.checkpointCohort() {
			return pendingRecoveryState{}, ErrCheckpointMismatch
		}
	} else if head.Reference != pinned {
		return pendingRecoveryState{}, ErrCheckpointMismatch
	}

	next, err := expectedPendingRecoveryCheckpoint(predecessor.Checkpoint, request, a.maxFiles)
	if err != nil {
		return pendingRecoveryState{}, err
	}
	successor := signCheckpoint(next, a.key)
	if intent != nil && intent.Successor != successor.ref() ||
		head.Reference != pinned && (intent == nil || head.Reference != successor.ref() ||
			head.PendingRecoveryReservationSHA != intent.RequestSHA256) {
		return pendingRecoveryState{}, ErrCheckpointMismatch
	}
	return pendingRecoveryState{head: head.Reference, predecessor: predecessor, successor: successor, intent: intent}, nil
}

func expectedPendingRecoveryCheckpoint(predecessor Checkpoint, request PendingRecoveryRequest, maxFiles int) (Checkpoint, error) {
	prior := predecessor
	cohort := Cohort("")
	if request.Candidate.Anchor.Cohort == CohortUnusedDeliveryPhoto {
		cohort = CohortUnusedDeliveryPhoto
	}
	if !request.validForCohort(request.Candidate.Anchor.Cohort) || prior.Cohort != cohort {
		return Checkpoint{}, ErrConflict
	}
	anchorSHA, err := AnchorDigest(request.Candidate.Anchor)
	if err != nil || commitmentDigest(prior.Commitments, anchorName(request.PriorLookup.Scope.AssetID)) != anchorSHA ||
		commitmentDigest(prior.Commitments, receiptName(request.PriorLookup, "pending")) != request.PriorPendingSHA256 ||
		commitmentDigest(prior.Commitments, receiptName(request.PriorLookup, "verified")) != "" {
		return Checkpoint{}, ErrConflict
	}
	delta := pendingDelta(request.Candidate)
	if commitmentDigest(prior.Commitments, delta.approval.Index) != "" || commitmentDigest(prior.Commitments, delta.pending.Index) != "" {
		return Checkpoint{}, ErrConflict
	}
	// The mount marker, two PENDING links, and one future VERIFIED link
	// must all fit before reserving an otherwise unrecoverable head.
	if len(prior.Commitments)+4 > maxFiles {
		return Checkpoint{}, ErrInventoryLimit
	}

	next := prior
	next.Generation++
	next.PreviousSHA256 = request.Pin.Checkpoint.SHA256
	next.PendingCount++
	next.Commitments = append(slices.Clone(prior.Commitments), delta.approval, delta.pending)
	slices.SortFunc(next.Commitments, func(left, right RecordCommitment) int { return cmp.Compare(left.Index, right.Index) })
	next.InventorySHA256 = inventoryDigestForCohort(next.JournalID, next.Commitments, next.Cohort)
	if !next.valid() {
		return Checkpoint{}, ErrIntegrity
	}
	return next, nil
}

func (a *ProtectionAuthority) commitPendingRecovery(ctx context.Context, request PendingRecoveryRequest, predecessor CheckpointRef, guard PendingRecoveryGuard) (CheckpointRef, error) {
	var result CheckpointRef
	err := a.store.locked(ctx, true, func(ctx context.Context) error {
		checkPin := func() error { return guard.CheckRecoveryPin(ctx, request.Pin) }
		if err := checkPin(); err != nil {
			return err
		}
		state, err := a.readPendingRecovery(request)
		if err != nil {
			return err
		}
		if state.predecessor.ref() != predecessor {
			return ErrCheckpointMismatch
		}
		delta := pendingDelta(request.Candidate)
		var allowedApproval RecordCommitment
		if state.intent != nil {
			allowedApproval = delta.approval
		}
		inventory, err := a.journal.captureCheckpointInventory(ctx, a.maxFiles, allowedApproval)
		if err != nil {
			return err
		}
		_, pending, err := pendingRecoveryInventory(inventory, request, state.predecessor.Checkpoint, state.successor.Checkpoint, state.intent != nil)
		if err != nil {
			return err
		}
		remainingLinks := len(state.successor.Checkpoint.Commitments) + 1 - len(inventory.commitments)
		if inventory.physicalFiles+remainingLinks > a.maxFiles {
			return ErrInventoryLimit
		}
		ref := state.successor.ref()
		if state.head == ref {
			if pending.SHA256 == "" || state.intent == nil {
				return ErrCheckpointMismatch
			}
			if err := checkPin(); err != nil {
				return err
			}
			if err := a.store.confirmReservation(ref, state.intent.RequestSHA256); err != nil {
				return err
			}
			result = ref
			return nil
		}
		if err := checkPin(); err != nil {
			return err
		}
		if state.intent == nil {
			if err := a.store.writePendingRecoveryIntent(request, state.predecessor, ref, a.key); err != nil {
				return err
			}
		} else if err := syncRoot(a.store.root); err != nil {
			return err
		}
		// Write only the two approved links. The already-committed anchor
		// is untouched. Each link is synced and authenticated on retry.
		if err := checkPin(); err != nil {
			return err
		}
		if err := a.journal.put(delta.approval.Index, request.Candidate.ApprovalChangeID); err != nil {
			return err
		}
		if err := checkPin(); err != nil {
			return err
		}
		if err := a.journal.put(delta.pending.Index, request.Candidate); err != nil {
			return err
		}
		inventory, err = a.journal.captureForCheckpoint(ctx, a.maxFiles)
		if err != nil {
			return err
		}
		if !inventoryMatchesPendingCheckpoint(inventory, state.successor.Checkpoint) {
			return ErrCheckpointMismatch
		}
		if err := checkPin(); err != nil {
			return err
		}
		if err := a.store.publishWithReservation(state.successor, ref, a.key, pendingRecoveryRequestSHA(request)); err != nil {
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

func pendingRecoveryInventory(inventory Inventory, request PendingRecoveryRequest,
	predecessor, successor Checkpoint, hasIntent bool) (PendingReceipt, PendingReceipt, error) {
	delta := pendingDelta(request.Candidate)
	full := hasIntent && inventoryMatchesPendingCheckpoint(inventory, successor)
	base := inventoryMatchesPendingCheckpoint(inventory, predecessor)
	partial := hasIntent && exactVerificationDelta(predecessor.Commitments, inventory.commitments, delta.approval.Index, delta.approval.SHA256)
	if !full && !base && !partial {
		return PendingReceipt{}, PendingReceipt{}, ErrCheckpointMismatch
	}

	var current PendingReceipt
	for _, history := range inventory.Assets {
		if history.Anchor != request.Candidate.Anchor {
			continue
		}
		priorIndex := len(history.Approvals) - 1
		if full {
			candidate := history.Approvals[priorIndex]
			if candidate.Pending.SHA256 != delta.pending.SHA256 || candidate.Pending.Pending != request.Candidate || candidate.Verified != nil || priorIndex == 0 {
				return PendingReceipt{}, PendingReceipt{}, ErrConflict
			}
			current = candidate.Pending
			priorIndex--
		}
		prior := history.Approvals[priorIndex]
		receipt := prior.Pending.Pending
		if prior.Pending.SHA256 != request.PriorPendingSHA256 || receipt.Lookup() != request.PriorLookup || prior.Verified != nil ||
			request.Candidate.PolicyRevision <= receipt.PolicyRevision || !request.Candidate.AuthorizedAt.After(receipt.AuthorizedAt) {
			return PendingReceipt{}, PendingReceipt{}, ErrConflict
		}
		return prior.Pending, current, nil
	}
	return PendingReceipt{}, PendingReceipt{}, ErrConflict
}

// ReadProtectedPendingRecovery authenticates both PENDING receipts with the
// public verification key and exact independently protected latest reference.
// The caller must independently hold the same current owner reservation and
// writer fence around any physical provider execution. This read does not
// adopt the successor as a restore pin or publish anything.
func (s *CheckpointStore) ReadProtectedPendingRecovery(ctx context.Context, journal *Directory, maxFiles int,
	request PendingRecoveryRequest, expected CheckpointRef, checkPin func(context.Context, RestorePin) error) (PendingReceipt, PendingReceipt, error) {
	if !request.valid() {
		return PendingReceipt{}, PendingReceipt{}, ErrInvalid
	}
	return s.readProtectedPendingRecovery(ctx, journal, maxFiles, request, expected, checkPin)
}

func (s *CheckpointStore) readProtectedPendingRecovery(ctx context.Context, journal *Directory, maxFiles int,
	request PendingRecoveryRequest, expected CheckpointRef, checkPin func(context.Context, RestorePin) error) (PendingReceipt, PendingReceipt, error) {
	if ctx == nil || s == nil || journal == nil || checkPin == nil || maxFiles < 1 || maxFiles > MaxInventoryFiles ||
		!request.validForCohort(journal.cohort) || !journal.acceptsAnchor(request.Candidate.Anchor) || !expected.valid() || request.Pin.Checkpoint.Generation >= math.MaxInt64-1 ||
		expected.Generation != request.Pin.Checkpoint.Generation+1 {
		return PendingReceipt{}, PendingReceipt{}, ErrInvalid
	}
	if request.Pin.JournalID != s.journalID || request.Pin.JournalSHA256 != s.descriptor {
		return PendingReceipt{}, PendingReceipt{}, ErrCheckpointMismatch
	}
	if err := s.checkSeparation(journal); err != nil {
		return PendingReceipt{}, PendingReceipt{}, err
	}
	request.Candidate = request.Candidate.normalized()
	if err := checkPin(ctx, request.Pin); err != nil {
		return PendingReceipt{}, PendingReceipt{}, err
	}
	var prior, current PendingReceipt
	err := s.locked(ctx, false, func(ctx context.Context) error {
		if err := checkPin(ctx, request.Pin); err != nil {
			return err
		}
		head, err := s.readHead()
		if err != nil {
			return err
		}
		if head.Reference != expected {
			return ErrCheckpointMismatch
		}
		intent, err := s.readPendingRecoveryIntent(request)
		if err != nil {
			return err
		}
		if intent == nil || intent.Successor != expected || head.PendingRecoveryReservationSHA != intent.RequestSHA256 {
			return ErrCheckpointMismatch
		}
		next, err := expectedPendingRecoveryCheckpoint(intent.Predecessor.Checkpoint, request, maxFiles)
		if err != nil {
			return err
		}
		if !bytes.Equal(checkpointBytes(next), checkpointBytes(head.Checkpoint.Checkpoint)) {
			return ErrCheckpointMismatch
		}
		inventory, err := journal.Capture(ctx, maxFiles)
		if err != nil {
			return err
		}
		prior, current, err = pendingRecoveryInventory(inventory, request, intent.Predecessor.Checkpoint, next, true)
		if err != nil {
			return err
		}
		if current.SHA256 == "" {
			return ErrCheckpointMismatch
		}
		return checkPin(ctx, request.Pin)
	})
	if err != nil {
		return PendingReceipt{}, PendingReceipt{}, err
	}
	return prior, current, nil
}

func inventoryMatchesPendingCheckpoint(inventory Inventory, checkpoint Checkpoint) bool {
	if inventory.Cohort != "" && inventory.Cohort != CohortUnusedDeliverySignature && inventory.Cohort != CohortUnusedDeliveryPhoto {
		return false
	}
	cohort := Cohort("")
	if inventory.Cohort == CohortUnusedDeliveryPhoto {
		cohort = CohortUnusedDeliveryPhoto
	}
	return inventory.JournalID == checkpoint.JournalID && inventory.SHA256 == checkpoint.InventorySHA256 &&
		checkpoint.Cohort == cohort &&
		len(inventory.Assets) == checkpoint.AssetCount && inventory.PendingCount == checkpoint.PendingCount &&
		inventory.VerifiedCount == checkpoint.VerifiedCount && slices.Equal(inventory.commitments, checkpoint.Commitments)
}

type pendingRecoveryIntent struct {
	Pin           RestorePin       `json:"pin"`
	Predecessor   SignedCheckpoint `json:"predecessor"`
	RequestSHA256 string           `json:"request_sha256"`
	Successor     CheckpointRef    `json:"successor"`
	Signature     string           `json:"signature"`
}

func pendingRecoveryIntentBytes(intent pendingRecoveryIntent) []byte {
	intent.Signature = ""
	encoded, _ := json.Marshal(intent)
	return append([]byte("p4u-media-erasure-pending-recovery-intent-v1\n"), encoded...)
}

func pendingRecoveryRequestSHA(request PendingRecoveryRequest) string {
	encoded, _ := json.Marshal(request)
	return digest(append([]byte("p4u-media-erasure-pending-recovery-request-v1\n"), encoded...))
}

func (s *CheckpointStore) readPendingRecoveryIntent(request PendingRecoveryRequest) (*pendingRecoveryIntent, error) {
	var intent pendingRecoveryIntent
	found, err := s.readIndependentRecoveryRecord(recoveryIntentIndex(request.Pin.Checkpoint), &intent)
	if err != nil || !found {
		return nil, err
	}
	signature, err := hex.DecodeString(intent.Signature)
	if err != nil || intent.Signature != hex.EncodeToString(signature) ||
		!ed25519.Verify(s.verifier, pendingRecoveryIntentBytes(intent), signature) ||
		!intent.Pin.Valid() || intent.Pin.JournalID != s.journalID || intent.Pin.JournalSHA256 != s.descriptor ||
		intent.Predecessor.Checkpoint.JournalID != s.journalID || verifyCheckpoint(intent.Predecessor, intent.Pin.Checkpoint, s.verifier) != nil ||
		!validDigest(intent.RequestSHA256) || !intent.Successor.valid() || intent.Successor.Generation != intent.Pin.Checkpoint.Generation+1 {
		return nil, ErrIntegrity
	}
	if intent.Pin != request.Pin || intent.RequestSHA256 != pendingRecoveryRequestSHA(request) {
		return nil, ErrConflict
	}
	return &intent, nil
}

func (s *CheckpointStore) writePendingRecoveryIntent(request PendingRecoveryRequest, predecessor SignedCheckpoint, successor CheckpointRef, signer ed25519.PrivateKey) error {
	intent := pendingRecoveryIntent{
		Pin: request.Pin, Predecessor: predecessor, RequestSHA256: pendingRecoveryRequestSHA(request), Successor: successor,
	}
	intent.Signature = hex.EncodeToString(ed25519.Sign(signer, pendingRecoveryIntentBytes(intent)))
	data, err := json.Marshal(intent)
	if err != nil || len(data) > maxRecoveryIntentBytes {
		return ErrIntegrity
	}
	if err := s.writeIndependentRecoveryRecord(recoveryIntentIndex(request.Pin.Checkpoint), data); err != nil {
		return err
	}
	stored, err := s.readPendingRecoveryIntent(request)
	if err != nil {
		return err
	}
	if stored == nil || stored.Signature != intent.Signature {
		return ErrIntegrity
	}
	return nil
}
