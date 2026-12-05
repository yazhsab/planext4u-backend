package mediaerasurejournal

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const fixtureInventoryBound = 64

func checkpointKey(seed byte) ed25519.PrivateKey {
	return ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, ed25519.SeedSize))
}

func copyJournal(t *testing.T, source string, key []byte) *Directory {
	t.Helper()
	destination := privateFixtureDirectory(t)
	entries, err := os.ReadDir(source)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(source, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(destination, entry.Name()), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	d, err := OpenDirectory(t.Context(), destination, journalID, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func mustVerified(t *testing.T, d Journal, p PendingReceipt) VerifiedReceipt {
	t.Helper()
	receipt, err := d.AppendVerified(t.Context(), fixtureVerified(p))
	if err != nil {
		t.Fatal(err)
	}
	return receipt
}

func mustSeal(t *testing.T, d *Directory, key ed25519.PrivateKey) (SignedCheckpoint, CheckpointRef) {
	t.Helper()
	sealed, ref, err := d.SealCheckpoint(t.Context(), fixtureInventoryBound, CheckpointRef{}, key)
	if err != nil {
		t.Fatal(err)
	}
	return sealed, ref
}

func TestCheckpointRejectsRestoredOldDirectoryAndMonotonicOmission(t *testing.T) {
	path, storageKey, live := provisioned(t)
	key := checkpointKey(31)
	public := key.Public().(ed25519.PublicKey)
	p := fixturePending()
	pending := mustPending(t, live, p)
	old, oldRef := mustSeal(t, live, key)
	restored := copyJournal(t, path, storageKey)

	mustVerified(t, live, pending)
	newest, newestRef, err := live.AdvanceCheckpoint(t.Context(), fixtureInventoryBound, old, oldRef, key)
	if err != nil {
		t.Fatal(err)
	}
	if newestRef.Generation != 2 || newestRef.SHA256 == oldRef.SHA256 ||
		newest.Checkpoint.PreviousSHA256 != oldRef.SHA256 || newest.Checkpoint.VerifiedCount != 1 {
		t.Fatal("checkpoint did not advance with linked verification")
	}

	for label, attempted := range map[string]SignedCheckpoint{"old signed checkpoint": old, "current signed checkpoint": newest} {
		t.Run(label, func(t *testing.T) {
			if inventory, err := restored.Reconcile(t.Context(), fixtureInventoryBound, attempted, newestRef, public); !errors.Is(err, ErrCheckpointMismatch) || inventory.Assets != nil {
				t.Fatalf("stale copy accepted or leaked partial inventory: %v", err)
			}
		})
	}
	if inventory, err := restored.Reconcile(t.Context(), fixtureInventoryBound, old, oldRef, public); err != nil || inventory.VerifiedCount != 0 || inventory.PendingCount != 1 {
		t.Fatalf("old snapshot did not match its historical ref: %v", err)
	}
	if _, _, err := restored.AdvanceCheckpoint(t.Context(), fixtureInventoryBound, newest, newestRef, key); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("older media directory could become newer trusted history: %v", err)
	}
	if _, _, err := restored.SealCheckpoint(t.Context(), fixtureInventoryBound, newestRef, key); !errors.Is(err, ErrInvalid) {
		t.Fatalf("initial issuance bypassed the trusted predecessor: %v", err)
	}
	if _, _, err := live.AdvanceCheckpoint(t.Context(), fixtureInventoryBound, old, newestRef, key); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("authenticated stale predecessor was accepted: %v", err)
	}
	if inventory, err := live.Reconcile(t.Context(), fixtureInventoryBound, newest, newestRef, public); err != nil || len(inventory.Assets) != 1 || inventory.Assets[0].Approvals[0].Verified == nil {
		t.Fatalf("latest restore inventory failed: %v", err)
	}

	// The entire record group may be missing without leaving broken links.
	// The independent checkpoint still prevents false acceptance.
	omitted := copyJournal(t, path, storageKey)
	for _, commitment := range newest.Checkpoint.Commitments {
		if err := os.Remove(filepath.Join(omitted.path, commitment.Index)); err != nil {
			t.Fatal(err)
		}
	}
	if inventory, err := omitted.Capture(t.Context(), fixtureInventoryBound); err != nil || len(inventory.Assets) != 0 {
		t.Fatalf("complete group omission fixture did not look structurally valid: %v", err)
	}
	if _, err := omitted.Reconcile(t.Context(), fixtureInventoryBound, newest, newestRef, public); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("omission of a complete receipt group was accepted: %v", err)
	}
	if _, _, err := omitted.AdvanceCheckpoint(t.Context(), fixtureInventoryBound, newest, newestRef, key); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("entire omitted group could disappear in a later checkpoint: %v", err)
	}
}

