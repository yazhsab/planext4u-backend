//go:build linux || darwin

package mediaerasurejournal

import (
	"context"
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func clonePhotoJournal(t *testing.T, source string, key []byte) *Directory {
	t.Helper()
	path := privateFixtureDirectory(t)
	entries, err := os.ReadDir(source)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(source, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, entry.Name()), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	directory, err := OpenDeliveryPhotoDirectory(t.Context(), path, journalID, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = directory.Close() })
	return directory
}

func TestPhotoCheckpointProtectionIsDurableAndDetectsOldJournalCopies(t *testing.T) {
	path, key, journal := provisionedPhoto(t)
	authority, store, signer := fixtureAuthority(t, journal)
	pending := mustPending(t, journal, fixturePhotoPending())
	protectFixture(t, authority, pending, "")
	head, pendingRef := mustLatest(t, store)
	if pendingRef.Generation != 2 || head.Checkpoint.Cohort != CohortUnusedDeliveryPhoto || head.Checkpoint.VerifiedCount != 0 {
		t.Fatal("pending photo bundle was not independently retained")
	}
	older := clonePhotoJournal(t, path, key)
	verified := mustVerified(t, journal, pending)
	protectFixture(t, authority, pending, verified.SHA256)
	head, verifiedRef := mustLatest(t, store)
	if verifiedRef.Generation != 3 || head.Checkpoint.Cohort != CohortUnusedDeliveryPhoto || head.Checkpoint.VerifiedCount != 1 {
		t.Fatal("complete bundle receipt was not independently retained")
	}
	current, err := journal.Reconcile(t.Context(), 64, head, verifiedRef, signer.Public().(ed25519.PublicKey))
	if err != nil || current.Cohort != CohortUnusedDeliveryPhoto {
		t.Fatal("complete photo journal did not reconcile", err)
	}
	if _, err := older.Reconcile(t.Context(), 64, head, verifiedRef, signer.Public().(ed25519.PublicKey)); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("old journal copy lost derived-version verification without blocking restore: %v", err)
	}
	restarted, err := OpenDeliveryPhotoDirectory(t.Context(), path, journalID, key)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	reopened, err := OpenCheckpointStore(t.Context(), store.path, journalID, fixtureJournalDescriptor, signer.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	resumed, err := NewProtectionAuthority(restarted, reopened, 64, signer)
	if err != nil {
		t.Fatal(err)
	}
	protectFixture(t, resumed, pending, verified.SHA256)
	if _, replay := mustLatest(t, reopened); replay != verifiedRef {
		t.Fatal("lost acknowledgement advanced or replaced the retained checkpoint")
	}
	rolledBack, err := NewProtectionAuthority(older, reopened, 64, signer)
	if err != nil {
		t.Fatal(err)
	}
	if err := rolledBack.ProtectReceipt(t.Context(), journalID, fixtureJournalDescriptor, pending.Pending.Lookup(), pending.SHA256, ""); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("old pending-only journal replaced current verified history: %v", err)
	}
	_, _, signature := provisioned(t)
	wrongCohort, err := NewProtectionAuthority(signature, reopened, 64, signer)
	if err != nil {
		t.Fatal(err)
	}
	if err := wrongCohort.ProtectReceipt(t.Context(), journalID, fixtureJournalDescriptor, pending.Pending.Lookup(), pending.SHA256, ""); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("signature journal used a photo checkpoint authority: %v", err)
	}
	if _, unchanged := mustLatest(t, reopened); unchanged != verifiedRef {
		t.Fatal("rejected old or wrong-cohort journal changed the independent head")
	}
}

func TestPhotoJournalCannotUseOriginalOnlySignatureRecovery(t *testing.T) {
	_, _, journal := provisionedPhoto(t)
	authority, store, _ := fixtureAuthority(t, journal)
	pending := mustPending(t, journal, fixturePhotoPending())
	protectFixture(t, authority, pending, "")
	_, ref := mustLatest(t, store)
	scope := pending.Pending.Anchor.Scope
	pin := RestorePin{RestoreID: "99f236ce-470e-47ac-ac52-70ed9cb60058", JournalID: journalID,
		JournalSHA256: fixtureJournalDescriptor, Checkpoint: ref, Scope: RestoreScope{TenantID: scope.TenantID,
			Country: scope.Country, NamespaceID: scope.NamespaceID, NamespaceSHA256: pending.Pending.Anchor.NamespaceSHA256}}
	request := VerifiedRecoveryRequest{Pin: pin, Lookup: pending.Pending.Lookup(), PendingSHA256: pending.SHA256}
	guard := recoveryGuard(func(context.Context, RestorePin, string, func(context.Context) error) error {
		t.Fatal("photo recovery entered the signature quarantine adapter")
		return nil
	})
	observer := recoveryObserver(func(context.Context, PendingReceipt) (Verified, error) {
		t.Fatal("original-only signature verification inspected a two-object photo bundle")
		return Verified{}, nil
	})
	if _, err := authority.RecoverVerifiedReceipt(t.Context(), request, guard, observer); !errors.Is(err, ErrInvalid) {
		t.Fatalf("signature recovery accepted a photo journal: %v", err)
	}
	candidate := pending.Pending
	candidate.PolicyRevision++
	candidate.ApprovalChangeID = "change-" + strings.Repeat("f", 64)
	recovery := PendingRecoveryRequest{Pin: pin, PriorLookup: pending.Pending.Lookup(), PriorPendingSHA256: pending.SHA256,
		ReservationSHA256: strings.Repeat("a", 64), Candidate: candidate}
	if recovery.valid() {
		t.Fatal("original-only signature recovery admitted a photo bundle reservation")
	}
	if _, unchanged := mustLatest(t, store); unchanged != ref {
		t.Fatal("rejected signature recovery changed photo history")
	}
}
