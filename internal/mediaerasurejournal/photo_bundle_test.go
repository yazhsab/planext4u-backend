package mediaerasurejournal

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLegacySignatureJournalEncodingUnchanged(t *testing.T) {
	pending := fixturePending()
	anchor, err := AnchorDigest(pending.Anchor)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(pending.normalized())
	if err != nil {
		t.Fatal(err)
	}
	_, _, directory := provisioned(t)
	inventory, err := directory.Capture(t.Context(), 64)
	if err != nil {
		t.Fatal(err)
	}
	_, checkpoint, err := directory.SealCheckpoint(t.Context(), 64, CheckpointRef{}, ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	for name, pair := range map[string][2]string{
		"anchor":           {anchor, "b43a136d2eecfd27547f39b0e95c04c972303c6efbdd5b7fa226e62c30d118ee"},
		"pending":          {digest(raw), "515c268de2bad906b7f0a8e7f40decf5732baa4fb5fda8670421ed313d9a2ec2"},
		"empty inventory":  {inventory.SHA256, "d082067d387d20d8aa99a08b493371cab32d6a4cddb6959885a14f622a325413"},
		"empty checkpoint": {checkpoint.SHA256, "9d3ecaff4c9566c1f2b8c7e958c812aad7a9370ef5f9bfaaacfad5ee604ea683"},
	} {
		if pair[0] != pair[1] {
			t.Errorf("legacy %s encoding changed: got %s want %s", name, pair[0], pair[1])
		}
	}
}

func fixturePhotoPending() Pending {
	p := fixturePending()
	p.Anchor.Cohort = CohortUnusedDeliveryPhoto
	p.Anchor.PhotoBundle = PhotoBundleAnchor{
		OrderID: "1401f50a-cb8c-4f0f-b9b9-ec56a87cc360", CustomerID: "60d821bc-50b6-4886-9a54-e032233a423a",
		UsedPhotoID: "f76bc6e1-1c7d-4982-95b3-959e45a798c0", ProcessingVersion: "private-v1",
		DerivedVersionID: "synthetic-derived/v2==", DerivedSHA256: strings.Repeat("f", 64),
	}
	return p
}

func provisionedPhoto(t *testing.T) (string, []byte, *Directory) {
	t.Helper()
	path := privateFixtureDirectory(t)
	key := bytes.Repeat([]byte{9}, 32)
	if err := ProvisionDeliveryPhotoDirectory(t.Context(), path, journalID, key); err != nil {
		t.Fatal(err)
	}
	d, err := OpenDeliveryPhotoDirectory(t.Context(), path, journalID, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return path, key, d
}

func TestPhotoBundleJournalExactReceiptsAndRestart(t *testing.T) {
	path, key, d := provisionedPhoto(t)
	p := fixturePhotoPending()
	pending := mustPending(t, d, p)
	if !pending.Valid() {
		t.Fatal("photo pending digest invalid")
	}
	for _, mutate := range []func(*Pending){
		func(p *Pending) { p.Anchor.PhotoBundle.DerivedVersionID = "different-version" },
		func(p *Pending) { p.Anchor.PhotoBundle.DerivedSHA256 = strings.Repeat("1", 64) },
		func(p *Pending) { p.Anchor.ProviderVersionID = "different-original-version" },
		func(p *Pending) { p.Anchor.ProviderSHA256 = strings.Repeat("2", 64) },
		func(p *Pending) { p.Anchor.PhotoBundle.OrderID = "9b556380-7d3c-4a20-b0b4-5922dbaebaf0" },
		func(p *Pending) { p.Anchor.PhotoBundle.CustomerID = "9b556380-7d3c-4a20-b0b4-5922dbaebaf0" },
		func(p *Pending) { p.Anchor.PhotoBundle.UsedPhotoID = "9b556380-7d3c-4a20-b0b4-5922dbaebaf0" },
	} {
		altered := p
		mutate(&altered)
		if _, err := d.AppendPending(t.Context(), altered); !errors.Is(err, ErrConflict) {
			t.Fatalf("altered bundle replay admitted: %v", err)
		}
		altered.ApprovalChangeID = "change-" + strings.Repeat("3", 64)
		altered.PolicyRevision++
		if _, err := d.AppendPending(t.Context(), altered); !errors.Is(err, ErrConflict) {
			t.Fatalf("reapproval replaced the frozen bundle: %v", err)
		}
	}
	verified := mustVerified(t, d, pending)
	second, err := OpenDeliveryPhotoDirectory(t.Context(), path, journalID, key)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	recovered, err := second.Read(t.Context(), p.Lookup())
	if err != nil || recovered.Pending != pending || recovered.Verified == nil || *recovered.Verified != verified {
		t.Fatalf("restart lost exact bundle receipt: %+v %v", recovered, err)
	}
	if replay := mustPending(t, second, p); replay != pending {
		t.Fatal("pending retry changed the retained receipt")
	}
	inventory, err := second.Capture(t.Context(), 64)
	if err != nil || inventory.Cohort != CohortUnusedDeliveryPhoto || inventory.PendingCount != 1 || inventory.VerifiedCount != 1 || len(inventory.Assets) != 1 || inventory.Assets[0].Anchor != p.Anchor {
		t.Fatalf("bundle inventory changed ownership or versions: %+v %v", inventory, err)
	}
	reapproved := p
	reapproved.ApprovalChangeID = "change-" + strings.Repeat("4", 64)
	reapproved.PolicyRevision++
	reapproved.AuthorizedAt = reapproved.AuthorizedAt.Add(time.Minute)
	again := mustPending(t, second, reapproved)
	if again.SHA256 == pending.SHA256 || again.Pending.Anchor != pending.Pending.Anchor {
		t.Fatal("reapproval lost immutable original-and-derived lineage")
	}
}

func TestPhotoBundleRequiresCompleteIndiaOwnershipAndVersions(t *testing.T) {
	p := fixturePhotoPending()
	if _, err := AnchorDigest(p.Anchor); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*Pending){
		"foreign country":            func(p *Pending) { p.Anchor.Scope.Country = "NG" },
		"missing bundle":             func(p *Pending) { p.Anchor.PhotoBundle = PhotoBundleAnchor{} },
		"signature cohort":           func(p *Pending) { p.Anchor.Cohort = CohortUnusedDeliverySignature },
		"missing order":              func(p *Pending) { p.Anchor.PhotoBundle.OrderID = "" },
		"missing customer":           func(p *Pending) { p.Anchor.PhotoBundle.CustomerID = "" },
		"nil retained photo":         func(p *Pending) { p.Anchor.PhotoBundle.UsedPhotoID = "00000000-0000-0000-0000-000000000000" },
		"same used and unused photo": func(p *Pending) { p.Anchor.PhotoBundle.UsedPhotoID = p.Anchor.Scope.AssetID },
		"different processor":        func(p *Pending) { p.Anchor.PhotoBundle.ProcessingVersion = "private-v2" },
		"missing derived version":    func(p *Pending) { p.Anchor.PhotoBundle.DerivedVersionID = "" },
		"unversioned derived":        func(p *Pending) { p.Anchor.PhotoBundle.DerivedVersionID = "null" },
		"oversized derived version":  func(p *Pending) { p.Anchor.PhotoBundle.DerivedVersionID = strings.Repeat("v", 1025) },
		"invalid derived version":    func(p *Pending) { p.Anchor.PhotoBundle.DerivedVersionID = "version with spaces" },
		"missing derived checksum":   func(p *Pending) { p.Anchor.PhotoBundle.DerivedSHA256 = "" },
		"zero derived checksum":      func(p *Pending) { p.Anchor.PhotoBundle.DerivedSHA256 = strings.Repeat("0", 64) },
		"unversioned original":       func(p *Pending) { p.Anchor.ProviderVersionID = "null" },
		"retention not elapsed":      func(p *Pending) { p.Anchor.LastRetainedAt = p.CutoffAt.Add(time.Second) },
	} {
		t.Run(name, func(t *testing.T) {
			changed := p
			mutate(&changed)
			if changed.valid() {
				t.Fatal("incomplete or foreign bundle accepted")
			}
		})
	}
	_, _, d := provisionedPhoto(t)
	p.Anchor.ProviderVersionID = strings.Repeat("o", 1024)
	p.Anchor.PhotoBundle.DerivedVersionID = strings.Repeat("d", 1024)
	receipt := mustPending(t, d, p)
	if !receipt.Valid() {
		t.Fatal("maximum bounded version IDs could not be journaled")
	}
	raw, err := os.ReadFile(filepath.Join(d.path, receiptName(p.Lookup(), "pending")))
	if err != nil || len(raw) > maxRecordSize {
		t.Fatalf("photo receipt exceeded the unchanged record bound: %d %v", len(raw), err)
	}
}

func TestPhotoJournalCannotBeOpenedOrWrittenAsSignature(t *testing.T) {
	photoPath, photoKey, photo := provisionedPhoto(t)
	sigPath, sigKey, sig := provisioned(t)
	if other, err := OpenDirectory(t.Context(), photoPath, journalID, photoKey); err == nil {
		other.Close()
		t.Fatal("signature tooling opened photo journal")
	}
	if other, err := OpenDeliveryPhotoDirectory(t.Context(), sigPath, journalID, sigKey); err == nil {
		other.Close()
		t.Fatal("photo tooling opened signature journal")
	}
	if err := ProvisionDirectory(t.Context(), photoPath, journalID, photoKey); err == nil {
		t.Fatal("signature provisioning overwrote photo mount")
	}
	if err := ProvisionDeliveryPhotoDirectory(t.Context(), sigPath, journalID, sigKey); err == nil {
		t.Fatal("photo provisioning overwrote signature mount")
	}
	if _, err := sig.AppendPending(t.Context(), fixturePhotoPending()); !errors.Is(err, ErrInvalid) {
		t.Fatalf("signature writer accepted photo: %v", err)
	}
	if _, err := photo.AppendPending(t.Context(), fixturePending()); !errors.Is(err, ErrInvalid) {
		t.Fatalf("photo writer accepted signature: %v", err)
	}
	if err := photo.CheckMount(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := sig.CheckMount(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestPhotoJournalEmptyCheckpointsAreCohortBound(t *testing.T) {
	_, _, photo := provisionedPhoto(t)
	_, _, sig := provisioned(t)
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32))
	verifier := key.Public().(ed25519.PublicKey)
	photoHead, photoRef, err := photo.SealCheckpoint(t.Context(), 64, CheckpointRef{}, key)
	if err != nil {
		t.Fatal(err)
	}
	sigHead, sigRef, err := sig.SealCheckpoint(t.Context(), 64, CheckpointRef{}, key)
	if err != nil {
		t.Fatal(err)
	}
	if photoHead.Checkpoint.Cohort != CohortUnusedDeliveryPhoto || sigHead.Checkpoint.Cohort != "" || photoRef == sigRef || photoHead.Checkpoint.InventorySHA256 == sigHead.Checkpoint.InventorySHA256 {
		t.Fatal("empty photo and signature checkpoints share a trust context")
	}
	if _, err := photo.Reconcile(t.Context(), 64, sigHead, sigRef, verifier); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("signature head reconciled photo mount: %v", err)
	}
	if _, err := sig.Reconcile(t.Context(), 64, photoHead, photoRef, verifier); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("photo head reconciled signature mount: %v", err)
	}
	if _, _, err := photo.AdvanceCheckpoint(t.Context(), 64, sigHead, sigRef, key); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("signature checkpoint advanced in photo context: %v", err)
	}
	if _, _, err := sig.AdvanceCheckpoint(t.Context(), 64, photoHead, photoRef, key); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("photo checkpoint advanced in signature context: %v", err)
	}
}

