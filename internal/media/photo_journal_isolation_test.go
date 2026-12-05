package media

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

func TestSignatureProviderToolsRefuseValidPhotoBundleReceipts(t *testing.T) {
	fixture, _, signature := signaturePurgeFixture(t)
	path := t.TempDir()
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
	id, key := uuid.NewString(), []byte(strings.Repeat("p", 32))
	if err := mediaerasurejournal.ProvisionDeliveryPhotoDirectory(t.Context(), path, id, key); err != nil {
		t.Fatal(err)
	}
	photo, err := mediaerasurejournal.OpenDeliveryPhotoDirectory(t.Context(), path, id, key)
	if err != nil {
		t.Fatal(err)
	}
	defer photo.Close()
	pending := signature.Pending
	pending.Anchor.Cohort = mediaerasurejournal.CohortUnusedDeliveryPhoto
	pending.Anchor.PhotoBundle = mediaerasurejournal.PhotoBundleAnchor{
		OrderID: uuid.NewString(), CustomerID: uuid.NewString(), UsedPhotoID: uuid.NewString(),
		ProcessingVersion: "private-v1", DerivedVersionID: "synthetic-derived-version", DerivedSHA256: strings.Repeat("f", 64),
	}
	receipt, err := photo.AppendPending(t.Context(), pending)
	if err != nil || !receipt.Valid() {
		t.Fatal("valid photo receipt fixture rejected", err)
	}
	purger, err := fixture.newPurger(t, photo)
	if err != nil {
		t.Fatal(err)
	}
	if proof, err := purger.PurgeSignatureOriginal(t.Context(), fixture.base.asset, pending.Lookup(), receipt.SHA256, fixture.now); !errors.Is(err, ErrVersionPurgeBlocked) || proof != "" {
		t.Fatalf("signature purger accepted a two-object photo receipt: %q %v", proof, err)
	}
	verifier := fixture.newRestoreVerifier(t)
	if proof, err := verifier.VerifyPendingSignatureOriginalRestore(t.Context(), receipt); !errors.Is(err, ErrInvalidRequest) || proof.ProofSHA256 != "" {
		t.Fatalf("signature restore observer accepted a photo pending receipt: %+v %v", proof, err)
	}
	if _, err := photo.AppendVerified(t.Context(), mediaerasurejournal.Verified{Lookup: pending.Lookup(), PendingSHA256: receipt.SHA256,
		ObservedAt: fixture.now, ProofSHA256: strings.Repeat("e", 64)}); err != nil {
		t.Fatal(err)
	}
	status, err := photo.Read(t.Context(), pending.Lookup())
	if err != nil {
		t.Fatal(err)
	}
	if proof, _, err := verifier.VerifySignatureOriginalRestore(t.Context(), status); !errors.Is(err, ErrInvalidRequest) || proof != "" {
		t.Fatalf("signature restore observer accepted a photo verified receipt: %q %v", proof, err)
	}
	if fixture.puts != 0 || len(fixture.deletes) != 0 {
		t.Fatal("wrong-cohort provider tools performed a mutation")
	}
}

func TestSignatureRecoveryBrokerRefusesPhotoOriginalAndDerivedBundle(t *testing.T) {
	f := newSignatureRecoveryFixture(t)
	path := t.TempDir()
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
	id := f.auth.Pin.JournalID
	key := []byte(strings.Repeat("p", 32))
	if err := mediaerasurejournal.ProvisionDeliveryPhotoDirectory(t.Context(), path, id, key); err != nil {
		t.Fatal(err)
	}
	journal, err := mediaerasurejournal.OpenDeliveryPhotoDirectory(t.Context(), path, id, key)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	bundle := mediaerasurejournal.PhotoBundleAnchor{OrderID: uuid.NewString(), CustomerID: uuid.NewString(), UsedPhotoID: uuid.NewString(), ProcessingVersion: "private-v1", DerivedVersionID: "synthetic-derived-version", DerivedSHA256: strings.Repeat("f", 64)}
	convert := func(p mediaerasurejournal.PendingReceipt) mediaerasurejournal.PendingReceipt {
		t.Helper()
		input := p.Pending
		input.Anchor.Cohort = mediaerasurejournal.CohortUnusedDeliveryPhoto
		input.Anchor.PhotoBundle = bundle
		result, err := journal.AppendPending(t.Context(), input)
		if err != nil || !result.Valid() {
			t.Fatal("photo journal receipt rejected", err)
		}
		return result
	}
	f.auth.OriginalPending = convert(f.auth.OriginalPending)
	f.auth.Pending = convert(f.auth.Pending)
	f.request.OriginalPendingSHA256 = f.auth.OriginalPending.SHA256
	f.request.PendingSHA256 = f.auth.Pending.SHA256
	if proof, err := f.broker.RecoverSignatureOriginal(t.Context(), f.request); !errors.Is(err, ErrInvalidRequest) || proof != "" {
		t.Fatalf("original-only recovery broker accepted a two-object photo bundle: %q %v", proof, err)
	}
	if len(f.wire.policies) != 0 || f.wire.puts != 0 || len(f.wire.deletes) != 0 {
		t.Fatal("wrong-cohort recovery issued a mutation policy or changed provider state")
	}
}
