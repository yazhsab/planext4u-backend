//go:build linux || darwin

package mediaerasurejournal

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"math"
	"slices"
	"strings"
)

// ReceiptProtector is the worker's exact synchronous durability boundary.
// An empty verifiedSHA requests protection of only the pending receipt.
type ReceiptProtector interface {
	ProtectReceipt(ctx context.Context, journalID, journalDescriptor string, lookup Lookup, pendingSHA, verifiedSHA string) error
}

// ProtectionAuthority owns the signer and protected store. Keep these outside
// the worker process and outside the media data being restored.
type ProtectionAuthority struct {
	journal  *Directory
	store    *CheckpointStore
	key      ed25519.PrivateKey
	maxFiles int
}

var _ ReceiptProtector = (*ProtectionAuthority)(nil)

func NewProtectionAuthority(journal *Directory, store *CheckpointStore, maxFiles int, signingKey ed25519.PrivateKey) (*ProtectionAuthority, error) {
	if journal == nil || store == nil || maxFiles < 1 || maxFiles > MaxInventoryFiles || !validSigningKey(signingKey) ||
		!bytes.Equal(signingKey.Public().(ed25519.PublicKey), store.verifier) {
		return nil, ErrInvalid
	}
	if err := store.checkSeparation(journal); err != nil {
		return nil, err
	}
	return &ProtectionAuthority{journal: journal, store: store, key: bytes.Clone(signingKey), maxFiles: maxFiles}, nil
}

type protectionTarget struct {
	JournalID         string `json:"journal_id"`
	JournalDescriptor string `json:"journal_descriptor_sha256"`
	Lookup            Lookup `json:"lookup"`
	PendingSHA256     string `json:"pending_sha256"`
	VerifiedSHA256    string `json:"verified_sha256,omitempty"`
}

func (target protectionTarget) valid() bool {
	return canonicalUUID(target.JournalID) && validDigest(target.JournalDescriptor) && target.Lookup.valid() &&
		validDigest(target.PendingSHA256) && (target.VerifiedSHA256 == "" || validDigest(target.VerifiedSHA256))
}

func (a *ProtectionAuthority) ProtectReceipt(ctx context.Context, journalID, journalDescriptor string, lookup Lookup, pendingSHA, verifiedSHA string) error {
	_, err := a.protect(ctx, protectionTarget{
		JournalID: journalID, JournalDescriptor: journalDescriptor, Lookup: lookup,
		PendingSHA256: pendingSHA, VerifiedSHA256: verifiedSHA,
	})
	return err
}

func (a *ProtectionAuthority) protect(ctx context.Context, target protectionTarget) (CheckpointRef, error) {
	if !target.valid() {
		return CheckpointRef{}, ErrInvalid
	}
	if target.JournalID != a.store.journalID || target.JournalDescriptor != a.store.descriptor {
		return CheckpointRef{}, ErrConflict
	}
	var protected CheckpointRef
	err := a.store.locked(ctx, true, func(ctx context.Context) error {
		head, err := a.store.readHead()
		if err != nil {
			return err
		}
		if head.Checkpoint.Checkpoint.Cohort != a.journal.checkpointCohort() {
			return ErrCheckpointMismatch
		}
		if head.recoveryFenced() {
			return ErrConflict
		}
		if err := a.store.requireUnreservedHead(head.Reference); err != nil {
			return err
		}
		inventory, err := a.journal.captureForCheckpoint(ctx, a.maxFiles)
		if err != nil {
			return err
		}
		if !preservesCommitments(head.Checkpoint.Checkpoint.Commitments, inventory.commitments) {
			return ErrCheckpointMismatch
		}
		if !target.matches(inventory) {
			return ErrConflict
		}
		if target.committed(head.Checkpoint.Checkpoint.Commitments) {
			// The response to the previous caller may have been lost after
			// rename and before sync. Confirm durability again on retry.
			if err := a.store.confirm(head.Reference); err != nil {
				return err
			}
			protected = head.Reference
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if head.Reference.Generation == math.MaxUint64 {
			return ErrConflict
		}
		sealed := sealInventory(inventory, head.Reference, a.key, head.Checkpoint.Checkpoint.TerminalPhotos)
		ref := sealed.ref()
		if !target.committed(sealed.Checkpoint.Commitments) {
			return ErrIntegrity
		}
		if err := a.store.publish(sealed, ref, a.key); err != nil {
			return err
		}
		protected = ref
		return nil
	})
	if err != nil {
		return CheckpointRef{}, err
	}
	return protected, nil
}

func (target protectionTarget) matches(inventory Inventory) bool {
	assetIndex, found := slices.BinarySearchFunc(inventory.Assets, target.Lookup.Scope.AssetID, func(history AssetHistory, assetID string) int {
		return strings.Compare(history.Anchor.Scope.AssetID, assetID)
	})
	if !found || inventory.JournalID != target.JournalID {
		return false
	}
	history := inventory.Assets[assetIndex]
	if history.Anchor.Scope != target.Lookup.Scope {
		return false
	}
	for _, status := range history.Approvals {
		if status.Pending.Pending.Lookup() != target.Lookup {
			continue
		}
		return status.Pending.SHA256 == target.PendingSHA256 &&
			(target.VerifiedSHA256 == "" || status.Verified != nil && status.Verified.SHA256 == target.VerifiedSHA256)
	}
	return false
}

func (target protectionTarget) committed(records []RecordCommitment) bool {
	matches := func(phase, sum string) bool {
		name := receiptName(target.Lookup, phase)
		i, found := slices.BinarySearchFunc(records, name, func(record RecordCommitment, index string) int {
			return strings.Compare(record.Index, index)
		})
		return found && records[i].SHA256 == sum
	}
	return matches("pending", target.PendingSHA256) && (target.VerifiedSHA256 == "" || matches("verified", target.VerifiedSHA256))
}