func TestPhotoJournalRejectsCopiedSignatureCiphertextAndTampering(t *testing.T) {
	// Reuse the same key and ID deliberately: the record-format domain must
	// still prevent copying authenticated ciphertext between the two cohorts.
	sigPath, key, sig := provisioned(t)
	pending := mustPending(t, sig, fixturePending())
	photoPath := privateFixtureDirectory(t)
	if err := ProvisionDeliveryPhotoDirectory(t.Context(), photoPath, journalID, key); err != nil {
		t.Fatal(err)
	}
	photo, err := OpenDeliveryPhotoDirectory(t.Context(), photoPath, journalID, key)
	if err != nil {
		t.Fatal(err)
	}
	defer photo.Close()
	entries, err := os.ReadDir(sigPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() == mountName {
			continue
		}
		data, err := os.ReadFile(filepath.Join(sigPath, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(photoPath, entry.Name()), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := photo.Read(t.Context(), pending.Pending.Lookup()); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("signature ciphertext read in photo context: %v", err)
	}
	if _, err := photo.Capture(t.Context(), 64); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("mixed ciphertext inventory accepted: %v", err)
	}
	_, _, clean := provisionedPhoto(t)
	receipt := mustPending(t, clean, fixturePhotoPending())
	name := filepath.Join(clean.path, receiptName(receipt.Pending.Lookup(), "pending"))
	raw, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-1] ^= 1
	if err := os.WriteFile(name, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := clean.Read(t.Context(), receipt.Pending.Lookup()); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("altered encrypted bundle accepted: %v", err)
	}
}
