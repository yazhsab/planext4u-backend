//go:build linux || darwin

package mediaerasurejournal

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"math"
	"slices"
	"strings"
)

type terminalPhotoAdoption struct {
	Intent       TerminalPhotoErasureIntent       `json:"intent"`
	Verification TerminalPhotoErasureVerification `json:"verification"`
	Successor    RestorePin                       `json:"successor"`
	Signature    string                           `json:"signature"`
}

func terminalPhotoAdoptionName(intent TerminalPhotoErasureIntent) string {
	return "terminal-photo-adoption-" + intent.verificationIntentSHA256()
}

func (r terminalPhotoAdoption) signingBytes() []byte {
	r.Signature = ""
	body, _ := json.Marshal(r)
	return append([]byte("p4u-media-terminal-photo-adoption-v1\n"), body...)
}

func (s *CheckpointStore) readTerminalPhotoAdoption(intent TerminalPhotoErasureIntent) (*terminalPhotoAdoption, error) {
	var adoption terminalPhotoAdoption
	exists, err := s.readIndependentRecoveryRecord(terminalPhotoAdoptionName(intent), &adoption)
	if err != nil || !exists {
		return nil, err
	}
	pin := adoption.Successor
	signature, err := hex.DecodeString(adoption.Signature)
	if err != nil || adoption.Signature != hex.EncodeToString(signature) || !ed25519.Verify(s.verifier, adoption.signingBytes(), signature) ||
		adoption.Intent != intent || !adoption.Verification.validFor(intent) ||
		!pin.Valid() || pin.RestoreID == intent.Pin.RestoreID || pin.Scope != intent.Pin.Scope || pin.JournalID != s.journalID || pin.JournalSHA256 != s.descriptor ||
		pin.Checkpoint.Generation != intent.Pin.Checkpoint.Generation+1 {
		return nil, ErrIntegrity
	}
	return &adoption, nil
}

// AdoptTerminalPhotoErasure publishes a successor that binds the sealed
// verification to the owner's durable receipt. The owner must hold its scope
// lock while check proves the exact signed receipt set and verifies the mounted
// inputs. check must not acquire the checkpoint-store lock.
func (a *ProtectionAuthority) AdoptTerminalPhotoErasure(ctx context.Context, intent TerminalPhotoErasureIntent,
	restoreID string, check func(context.Context, TerminalPhotoErasureVerification, string) error) (RestorePin, error) {
	if ctx == nil || a == nil || a.store == nil || a.journal == nil || check == nil ||
		!intent.Valid() || !canonicalUUID(restoreID) || restoreID == intent.Pin.RestoreID ||
		intent.Pin.Checkpoint.Generation >= math.MaxInt64 || a.journal.cohort != CohortUnusedDeliveryPhoto {
		return RestorePin{}, ErrInvalid
	}
	store := a.store
	if intent.Pin.JournalID != store.journalID || intent.Pin.JournalSHA256 != store.descriptor {
		return RestorePin{}, ErrCheckpointMismatch
	}
	var result RestorePin
	err := store.locked(ctx, true, func(ctx context.Context) error {
		head, err := store.readHead()
		if err != nil {
			return err
		}
		archived, err := store.readTerminalPhotoAdoption(intent)
		if err != nil {
			return err
		}
		if archived != nil && archived.Successor.RestoreID != restoreID {
			return ErrConflict
		}
		inventory, err := a.journal.captureForCheckpoint(ctx, a.maxFiles)
		if err != nil {
			return err
		}
		checkpoint := head.Checkpoint.Checkpoint
		if !inventoryMatchesPendingCheckpoint(inventory, checkpoint) {
			return ErrCheckpointMismatch
		}
		if head.Reference != intent.Pin.Checkpoint {
			if archived == nil || archived.Successor.Checkpoint != head.Reference || head.recoveryFenced() {
				return ErrCheckpointMismatch
			}
			receipts, err := checkpoint.TerminalPhotoReceiptsSHA256(intent.Pin.Scope)
			if err != nil || receipts == "" || !slices.Contains(checkpoint.TerminalPhotos, terminalPhotoRecord(intent, archived.Verification, restoreID)) {
				return ErrCheckpointMismatch
			}
			if err := check(ctx, archived.Verification, receipts); err != nil {
				return err
			}
			result = archived.Successor
			return store.confirmHead(head)
		}
		if head.TerminalPhotoErasure == nil || *head.TerminalPhotoErasure != intent || head.TerminalPhotoVerification == nil {
			return ErrCheckpointMismatch
		}
		proof := *head.TerminalPhotoVerification
		checkpoint.TerminalPhotos = append(slices.Clone(checkpoint.TerminalPhotos), terminalPhotoRecord(intent, proof, restoreID))
		slices.SortFunc(checkpoint.TerminalPhotos, func(a, b TerminalPhotoCheckpointRecord) int {
			return strings.Compare(a.index(), b.index())
		})
		checkpoint.Generation++
		checkpoint.PreviousSHA256 = head.Reference.SHA256
		if !checkpoint.valid() {
			return ErrIntegrity
		}
		receipts, err := checkpoint.TerminalPhotoReceiptsSHA256(intent.Pin.Scope)
		if err != nil {
			return err
		}
		if err := check(ctx, proof, receipts); err != nil {
			return err
		}
		sealed := signCheckpoint(checkpoint, a.key)
		successor := intent.Pin
		successor.RestoreID = restoreID
		successor.Checkpoint = sealed.ref()
		if archived == nil {
			adoption := terminalPhotoAdoption{Intent: intent, Verification: proof, Successor: successor}
			adoption.Signature = hex.EncodeToString(ed25519.Sign(a.key, adoption.signingBytes()))
			body, err := json.Marshal(adoption)
			if err != nil {
				return ErrIntegrity
			}
			if err := store.writeIndependentRecoveryRecord(terminalPhotoAdoptionName(intent), body); err != nil {
				return err
			}
		} else if archived.Successor != successor || archived.Verification != proof {
			return ErrConflict
		} else if err := syncRoot(store.root); err != nil {
			return err
		}
		if err := check(ctx, proof, receipts); err != nil {
			return err
		}
		result = successor
		return store.publish(sealed, successor.Checkpoint, a.key)
	})
	if err != nil {
		return RestorePin{}, err
	}
	return result, ctx.Err()
}

