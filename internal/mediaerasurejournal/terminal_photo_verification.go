//go:build linux || darwin

package mediaerasurejournal

import (
	"context"
	"encoding/json"
	"time"
)

// TerminalPhotoErasureVerification is a checkpoint-sealed observation of the
// exact terminal scope. It is distinct from the executor's private receipt
// and cannot authorize ordinary restore admission by itself.
type TerminalPhotoErasureVerification struct {
	IntentSHA256         string    `json:"intent_sha256"`
	ReceiptSHA256        string    `json:"receipt_sha256"`
	EmptyInventorySHA256 string    `json:"empty_inventory_sha256"`
	ObservedAt           time.Time `json:"observed_at"`
}

func (v TerminalPhotoErasureVerification) SHA256() string {
	body, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return digest(append([]byte("p4u-media-terminal-photo-verified-erasure-v1\n"), body...))
}

func (v TerminalPhotoErasureVerification) validFor(intent TerminalPhotoErasureIntent) bool {
	return intent.Valid() && v.IntentSHA256 == intent.verificationIntentSHA256() &&
		validDigest(v.ReceiptSHA256) && validDigest(v.EmptyInventorySHA256) &&
		validTime(v.ObservedAt) && v.ObservedAt == v.ObservedAt.UTC()
}

func (i TerminalPhotoErasureIntent) verificationIntentSHA256() string {
	body, _ := json.Marshal(i)
	return digest(append([]byte("p4u-media-terminal-photo-erasure-intent-v1\n"), body...))
}

func sameTerminalPhotoVerification(a, b *TerminalPhotoErasureVerification) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// SealTerminalPhotoErasureVerification records an independent read-only
// observation while the current owner and evidence authority is held. The
// caller must re-observe storage on each attempt. The first protected
// observation is preserved on exact retries and the restore fence remains.
func (a *ProtectionAuthority) SealTerminalPhotoErasureVerification(ctx context.Context, intent TerminalPhotoErasureIntent,
	receiptSHA256, emptyInventorySHA256 string, observedAt time.Time, guard TerminalPhotoErasureGuard) (TerminalPhotoErasureVerification, error) {
	candidate := TerminalPhotoErasureVerification{IntentSHA256: intent.verificationIntentSHA256(),
		ReceiptSHA256: receiptSHA256, EmptyInventorySHA256: emptyInventorySHA256, ObservedAt: observedAt}
	if ctx == nil || a == nil || a.journal == nil || a.store == nil || guard == nil ||
		a.journal.cohort != CohortUnusedDeliveryPhoto || !candidate.validFor(intent) {
		return TerminalPhotoErasureVerification{}, ErrInvalid
	}
	if intent.Pin.JournalID != a.store.journalID || intent.Pin.JournalSHA256 != a.store.descriptor {
		return TerminalPhotoErasureVerification{}, ErrCheckpointMismatch
	}
	var sealed TerminalPhotoErasureVerification
	err := guard.WithTerminalPhotoErasureAuthority(ctx, intent, func(held context.Context, check func(context.Context) error) error {
		if held == nil || check == nil {
			return ErrInvalid
		}
		return a.store.locked(held, true, func(ctx context.Context) error {
			if err := check(ctx); err != nil {
				return err
			}
			head, err := a.store.readHead()
			if err != nil {
				return err
			}
			if head.TerminalPhotoErasure == nil || *head.TerminalPhotoErasure != intent {
				return ErrCheckpointMismatch
			}
			inventory, err := a.journal.captureForCheckpoint(ctx, a.maxFiles)
			if err != nil {
				return err
			}
			if !inventoryMatchesPendingCheckpoint(inventory, head.Checkpoint.Checkpoint) {
				return ErrCheckpointMismatch
			}
			if err := check(ctx); err != nil {
				return err
			}
			if prior := head.TerminalPhotoVerification; prior != nil {
				if prior.ReceiptSHA256 != candidate.ReceiptSHA256 || prior.EmptyInventorySHA256 != candidate.EmptyInventorySHA256 ||
					candidate.ObservedAt.Before(prior.ObservedAt) {
					return ErrConflict
				}
				err = a.store.confirmHead(head)
			} else {
				head.TerminalPhotoVerification = &candidate
				err = a.store.publishHead(head, a.key)
			}
			if err == nil {
				sealed = *head.TerminalPhotoVerification
			}
			return err
		})
	})
	if err != nil {
		return TerminalPhotoErasureVerification{}, err
	}
	if !sealed.validFor(intent) {
		return TerminalPhotoErasureVerification{}, ErrUnavailable
	}
	return sealed, ctx.Err()
}

// ReadTerminalPhotoErasureVerification authenticates the exact signed
// observation from the independent head for terminal restore reconciliation.
func (s *CheckpointStore) ReadTerminalPhotoErasureVerification(ctx context.Context, intent TerminalPhotoErasureIntent) (TerminalPhotoErasureVerification, error) {
	if ctx == nil || s == nil || !intent.Valid() {
		return TerminalPhotoErasureVerification{}, ErrInvalid
	}
	if intent.Pin.JournalID != s.journalID || intent.Pin.JournalSHA256 != s.descriptor {
		return TerminalPhotoErasureVerification{}, ErrCheckpointMismatch
	}
	var proof TerminalPhotoErasureVerification
	err := s.locked(ctx, false, func(context.Context) error {
		head, err := s.readHead()
		if err != nil {
			return err
		}
		if head.TerminalPhotoErasure == nil || *head.TerminalPhotoErasure != intent || head.TerminalPhotoVerification == nil {
			return ErrCheckpointMismatch
		}
		if err := s.confirmHead(head); err != nil {
			return err
		}
		proof = *head.TerminalPhotoVerification
		return nil
	})
	if err != nil {
		return TerminalPhotoErasureVerification{}, err
	}
	return proof, ctx.Err()
}