func TestCheckpointEnumerationDeterministicAndLostAcknowledgement(t *testing.T) {
	path, storageKey, d := provisioned(t)
	key := checkpointKey(31)
	p := fixturePending()
	originalAnchorSHA, err := AnchorDigest(p.Anchor)
	if err != nil || !validDigest(originalAnchorSHA) || d.JournalID() != journalID {
		t.Fatalf("exact mount or anchor identity unavailable: %v", err)
	}
	neighbor := p
	neighbor.Anchor.Scope.AssetID = "0bb10e2d-452d-4691-a348-313143ad67f0"
	newApproval := p
	newApproval.ApprovalChangeID = "change-" + strings.Repeat("e", 64)
	newApproval.PolicyRevision = 2
	newApproval.Anchor.UploadExpiresAt = p.Anchor.UploadExpiresAt.In(time.FixedZone("fixture", 3600))

	// Insert in an order different from the inventory's stable typed order.
	mustPending(t, d, newApproval)
	mustPending(t, d, neighbor)
	earlier := mustPending(t, d, p)
	olderAnchorSHA, err := AnchorDigest(newApproval.Anchor)
	if err != nil || olderAnchorSHA != originalAnchorSHA {
		t.Fatalf("canonical anchor digest drifted across reapproval: %v", err)
	}
	modified := p.Anchor
	modified.ProviderVersionID = "different-version"
	if changed, err := AnchorDigest(modified); err != nil || changed == originalAnchorSHA {
		t.Fatalf("anchor digest did not bind provider version: %v", err)
	}
	modified.ResourceID = "no-task"
	if _, err := AnchorDigest(modified); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid anchor became usable provider proof: %v", err)
	}

	initial, initialRef := mustSeal(t, d, key)
	mustVerified(t, d, earlier)
	sealed, ref, err := d.AdvanceCheckpoint(t.Context(), fixtureInventoryBound, initial, initialRef, key)
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenDirectory(t.Context(), path, journalID, storageKey)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	retry, retryRef, err := reopened.AdvanceCheckpoint(t.Context(), fixtureInventoryBound, initial, initialRef, key)
	if err != nil || retryRef != ref || !reflect.DeepEqual(retry, sealed) {
		t.Fatalf("lost checkpoint acknowledgement changed the exact signed result: %v", err)
	}
	wire, err := json.Marshal(sealed)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{p.Anchor.Scope.AssetID, p.Anchor.Scope.SubjectID, p.Anchor.ResourceID,
		p.Anchor.ProviderVersionID, p.Anchor.ProviderSHA256, p.ApprovalChangeID} {
		if bytes.Contains(wire, []byte(value)) {
			t.Fatal("independent checkpoint exposed raw receipt metadata")
		}
	}
	var transported SignedCheckpoint
	if err := json.Unmarshal(wire, &transported); err != nil {
		t.Fatal(err)
	}
	inventory, err := reopened.Reconcile(t.Context(), fixtureInventoryBound, transported, ref, key.Public().(ed25519.PublicKey))
	if err != nil || inventory.PendingCount != 3 || inventory.VerifiedCount != 1 || len(inventory.Assets) != 2 {
		t.Fatalf("incomplete typed inventory after durable retry: %v", err)
	}
	neighborHistory, mainHistory := inventory.Assets[0], inventory.Assets[1]
	if neighborHistory.Anchor != neighbor.Anchor || len(mainHistory.Approvals) != 2 ||
		mainHistory.Anchor != p.Anchor || mainHistory.Approvals[0].Pending.Pending.PolicyRevision != 1 ||
		mainHistory.Approvals[1].Pending.Pending.PolicyRevision != 2 || mainHistory.Approvals[0].Verified == nil ||
		mainHistory.Approvals[1].Verified != nil {
		t.Fatal("inventory ordering or per-approval receipt linkage changed")
	}
}

