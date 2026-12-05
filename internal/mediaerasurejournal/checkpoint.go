package mediaerasurejournal

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"strings"
)

const checkpointFormat = "p4u-media-erasure-checkpoint-v1"

var ErrCheckpointMismatch = errors.New("media erasure journal does not match the trusted checkpoint")

// CheckpointRef is retained by an independent, monotonic authority. The
// reference supplied to restore must be the expected latest one, not a
// reference derived from the directory or archive being restored.
type CheckpointRef struct {
	Generation uint64 `json:"generation"`
	SHA256     string `json:"sha256"`
}

func (r CheckpointRef) valid() bool {
	return r.Generation != 0 && validDigest(r.SHA256)
}

// Checkpoint commits to one complete encrypted journal inventory. PendingCount
// includes attempts that also have a verified receipt.
type Checkpoint struct {
	Cohort          Cohort                          `json:"cohort,omitzero"`
	JournalID       string                          `json:"journal_id"`
	Generation      uint64                          `json:"generation"`
	PreviousSHA256  string                          `json:"previous_sha256"`
	InventorySHA256 string                          `json:"inventory_sha256"`
	AssetCount      int                             `json:"asset_count"`
	PendingCount    int                             `json:"pending_count"`
	VerifiedCount   int                             `json:"verified_count"`
	Commitments     []RecordCommitment              `json:"commitments"`
	TerminalPhotos  []TerminalPhotoCheckpointRecord `json:"terminal_photos,omitempty"`
}

// RecordCommitment contains a hashed file index and canonical record digest.
// The independent checkpoint does not carry raw scope or provider evidence.
type RecordCommitment struct {
	Index  string `json:"index"`
	SHA256 string `json:"sha256"`
}

func (c Checkpoint) valid() bool {
	validHeader := (c.Cohort == "" || c.Cohort == CohortUnusedDeliveryPhoto) && canonicalUUID(c.JournalID) && c.Generation != 0 && validDigest(c.InventorySHA256) &&
		(c.Generation == 1 && c.PreviousSHA256 == "" || c.Generation > 1 && validDigest(c.PreviousSHA256)) &&
		c.AssetCount >= 0 && c.AssetCount <= c.PendingCount && (c.AssetCount > 0 || c.PendingCount == 0) &&
		c.PendingCount >= 0 && c.PendingCount <= MaxInventoryFiles &&
		c.VerifiedCount >= 0 && c.VerifiedCount <= c.PendingCount &&
		len(c.Commitments) < MaxInventoryFiles && c.Commitments != nil &&
		len(c.Commitments) == c.AssetCount+2*c.PendingCount+c.VerifiedCount
	if !validHeader || !c.validTerminalPhotoCheckpointRecords() {
		return false
	}
	counts := map[string]int{"anchor": 0, "approval": 0, "pending": 0, "verified": 0}
	last := ""
	for _, record := range c.Commitments {
		kind, name, separated := strings.Cut(record.Index, "-")
		_, known := counts[kind]
		if record.Index <= last || !known || !separated || !validDigest(name) || !validDigest(record.SHA256) {
			return false
		}
		counts[kind]++
		last = record.Index
	}
	return counts["anchor"] == c.AssetCount && counts["approval"] == c.PendingCount &&
		counts["pending"] == c.PendingCount && counts["verified"] == c.VerifiedCount &&
		inventoryDigestForCohort(c.JournalID, c.Commitments, c.Cohort) == c.InventorySHA256
}

type SignedCheckpoint struct {
	Checkpoint Checkpoint `json:"checkpoint"`
	Signature  string     `json:"signature"`
}

func checkpointBytes(c Checkpoint) []byte {
	encoded, _ := json.Marshal(c)
	return append([]byte(checkpointFormat+"\n"), encoded...)
}

func (c SignedCheckpoint) ref() CheckpointRef {
	encoded, _ := json.Marshal(c)
	return CheckpointRef{
		Generation: c.Checkpoint.Generation,
		SHA256:     digest(append([]byte(checkpointFormat+"-signed\n"), encoded...)),
	}
}

// SealCheckpoint signs an initial full snapshot with the independent
// checkpoint key. The independently trusted head must be empty, and writers
// must be quiesced before capture. AdvanceCheckpoint requires and checks
// the previous independently retained signed history.
func (d *Directory) SealCheckpoint(ctx context.Context, maxFiles int, previous CheckpointRef, signingKey ed25519.PrivateKey) (SignedCheckpoint, CheckpointRef, error) {
	if previous != (CheckpointRef{}) || !validSigningKey(signingKey) {
		return SignedCheckpoint{}, CheckpointRef{}, ErrInvalid
	}
	inventory, err := d.captureForCheckpoint(ctx, maxFiles)
	if err != nil {
		return SignedCheckpoint{}, CheckpointRef{}, err
	}
	sealed := sealInventory(inventory, previous, signingKey, nil)
	return sealed, sealed.ref(), nil
}

