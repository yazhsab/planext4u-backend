//go:build linux || darwin

package mediaerasurejournal

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
)

const (
	storeLockName = "checkpoint.lock"
	storeHeadName = "checkpoint.latest"
	maxHeadBytes  = MaxInventoryFiles*192 + maxTerminalPhotoRecords*512 + 4096
	storeBudget   = 15 * time.Second
)

// CheckpointStore is the authenticated latest head on independently
// protected storage. The directory and journal must have separate failure
// domains. The store does not claim to detect rollback of its own volume.
type CheckpointStore struct {
	root       *os.Root
	path       string
	journalID  string
	descriptor string
	verifier   ed25519.PublicKey
}

type protectedHead struct {
	Checkpoint                    SignedCheckpoint                  `json:"checkpoint"`
	Reference                     CheckpointRef                     `json:"reference"`
	PendingRecoveryReservationSHA string                            `json:"pending_recovery_reservation_sha256,omitempty"`
	RecoveryCompletion            *recoveryCompletionFence          `json:"recovery_completion,omitempty"`
	TerminalPhotoErasure          *TerminalPhotoErasureIntent       `json:"terminal_photo_erasure,omitempty"`
	TerminalPhotoVerification     *TerminalPhotoErasureVerification `json:"terminal_photo_verification,omitempty"`
	Seal                          string                            `json:"seal"`
}

type headBinding struct {
	JournalID                     string                            `json:"journal_id"`
	Descriptor                    string                            `json:"descriptor_sha256"`
	Reference                     CheckpointRef                     `json:"reference"`
	PendingRecoveryReservationSHA string                            `json:"pending_recovery_reservation_sha256,omitempty"`
	RecoveryCompletion            *recoveryCompletionFence          `json:"recovery_completion,omitempty"`
	TerminalPhotoErasure          *TerminalPhotoErasureIntent       `json:"terminal_photo_erasure,omitempty"`
	TerminalPhotoVerification     *TerminalPhotoErasureVerification `json:"terminal_photo_verification,omitempty"`
}

