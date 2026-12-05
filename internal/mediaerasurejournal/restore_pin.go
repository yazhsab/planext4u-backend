//go:build linux || darwin

package mediaerasurejournal

import (
	"bytes"
	"context"
	"io"
	"math"
	"os"
	"path/filepath"
)

const maxRestorePinBytes = 2048

type RestoreScope struct {
	TenantID        string `json:"tenant_id"`
	Country         string `json:"country"`
	NamespaceID     string `json:"namespace_id"`
	NamespaceSHA256 string `json:"namespace_sha256"`
}

// RestorePin is provisioned independently for an exact restore incident.
// Keep it outside both the journal and the protected checkpoint directory.
type RestorePin struct {
	RestoreID     string        `json:"restore_id"`
	Scope         RestoreScope  `json:"scope"`
	JournalID     string        `json:"journal_id"`
	JournalSHA256 string        `json:"journal_descriptor_sha256"`
	Checkpoint    CheckpointRef `json:"checkpoint"`
}

func (p RestorePin) Valid() bool {
	return canonicalUUID(p.RestoreID) && canonicalUUID(p.Scope.TenantID) && canonicalUUID(p.Scope.NamespaceID) &&
		canonicalUUID(p.JournalID) && p.JournalID != p.Scope.NamespaceID &&
		(p.Scope.Country == "IN" || p.Scope.Country == "NG") &&
		validDigest(p.Scope.NamespaceSHA256) && validDigest(p.JournalSHA256) &&
		p.Checkpoint.valid() && p.Checkpoint.Generation <= math.MaxInt64
}

// ReadRestorePin reads one bounded canonical JSON file mounted by the
// independent restore authority. Unknown/duplicate fields and noncanonical
// encodings cannot change which exact checkpoint or incident is selected.
func ReadRestorePin(path string) (RestorePin, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return RestorePin{}, ErrInvalid
	}
	info, err := os.Lstat(path)
	if err != nil || !privateFile(info) || info.Size() <= 0 || info.Size() > maxRestorePinBytes {
		return RestorePin{}, ErrUnavailable
	}
	file, err := os.Open(path)
	if err != nil {
		return RestorePin{}, ErrUnavailable
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !privateFile(opened) || !os.SameFile(info, opened) {
		return RestorePin{}, ErrUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(file, maxRestorePinBytes+1))
	if err != nil || int64(len(data)) != info.Size() {
		return RestorePin{}, ErrUnavailable
	}
	var pin RestorePin
	if !canonicalJSON(bytes.TrimSpace(data), &pin) || !pin.Valid() {
		return RestorePin{}, ErrIntegrity
	}
	return pin, nil
}

// PinnedLatest checks the authenticated independent store against the exact
// incident pin. Pending recovery and unadopted completion heads both block
// ordinary startup.
func (s *CheckpointStore) PinnedLatest(ctx context.Context, pin RestorePin) (SignedCheckpoint, error) {
	return s.pinnedLatest(ctx, pin, false)
}

// PinnedRestoreLatest permits the staged restore operation to reconcile the
// exact signed successor incident before ordinary admission is restored.
// The caller must still authenticate the mounted pin and reconcile owner state.
func (s *CheckpointStore) PinnedRestoreLatest(ctx context.Context, pin RestorePin) (SignedCheckpoint, error) {
	return s.pinnedLatest(ctx, pin, true)
}

func (s *CheckpointStore) pinnedLatest(ctx context.Context, pin RestorePin, stagedRestore bool) (SignedCheckpoint, error) {
	if s == nil || !pin.Valid() {
		return SignedCheckpoint{}, ErrInvalid
	}
	if pin.JournalID != s.journalID || pin.JournalSHA256 != s.descriptor {
		return SignedCheckpoint{}, ErrCheckpointMismatch
	}
	var checkpoint SignedCheckpoint
	err := s.locked(ctx, false, func(context.Context) error {
		head, err := s.readHead()
		if err != nil {
			return err
		}
		if head.Reference != pin.Checkpoint || !head.Checkpoint.Checkpoint.terminalPhotoPinMatches(pin) || head.TerminalPhotoErasure != nil || head.PendingRecoveryReservationSHA != "" ||
			(head.RecoveryCompletion != nil && (!stagedRestore || head.RecoveryCompletion.Successor != pin)) {
			return ErrCheckpointMismatch
		}
		checkpoint = head.Checkpoint
		return nil
	})
	if err != nil {
		return SignedCheckpoint{}, err
	}
	return checkpoint, nil
}
