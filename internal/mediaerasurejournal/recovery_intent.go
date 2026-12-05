//go:build linux || darwin

package mediaerasurejournal

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"

	"github.com/google/uuid"
)

const maxRecoveryIntentBytes = maxHeadBytes + 8192

// Retain the independently signed predecessor, exact normalized verified
// timestamp, and commitment digests for a lost acknowledgement. Asset and
// approval locators are supplied again by the trusted operator on replay.
type recoveryIntent struct {
	Pin            RestorePin       `json:"pin"`
	Predecessor    SignedCheckpoint `json:"predecessor"`
	LookupSHA256   string           `json:"lookup_sha256"`
	PendingSHA256  string           `json:"pending_sha256"`
	VerifiedSHA256 string           `json:"verified_sha256"`
	ProofSHA256    string           `json:"proof_sha256"`
	ObservedAt     time.Time        `json:"observed_at"`
	Signature      string           `json:"signature"`
}

func recoveryIntentName(request VerifiedRecoveryRequest) string {
	return recoveryIntentIndex(request.Pin.Checkpoint)
}

func recoveryIntentIndex(ref CheckpointRef) string {
	return "recovery-intent-" + ref.SHA256
}

func (s *CheckpointStore) requireUnreservedHead(ref CheckpointRef) error {
	_, err := s.root.Lstat(recoveryIntentIndex(ref))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return ErrUnavailable
	}
	// Even an acknowledgement of an already protected pending receipt
	// could start provider work and add an unrelated unprotected tail.
	return ErrConflict
}

func recoveryLookupDigest(lookup Lookup) string {
	encoded, _ := json.Marshal(lookup)
	return digest(encoded)
}

func recoveryIntentBytes(intent recoveryIntent) []byte {
	intent.Signature = ""
	encoded, _ := json.Marshal(intent)
	return append([]byte("p4u-media-erasure-recovery-intent-v1\n"), encoded...)
}

func (s *CheckpointStore) readIndependentRecoveryRecord(name string, target any) (bool, error) {
	info, err := s.root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, ErrUnavailable
	}
	if !privateFile(info) || info.Size() <= 0 || info.Size() > maxRecoveryIntentBytes {
		return false, ErrIntegrity
	}
	file, err := s.root.Open(name)
	if err != nil {
		return false, ErrUnavailable
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return false, ErrIntegrity
	}
	data, err := io.ReadAll(io.LimitReader(file, maxRecoveryIntentBytes+1))
	if err != nil {
		return false, ErrUnavailable
	}
	if int64(len(data)) != info.Size() || !canonicalJSON(data, target) {
		return false, ErrIntegrity
	}
	return true, nil
}

func (s *CheckpointStore) readRecoveryIntent(request VerifiedRecoveryRequest) (*recoveryIntent, error) {
	var intent recoveryIntent
	found, err := s.readIndependentRecoveryRecord(recoveryIntentName(request), &intent)
	if err != nil || !found {
		return nil, err
	}
	if len(intent.Signature) != 2*ed25519.SignatureSize {
		return nil, ErrIntegrity
	}
	signature, err := hex.DecodeString(intent.Signature)
	if err != nil || intent.Signature != hex.EncodeToString(signature) ||
		!ed25519.Verify(s.verifier, recoveryIntentBytes(intent), signature) ||
		!intent.Pin.Valid() || intent.Pin.JournalID != s.journalID || intent.Pin.JournalSHA256 != s.descriptor ||
		intent.Predecessor.Checkpoint.JournalID != s.journalID ||
		!validDigest(intent.VerifiedSHA256) || !validDigest(intent.ProofSHA256) || !validTime(intent.ObservedAt) ||
		intent.ObservedAt != intent.ObservedAt.UTC() ||
		verifyCheckpoint(intent.Predecessor, intent.Pin.Checkpoint, s.verifier) != nil {
		return nil, ErrIntegrity
	}
	if intent.Pin != request.Pin || intent.LookupSHA256 != recoveryLookupDigest(request.Lookup) || intent.PendingSHA256 != request.PendingSHA256 {
		return nil, ErrConflict
	}
	return &intent, nil
}

func (s *CheckpointStore) writeRecoveryIntent(request VerifiedRecoveryRequest, predecessor SignedCheckpoint, candidate Verified, candidateSHA string, signer ed25519.PrivateKey) error {
	intent := recoveryIntent{
		Pin: request.Pin, Predecessor: predecessor, LookupSHA256: recoveryLookupDigest(request.Lookup),
		PendingSHA256: request.PendingSHA256, VerifiedSHA256: candidateSHA, ProofSHA256: candidate.ProofSHA256,
		ObservedAt: candidate.ObservedAt,
	}
	intent.Signature = hex.EncodeToString(ed25519.Sign(signer, recoveryIntentBytes(intent)))
	data, err := json.Marshal(intent)
	if err != nil || len(data) > maxRecoveryIntentBytes {
		return ErrIntegrity
	}
	if err := s.writeIndependentRecoveryRecord(recoveryIntentName(request), data); err != nil {
		return err
	}
	stored, err := s.readRecoveryIntent(request)
	if err != nil {
		return err
	}
	if stored == nil || stored.Signature != intent.Signature {
		return ErrIntegrity
	}
	return nil
}

func (s *CheckpointStore) writeIndependentRecoveryRecord(name string, data []byte) error {
	temporary := ".tmp-recovery-" + uuid.NewString()
	file, err := s.root.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return ErrUnavailable
	}
	defer func() { _ = file.Close(); _ = s.root.Remove(temporary) }()
	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return ErrUnavailable
	}
	if err := s.root.Link(temporary, name); err != nil {
		return ErrUnavailable
	}
	if err := syncRoot(s.root); err != nil {
		return err
	}
	return nil
}