// ProvisionCheckpointStore explicitly provisions a new private directory
// while journal writers are quiesced. A used directory with a missing head
// is never reinitialized. Repeating successful provisioning is read-only.
func ProvisionCheckpointStore(ctx context.Context, path, descriptor string, journal *Directory, maxFiles int, signingKey ed25519.PrivateKey) error {
	if ctx == nil || journal == nil || !validSigningKey(signingKey) {
		return ErrInvalid
	}
	store, err := openCheckpointRoot(path, journal.JournalID(), descriptor, signingKey.Public().(ed25519.PublicKey))
	if err != nil {
		return err
	}
	defer store.Close()
	if err := store.checkSeparation(journal); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := store.root.Lstat(storeLockName); err == nil {
		head, _, err := store.Latest(ctx)
		if err == nil && head.Checkpoint.Cohort != journal.checkpointCohort() {
			return ErrCheckpointMismatch
		}
		return err
	} else if !errors.Is(err, os.ErrNotExist) {
		return ErrUnavailable
	}
	if err := store.requireEmpty(); err != nil {
		return err
	}
	// Capture before marking the store as used. A failed capture leaves the
	// new storage empty and available for an exact operator retry.
	initial, ref, err := journal.SealCheckpoint(ctx, maxFiles, CheckpointRef{}, signingKey)
	if err != nil {
		return err
	}
	file, err := store.root.OpenFile(storeLockName, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if errors.Is(err, os.ErrExist) {
		_, _, err := store.Latest(ctx)
		return err
	}
	if err != nil {
		return ErrUnavailable
	}
	if syncErr := file.Sync(); file.Close() != nil || syncErr != nil {
		return ErrUnavailable
	}
	if err := syncRoot(store.root); err != nil {
		return err
	}
	return store.locked(ctx, true, func(context.Context) error {
		// Only the process that exclusively created the lock file may
		// publish an initial head. No normal operation repairs a missing one.
		if _, err := store.root.Lstat(storeHeadName); !errors.Is(err, os.ErrNotExist) {
			return ErrConflict
		}
		return store.publish(initial, ref, signingKey)
	})
}

// OpenCheckpointStore verifies the signed protected head without opening
// or trusting the directory being restored.
func OpenCheckpointStore(ctx context.Context, path, journalID, descriptor string, verificationKey ed25519.PublicKey) (*CheckpointStore, error) {
	store, err := openCheckpointRoot(path, journalID, descriptor, verificationKey)
	if err != nil {
		return nil, err
	}
	if _, _, err := store.Latest(ctx); err != nil {
		_ = store.Close()
		return nil, err
	}
	return store, nil
}

func openCheckpointRoot(path, journalID, descriptor string, verifier ed25519.PublicKey) (*CheckpointStore, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || !canonicalUUID(journalID) ||
		!validDigest(descriptor) || len(verifier) != ed25519.PublicKeySize {
		return nil, ErrInvalid
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, ErrUnavailable
	}
	store := &CheckpointStore{
		root: root, path: path, journalID: journalID, descriptor: descriptor,
		verifier: bytes.Clone(verifier),
	}
	if err := store.checkRoot(); err != nil {
		_ = store.Close()
		return nil, err
	}
	return store, nil
}

func (s *CheckpointStore) Close() error { return s.root.Close() }

func (s *CheckpointStore) checkRoot() error {
	actual, err := os.Lstat(s.path)
	if err != nil || !actual.IsDir() || actual.Mode().Perm() != 0o700 {
		return ErrUnavailable
	}
	pinned, err := s.root.Stat(".")
	if err != nil || !os.SameFile(actual, pinned) {
		return ErrUnavailable
	}
	return nil
}

func (s *CheckpointStore) checkSeparation(journal *Directory) error {
	if journal.JournalID() != s.journalID {
		return ErrConflict
	}
	storeInfo, err := s.root.Stat(".")
	if err != nil {
		return ErrUnavailable
	}
	journalInfo, err := journal.root.Stat(".")
	if err != nil {
		return ErrUnavailable
	}
	storePath, err := filepath.EvalSymlinks(s.path)
	if err != nil {
		return ErrUnavailable
	}
	journalPath, err := filepath.EvalSymlinks(journal.path)
	if err != nil {
		return ErrUnavailable
	}
	if os.SameFile(storeInfo, journalInfo) || pathContains(storePath, journalPath) || pathContains(journalPath, storePath) {
		return ErrConflict
	}
	return nil
}

func pathContains(parent, candidate string) bool {
	relative, err := filepath.Rel(parent, candidate)
	if err != nil {
		return true
	}
	return relative == "." || relative != ".." && !filepath.IsAbs(relative) && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func (s *CheckpointStore) requireEmpty() error {
	directory, err := s.root.Open(".")
	if err != nil {
		return ErrUnavailable
	}
	defer directory.Close()
	names, err := directory.Readdirnames(1)
	if err != io.EOF || len(names) != 0 {
		return ErrConflict
	}
	return nil
}

func (s *CheckpointStore) locked(ctx context.Context, exclusive bool, work func(context.Context) error) error {
	if ctx == nil {
		return ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, storeBudget)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.checkRoot(); err != nil {
		return err
	}
	info, err := s.root.Lstat(storeLockName)
	if err != nil || !privateFile(info) || info.Size() != 0 {
		return ErrUnavailable
	}
	file, err := s.root.Open(storeLockName)
	if err != nil {
		return ErrUnavailable
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return ErrUnavailable
	}
	mode := syscall.LOCK_SH
	if exclusive {
		mode = syscall.LOCK_EX
	}
	for {
		err := syscall.Flock(int(file.Fd()), mode|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			return ErrUnavailable
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	defer syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	current, err := s.root.Lstat(storeLockName)
	if err != nil || !os.SameFile(opened, current) {
		return ErrUnavailable
	}
	if err := s.checkRoot(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := work(ctx); err != nil {
		return err
	}
	if err := s.checkRoot(); err != nil {
		return err
	}
	return ctx.Err()
}

func (head protectedHead) recoveryFenced() bool {
	return head.PendingRecoveryReservationSHA != "" || head.RecoveryCompletion != nil || head.TerminalPhotoErasure != nil
}

func (s *CheckpointStore) bindingBytes(head protectedHead) []byte {
	binding := headBinding{JournalID: s.journalID, Descriptor: s.descriptor, Reference: head.Reference,
		PendingRecoveryReservationSHA: head.PendingRecoveryReservationSHA, RecoveryCompletion: head.RecoveryCompletion,
		TerminalPhotoErasure: head.TerminalPhotoErasure, TerminalPhotoVerification: head.TerminalPhotoVerification}
	encoded, _ := json.Marshal(binding)
	return append([]byte("p4u-media-erasure-protected-head-v1\n"), encoded...)
}

func (s *CheckpointStore) readHead() (protectedHead, error) {
	info, err := s.root.Lstat(storeHeadName)
	if errors.Is(err, os.ErrNotExist) {
		return protectedHead{}, ErrUnavailable
	}
	if err != nil || !privateFile(info) || info.Size() <= 0 || info.Size() > maxHeadBytes {
		return protectedHead{}, ErrIntegrity
	}
	file, err := s.root.Open(storeHeadName)
	if err != nil {
		return protectedHead{}, ErrUnavailable
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return protectedHead{}, ErrIntegrity
	}
	data, err := io.ReadAll(io.LimitReader(file, maxHeadBytes+1))
	if err != nil {
		return protectedHead{}, ErrUnavailable
	}
	var head protectedHead
	if int64(len(data)) != info.Size() || !canonicalJSON(data, &head) || head.Checkpoint.Checkpoint.JournalID != s.journalID ||
		len(head.Seal) != 2*ed25519.SignatureSize {
		return protectedHead{}, ErrIntegrity
	}
	seal, err := hex.DecodeString(head.Seal)
	if err != nil || head.Seal != hex.EncodeToString(seal) ||
		(head.PendingRecoveryReservationSHA != "" && !validDigest(head.PendingRecoveryReservationSHA)) ||
		!ed25519.Verify(s.verifier, s.bindingBytes(head), seal) {
		return protectedHead{}, ErrIntegrity
	}
	if head.RecoveryCompletion != nil && (head.PendingRecoveryReservationSHA != "" || !s.validCompletion(head, *head.RecoveryCompletion)) {
		return protectedHead{}, ErrIntegrity
	}
	if intent := head.TerminalPhotoErasure; intent != nil &&
		(head.PendingRecoveryReservationSHA != "" || head.RecoveryCompletion != nil || !intent.Valid() ||
			intent.Pin.Checkpoint != head.Reference || intent.Pin.JournalID != s.journalID ||
			intent.Pin.JournalSHA256 != s.descriptor || head.Checkpoint.Checkpoint.Cohort != CohortUnusedDeliveryPhoto) {
		return protectedHead{}, ErrIntegrity
	}
	if proof := head.TerminalPhotoVerification; proof != nil &&
		(head.TerminalPhotoErasure == nil || !proof.validFor(*head.TerminalPhotoErasure)) {
		return protectedHead{}, ErrIntegrity
	}
	if err := verifyCheckpoint(head.Checkpoint, head.Reference, s.verifier); err != nil {
		return protectedHead{}, ErrIntegrity
	}
	return head, nil
}

// Latest reads the independently retained authenticated expected reference.
func (s *CheckpointStore) Latest(ctx context.Context) (SignedCheckpoint, CheckpointRef, error) {
	var head protectedHead
	err := s.locked(ctx, false, func(context.Context) error {
		var err error
		head, err = s.readHead()
		return err
	})
	if err != nil {
		return SignedCheckpoint{}, CheckpointRef{}, err
	}
	return head.Checkpoint, head.Reference, nil
}

// publish is called only under the exclusive store lock. The old or new head
// is complete after an interrupted rename. A retry must still sync/read back.
func (s *CheckpointStore) publish(checkpoint SignedCheckpoint, ref CheckpointRef, key ed25519.PrivateKey) error {
	return s.publishWithReservation(checkpoint, ref, key, "")
}

func (s *CheckpointStore) publishWithReservation(checkpoint SignedCheckpoint, ref CheckpointRef, key ed25519.PrivateKey, reservationSHA string) error {
	return s.publishHead(protectedHead{Checkpoint: checkpoint, Reference: ref, PendingRecoveryReservationSHA: reservationSHA}, key)
}

func (s *CheckpointStore) publishHead(head protectedHead, key ed25519.PrivateKey) error {
	head.Seal = hex.EncodeToString(ed25519.Sign(key, s.bindingBytes(head)))
	data, err := json.Marshal(head)
	if err != nil || len(data) > maxHeadBytes {
		return ErrIntegrity
	}
	temporary := ".tmp-" + uuid.NewString()
	file, err := s.root.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return ErrUnavailable
	}
	defer func() {
		_ = file.Close()
		_ = s.root.Remove(temporary)
	}()
	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil || s.root.Rename(temporary, storeHeadName) != nil {
		return ErrUnavailable
	}
	return s.confirmHead(head)
}

func (s *CheckpointStore) confirm(ref CheckpointRef) error {
	return s.confirmReservation(ref, "")
}

func (s *CheckpointStore) confirmReservation(ref CheckpointRef, reservationSHA string) error {
	return s.confirmHead(protectedHead{Reference: ref, PendingRecoveryReservationSHA: reservationSHA})
}

func (s *CheckpointStore) confirmHead(expected protectedHead) error {
	if err := syncRoot(s.root); err != nil {
		return err
	}
	latest, err := s.readHead()
	if err != nil {
		return err
	}
	if latest.Reference != expected.Reference || latest.PendingRecoveryReservationSHA != expected.PendingRecoveryReservationSHA ||
		!sameRecoveryCompletion(latest.RecoveryCompletion, expected.RecoveryCompletion) ||
		!sameTerminalPhotoErasure(latest.TerminalPhotoErasure, expected.TerminalPhotoErasure) ||
		!sameTerminalPhotoVerification(latest.TerminalPhotoVerification, expected.TerminalPhotoVerification) {
		return ErrCheckpointMismatch
	}
	return nil
}
