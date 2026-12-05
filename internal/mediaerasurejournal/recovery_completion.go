//go:build linux || darwin

package mediaerasurejournal

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
)

// RecoveryCompletionGuard authenticates the exact independently mounted
// successor pin and holds owner proof that the exact verified asset was
// reconciled in that incident throughout apply. Other assets may keep the
// namespace quarantined. CheckRecoveryPin must not take the store lock.
// Operators must quiesce independent pin writers during adoption.
type RecoveryCompletionGuard interface {
	CheckRecoveryPin(context.Context, RestorePin) error
	WithReconciledRecoverySuccessor(ctx context.Context, pin RestorePin, inventorySHA256, verifiedReceiptSHA256 string, apply func(context.Context) error) error
}

type recoveryCompletionFence struct {
	Successor             RestorePin `json:"successor"`
	RequestSHA256         string     `json:"request_sha256"`
	VerifiedReceiptSHA256 string     `json:"verified_receipt_sha256"`
}

func recoveryCompletionFor(source RestorePin, successorRestoreID string, ref CheckpointRef, requestSHA, verifiedReceiptSHA string) recoveryCompletionFence {
	source.RestoreID = successorRestoreID
	source.Checkpoint = ref
	return recoveryCompletionFence{Successor: source, RequestSHA256: requestSHA, VerifiedReceiptSHA256: verifiedReceiptSHA}
}

func sameRecoveryCompletion(a, b *recoveryCompletionFence) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (s *CheckpointStore) validCompletion(head protectedHead, completion recoveryCompletionFence) bool {
	pin := completion.Successor
	return pin.Valid() && pin.JournalID == s.journalID && pin.JournalSHA256 == s.descriptor &&
		pin.Checkpoint == head.Reference && validDigest(completion.RequestSHA256) && validDigest(completion.VerifiedReceiptSHA256) &&
		slices.ContainsFunc(head.Checkpoint.Checkpoint.Commitments, func(record RecordCommitment) bool {
			return strings.HasPrefix(record.Index, "verified-") && record.SHA256 == completion.VerifiedReceiptSHA256
		})
}

// AdoptVerifiedRecoveryCompletion clears only the exact authenticated
// completion fence after independent pin adoption and exact owner asset
// reconciliation. It rechecks the signed inventory, then rewrites the same
// reference in the ordinary head format. It never moves the pin or releases
// owner state.
func (a *ProtectionAuthority) AdoptVerifiedRecoveryCompletion(ctx context.Context, pin RestorePin, guard RecoveryCompletionGuard) error {
	if ctx == nil || a == nil || a.journal == nil || a.journal.cohort != CohortUnusedDeliverySignature || guard == nil || !pin.Valid() {
		return ErrInvalid
	}
	return a.adoptVerifiedRecoveryCompletion(ctx, pin, guard)
}

func (a *ProtectionAuthority) adoptVerifiedRecoveryCompletion(ctx context.Context, pin RestorePin, guard RecoveryCompletionGuard) error {
	if pin.JournalID != a.store.journalID || pin.JournalSHA256 != a.store.descriptor {
		return ErrCheckpointMismatch
	}
	if err := guard.CheckRecoveryPin(ctx, pin); err != nil {
		return err
	}
	var inventorySHA string
	var expected recoveryCompletionFence
	if err := a.store.locked(ctx, false, func(context.Context) error {
		head, completion, _, err := a.store.readCompletionAdoption(pin)
		if err == nil && head.Checkpoint.Checkpoint.Cohort != a.journal.checkpointCohort() {
			return ErrCheckpointMismatch
		}
		inventorySHA, expected = head.Checkpoint.Checkpoint.InventorySHA256, completion
		return err
	}); err != nil {
		return err
	}
	var adopted bool
	if err := guard.WithReconciledRecoverySuccessor(ctx, pin, inventorySHA, expected.VerifiedReceiptSHA256, func(ctx context.Context) error {
		return a.store.locked(ctx, true, func(ctx context.Context) error {
			checkPin := func() error { return guard.CheckRecoveryPin(ctx, pin) }
			if err := checkPin(); err != nil {
				return err
			}
			head, completion, hasIntent, err := a.store.readCompletionAdoption(pin)
			if err != nil {
				return err
			}
			if head.Checkpoint.Checkpoint.Cohort != a.journal.checkpointCohort() {
				return ErrCheckpointMismatch
			}
			if completion != expected {
				return ErrCheckpointMismatch
			}
			inventory, err := a.journal.captureForCheckpoint(ctx, a.maxFiles)
			if err != nil {
				return err
			}
			if inventory.SHA256 != inventorySHA || !inventoryMatchesPendingCheckpoint(inventory, head.Checkpoint.Checkpoint) {
				return ErrCheckpointMismatch
			}
			if err := checkPin(); err != nil {
				return err
			}
			if head.RecoveryCompletion == nil {
				if err := a.store.confirm(pin.Checkpoint); err != nil {
					return err
				}
				adopted = true
				return nil
			}
			if !hasIntent {
				if err := a.store.writeCompletionAdoptionIntent(completion, a.key); err != nil {
					return err
				}
			} else if err := syncRoot(a.store.root); err != nil {
				return err
			}
			if err := checkPin(); err != nil {
				return err
			}
			if err := a.store.publish(head.Checkpoint, head.Reference, a.key); err != nil {
				return err
			}
			adopted = true
			return nil
		})
	}); err != nil {
		return err
	}
	if !adopted {
		return ErrUnavailable
	}
	return nil
}