// AdvanceCheckpoint verifies the independently trusted predecessor and
// preserves every one of its exact immutable record commitments. The
// authority must quiesce writes and publish the successor using external
// compare-and-set against expectedPrevious. Retrying the same snapshot and
// predecessor produces an identical successor.
func (d *Directory) AdvanceCheckpoint(ctx context.Context, maxFiles int, previous SignedCheckpoint, expectedPrevious CheckpointRef, signingKey ed25519.PrivateKey) (SignedCheckpoint, CheckpointRef, error) {
	if !validSigningKey(signingKey) || expectedPrevious.Generation == math.MaxUint64 {
		return SignedCheckpoint{}, CheckpointRef{}, ErrInvalid
	}
	if err := verifyCheckpoint(previous, expectedPrevious, signingKey.Public().(ed25519.PublicKey)); err != nil {
		return SignedCheckpoint{}, CheckpointRef{}, err
	}
	inventory, err := d.captureForCheckpoint(ctx, maxFiles)
	if err != nil {
		return SignedCheckpoint{}, CheckpointRef{}, err
	}
	if previous.Checkpoint.Cohort != inventory.Cohort || previous.Checkpoint.JournalID != inventory.JournalID || !preservesCommitments(previous.Checkpoint.Commitments, inventory.commitments) {
		return SignedCheckpoint{}, CheckpointRef{}, ErrCheckpointMismatch
	}
	sealed := sealInventory(inventory, expectedPrevious, signingKey, previous.Checkpoint.TerminalPhotos)
	return sealed, sealed.ref(), nil
}

func validSigningKey(signingKey ed25519.PrivateKey) bool {
	return len(signingKey) == ed25519.PrivateKeySize && bytes.Equal(signingKey, ed25519.NewKeyFromSeed(signingKey.Seed()))
}

func (d *Directory) captureForCheckpoint(ctx context.Context, maxFiles int) (Inventory, error) {
	return d.captureCheckpointInventory(ctx, maxFiles, RecordCommitment{})
}

func (d *Directory) captureCheckpointInventory(ctx context.Context, maxFiles int, allowedApproval RecordCommitment) (Inventory, error) {
	if maxFiles < 1 || maxFiles > MaxInventoryFiles {
		return Inventory{}, ErrInvalid
	}
	if err := d.CheckMount(ctx); err != nil {
		return Inventory{}, err
	}
	// All published files are synced before linking. This sync also covers
	// links left by a writer that stopped before its final directory sync.
	if err := d.syncDirectory(); err != nil {
		return Inventory{}, err
	}
	return d.capture(ctx, maxFiles, allowedApproval)
}

func sealInventory(inventory Inventory, previous CheckpointRef, signingKey ed25519.PrivateKey, terminalPhotos []TerminalPhotoCheckpointRecord) SignedCheckpoint {
	checkpoint := Checkpoint{
		Cohort:    inventory.Cohort,
		JournalID: inventory.JournalID, Generation: previous.Generation + 1, PreviousSHA256: previous.SHA256,
		InventorySHA256: inventory.SHA256, AssetCount: len(inventory.Assets),
		PendingCount: inventory.PendingCount, VerifiedCount: inventory.VerifiedCount,
		Commitments: inventory.commitments, TerminalPhotos: terminalPhotos,
	}
	return signCheckpoint(checkpoint, signingKey)
}

func signCheckpoint(checkpoint Checkpoint, signingKey ed25519.PrivateKey) SignedCheckpoint {
	return SignedCheckpoint{
		Checkpoint: checkpoint,
		Signature:  hex.EncodeToString(ed25519.Sign(signingKey, checkpointBytes(checkpoint))),
	}
}

func preservesCommitments(previous, current []RecordCommitment) bool {
	next := 0
	for _, record := range current {
		if next == len(previous) {
			return true
		}
		if record.Index > previous[next].Index {
			return false
		}
		if record.Index == previous[next].Index {
			if record.SHA256 != previous[next].SHA256 {
				return false
			}
			next++
		}
	}
	return next == len(previous)
}

// Reconcile validates the supplied checkpoint against the independently
// trusted latest ref, then compares it with a complete exact mount inventory.
// A successful result is journal evidence for an authorized restore process.
// It conveys no provider or restored-database acceptance.
func (d *Directory) Reconcile(ctx context.Context, maxFiles int, sealed SignedCheckpoint, expected CheckpointRef, verificationKey ed25519.PublicKey) (Inventory, error) {
	if err := verifyCheckpoint(sealed, expected, verificationKey); err != nil {
		return Inventory{}, err
	}
	checkpoint := sealed.Checkpoint
	inventory, err := d.Capture(ctx, maxFiles)
	if err != nil {
		return Inventory{}, err
	}
	if checkpoint.Cohort != inventory.Cohort || checkpoint.JournalID != inventory.JournalID || checkpoint.InventorySHA256 != inventory.SHA256 ||
		checkpoint.AssetCount != len(inventory.Assets) || checkpoint.PendingCount != inventory.PendingCount ||
		checkpoint.VerifiedCount != inventory.VerifiedCount {
		return Inventory{}, ErrCheckpointMismatch
	}
	return inventory, nil
}

func verifyCheckpoint(sealed SignedCheckpoint, expected CheckpointRef, verificationKey ed25519.PublicKey) error {
	if !expected.valid() || len(verificationKey) != ed25519.PublicKeySize {
		return ErrInvalid
	}
	checkpoint := sealed.Checkpoint
	if !checkpoint.valid() || len(sealed.Signature) != ed25519.SignatureSize*2 {
		return ErrIntegrity
	}
	signature, err := hex.DecodeString(sealed.Signature)
	if err != nil || sealed.Signature != hex.EncodeToString(signature) ||
		!ed25519.Verify(verificationKey, checkpointBytes(checkpoint), signature) {
		return ErrIntegrity
	}
	if sealed.ref() != expected {
		return ErrCheckpointMismatch
	}
	return nil
}