func terminalPhotoRecord(intent TerminalPhotoErasureIntent, proof TerminalPhotoErasureVerification, restoreID string) TerminalPhotoCheckpointRecord {
	return TerminalPhotoCheckpointRecord{
		Scope: intent.Pin.Scope, AssetID: intent.Asset.AssetID, VerificationSHA256: proof.SHA256(),
		RestoreID: restoreID, AdoptedGeneration: intent.Pin.Checkpoint.Generation + 1,
	}
}

// WithAdoptedTerminalPhotoVerification proves that the exact archived
// observation belongs to the current independently pinned checkpoint history.
// Keep the shared store lock until the owner transaction commits its replay.
func (s *CheckpointStore) WithAdoptedTerminalPhotoVerification(ctx context.Context, pin RestorePin,
	intent TerminalPhotoErasureIntent, apply func(context.Context, TerminalPhotoErasureVerification) error) error {
	if ctx == nil || s == nil || apply == nil || !pin.Valid() || !intent.Valid() ||
		pin.Scope != intent.Pin.Scope || pin.JournalID != s.journalID || pin.JournalSHA256 != s.descriptor ||
		intent.Pin.JournalID != s.journalID || intent.Pin.JournalSHA256 != s.descriptor ||
		pin.Checkpoint.Generation <= intent.Pin.Checkpoint.Generation {
		return ErrInvalid
	}
	return s.locked(ctx, false, func(ctx context.Context) error {
		head, err := s.readHead()
		if err != nil {
			return err
		}
		checkpoint := head.Checkpoint.Checkpoint
		if head.Reference != pin.Checkpoint || head.recoveryFenced() || !checkpoint.terminalPhotoPinMatches(pin) {
			return ErrCheckpointMismatch
		}
		adopted, err := s.readTerminalPhotoAdoption(intent)
		if err != nil {
			return err
		}
		if adopted == nil || (adopted.Successor.Checkpoint.Generation == pin.Checkpoint.Generation && adopted.Successor != pin) ||
			!slices.Contains(checkpoint.TerminalPhotos, terminalPhotoRecord(intent, adopted.Verification, adopted.Successor.RestoreID)) {
			return ErrCheckpointMismatch
		}
		return apply(ctx, adopted.Verification)
	})
}