type completionAdoptionIntent struct {
	Completion recoveryCompletionFence `json:"completion"`
	Signature  string                  `json:"signature"`
}

func completionAdoptionName(ref CheckpointRef) string {
	return "completion-adoption-" + ref.SHA256
}

func completionAdoptionBytes(intent completionAdoptionIntent) []byte {
	intent.Signature = ""
	encoded, _ := json.Marshal(intent)
	return append([]byte("p4u-media-erasure-completion-adoption-v1\n"), encoded...)
}

func (s *CheckpointStore) readCompletionAdoption(pin RestorePin) (protectedHead, recoveryCompletionFence, bool, error) {
	head, err := s.readHead()
	if err != nil {
		return protectedHead{}, recoveryCompletionFence{}, false, err
	}
	if head.Reference != pin.Checkpoint || head.TerminalPhotoErasure != nil || head.PendingRecoveryReservationSHA != "" ||
		(head.RecoveryCompletion != nil && head.RecoveryCompletion.Successor != pin) {
		return protectedHead{}, recoveryCompletionFence{}, false, ErrCheckpointMismatch
	}
	intent, err := s.readCompletionAdoptionIntent(pin)
	if err != nil {
		return protectedHead{}, recoveryCompletionFence{}, false, err
	}
	if head.RecoveryCompletion != nil {
		if intent != nil && *head.RecoveryCompletion != intent.Completion {
			return protectedHead{}, recoveryCompletionFence{}, false, ErrConflict
		}
		return head, *head.RecoveryCompletion, intent != nil, nil
	}
	if intent == nil || !s.validCompletion(head, intent.Completion) {
		return protectedHead{}, recoveryCompletionFence{}, false, ErrConflict
	}
	return head, intent.Completion, true, nil
}

func (s *CheckpointStore) readCompletionAdoptionIntent(pin RestorePin) (*completionAdoptionIntent, error) {
	var intent completionAdoptionIntent
	found, err := s.readIndependentRecoveryRecord(completionAdoptionName(pin.Checkpoint), &intent)
	if err != nil || !found {
		return nil, err
	}
	signature, err := hex.DecodeString(intent.Signature)
	if err != nil || intent.Signature != hex.EncodeToString(signature) ||
		!ed25519.Verify(s.verifier, completionAdoptionBytes(intent), signature) ||
		intent.Completion.Successor != pin || !validDigest(intent.Completion.RequestSHA256) || !validDigest(intent.Completion.VerifiedReceiptSHA256) {
		return nil, ErrIntegrity
	}
	return &intent, nil
}

func (s *CheckpointStore) writeCompletionAdoptionIntent(completion recoveryCompletionFence, signer ed25519.PrivateKey) error {
	intent := completionAdoptionIntent{Completion: completion}
	intent.Signature = hex.EncodeToString(ed25519.Sign(signer, completionAdoptionBytes(intent)))
	data, err := json.Marshal(intent)
	if err != nil {
		return ErrIntegrity
	}
	if err := s.writeIndependentRecoveryRecord(completionAdoptionName(completion.Successor.Checkpoint), data); err != nil {
		return err
	}
	stored, err := s.readCompletionAdoptionIntent(completion.Successor)
	if err != nil {
		return err
	}
	if stored == nil || *stored != intent {
		return ErrIntegrity
	}
	return nil
}