func TestCheckpointRejectsUntrustedSignatureAndAlteredCommitment(t *testing.T) {
	_, _, d := provisioned(t)
	key := checkpointKey(31)
	public := key.Public().(ed25519.PublicKey)
	pending := mustPending(t, d, fixturePending())
	mustVerified(t, d, pending)
	sealed, ref := mustSeal(t, d, key)
	if _, err := d.Reconcile(t.Context(), fixtureInventoryBound, sealed, ref, checkpointKey(32).Public().(ed25519.PublicKey)); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("untrusted signing key accepted: %v", err)
	}
	if _, err := d.Reconcile(t.Context(), fixtureInventoryBound, sealed, CheckpointRef{}, public); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing independent expected ref accepted: %v", err)
	}
	tampered := sealed
	tampered.Signature = strings.Repeat("0", 128)
	if _, err := d.Reconcile(t.Context(), fixtureInventoryBound, tampered, tampered.ref(), public); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("locally recomputed ref bypassed signature authentication: %v", err)
	}
	tampered = sealed
	tampered.Checkpoint.Commitments = append([]RecordCommitment{}, sealed.Checkpoint.Commitments...)
	tampered.Checkpoint.Commitments[0].SHA256 = strings.Repeat("9", 64)
	if _, err := d.Reconcile(t.Context(), fixtureInventoryBound, tampered, tampered.ref(), public); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("altered commitment accepted: %v", err)
	}

	// Even an authenticated worker cannot change already signed facts while
	// advancing. Replace one existing receipt with a new authenticated value
	// at the same file index, to preserve counts and all graph links.
	replacement := fixtureVerified(pending)
	replacement.ProofSHA256 = strings.Repeat("f", 64)
	name := receiptName(replacement.Lookup, "verified")
	if err := d.root.Remove(name); err != nil {
		t.Fatal(err)
	}
	if err := d.put(name, replacement); err != nil {
		t.Fatal(err)
	}
	if inventory, err := d.Capture(t.Context(), fixtureInventoryBound); err != nil || inventory.VerifiedCount != 1 {
		t.Fatalf("replacement fixture is not a validly authenticated graph: %v", err)
	}
	if _, _, err := d.AdvanceCheckpoint(t.Context(), fixtureInventoryBound, sealed, ref, key); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("changed immutable receipt was allowed to advance: %v", err)
	}
}

func TestCheckpointRejectsIncompleteGraphCorruptionAndUnboundedInventory(t *testing.T) {
	path, key, d := provisioned(t)
	p := fixturePending()
	// A realistic interruption after prerequisites synced but before PENDING.
	if err := d.put(anchorName(p.Anchor.Scope.AssetID), p.Anchor); err != nil {
		t.Fatal(err)
	}
	if err := d.put(approvalName(p.Anchor.Scope.AssetID, p.PolicyRevision), p.ApprovalChangeID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Capture(t.Context(), fixtureInventoryBound); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("incomplete durable append became eligible for checkpoint: %v", err)
	}
	pending := mustPending(t, d, p)
	mustVerified(t, d, pending)
	if _, err := d.Capture(t.Context(), 4); !errors.Is(err, ErrInventoryLimit) {
		t.Fatalf("scan read past a physical file bound: %v", err)
	}
	if _, err := d.Capture(t.Context(), MaxInventoryFiles+1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("caller enlarged hard inventory bound: %v", err)
	}
	staging := ".tmp-a8af3308-0bc2-444b-801e-fde5ecb25b9f"
	if err := os.WriteFile(filepath.Join(path, staging), []byte("interrupted staged file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Capture(t.Context(), 5); !errors.Is(err, ErrInventoryLimit) {
		t.Fatalf("staged files were not included in physical scan limit: %v", err)
	}
	sealed, ref := mustSeal(t, d, checkpointKey(31))
	if err := os.Remove(filepath.Join(path, staging)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Reconcile(t.Context(), 5, sealed, ref, checkpointKey(31).Public().(ed25519.PublicKey)); err != nil {
		t.Fatalf("stage-only cleanup unexpectedly altered authenticated history: %v", err)
	}

	for label, name := range map[string]string{
		"anchor":   anchorName(p.Anchor.Scope.AssetID),
		"approval": approvalName(p.Anchor.Scope.AssetID, p.PolicyRevision),
		"pending":  receiptName(p.Lookup(), "pending"),
	} {
		t.Run(label, func(t *testing.T) {
			clone := copyJournal(t, path, key)
			if err := clone.root.Remove(name); err != nil {
				t.Fatal(err)
			}
			if _, err := clone.Capture(t.Context(), fixtureInventoryBound); !errors.Is(err, ErrIncomplete) {
				t.Fatalf("missing linked history accepted: %v", err)
			}
		})
	}

	corrupt := copyJournal(t, path, key)
	verifiedPath := filepath.Join(corrupt.path, receiptName(p.Lookup(), "verified"))
	data, err := os.ReadFile(verifiedPath)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)-1] ^= 0x80
	if err := os.WriteFile(verifiedPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := corrupt.Capture(t.Context(), fixtureInventoryBound); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("corrupt receipt accepted: %v", err)
	}
	if err := os.WriteFile(filepath.Join(path, "unexpected-record"), []byte("extra"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Capture(t.Context(), fixtureInventoryBound); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("unrecognized entry was silently ignored: %v", err)
	}
}
