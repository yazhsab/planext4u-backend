package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

func TestPhotoRestoreStartupRequiresExactIndependentPin(t *testing.T) {
	ctx := t.Context()
	if admitted, err := loadPhotoRestoreAdmission(ctx, ""); err != nil || len(admitted) != 0 {
		t.Fatal("empty restore config should load no admissions", err)
	}
	journalDir, storeDir, configDir := t.TempDir(), t.TempDir(), t.TempDir()
	for _, directory := range []string{journalDir, storeDir} {
		if err := os.Chmod(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	journalID, journalDescriptor := uuid.NewString(), strings.Repeat("b", 64)
	journalKey := bytes.Repeat([]byte{0x94}, 32)
	if err := mediaerasurejournal.ProvisionDeliveryPhotoDirectory(ctx, journalDir, journalID, journalKey); err != nil {
		t.Fatal(err)
	}
	journal, err := mediaerasurejournal.OpenDeliveryPhotoDirectory(ctx, journalDir, journalID, journalKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = journal.Close() })
	public, signer, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := mediaerasurejournal.ProvisionCheckpointStore(ctx, storeDir, journalDescriptor, journal, 32, signer); err != nil {
		t.Fatal(err)
	}
	store, err := mediaerasurejournal.OpenCheckpointStore(ctx, storeDir, journalID, journalDescriptor, public)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	head, ref, err := store.Latest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tenant := uuid.New()
	binding := media.DeliveryPhotoStorageBinding{TenantID: tenant, GenerationID: uuid.New(), Country: "IN", Partition: "aws",
		AccountID: "123456789012", Region: "ap-south-1", OriginalBucket: "p4u-photo-original-restore-fixture", ProcessedBucket: "p4u-photo-processed-restore-fixture", UploadRoleARN: "arn:aws:iam::123456789012:role/photo-upload", ProcessorRoleARN: "arn:aws:iam::123456789012:role/photo-process", ErasureRoleARN: "arn:aws:iam::123456789012:role/photo-erasure", KeyPrefix: "tenants/" + tenant.String() + "/owners/"}
	fingerprint, err := binding.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	pin := mediaerasurejournal.RestorePin{
		RestoreID: uuid.NewString(), Scope: mediaerasurejournal.RestoreScope{TenantID: tenant.String(), Country: binding.Country,
			NamespaceID: binding.GenerationID.String(), NamespaceSHA256: fingerprint},
		JournalID: journalID, JournalSHA256: journalDescriptor, Checkpoint: ref,
	}
	files := photoRestoreAdmissionFiles{Pin: filepath.Join(configDir, "incident.json"), CheckpointStore: storeDir,
		VerificationKey: filepath.Join(configDir, "public-key")}
	writeJSON := func(path string, value any) {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig := func(scopes ...photoRestoreAdmissionFiles) string {
		t.Helper()
		path := filepath.Join(configDir, "media-admissions.json")
		writeJSON(path, struct {
			Scopes []photoRestoreAdmissionFiles `json:"scopes"`
		}{Scopes: scopes})
		return path
	}
	if err := os.WriteFile(files.VerificationKey, public, 0o600); err != nil {
		t.Fatal(err)
	}
	writeJSON(files.Pin, pin)
	config := writeConfig(files)
	admitted, err := loadPhotoRestoreAdmission(ctx, config)
	scope := media.PhotoRestoreScope{TenantID: tenant, Country: binding.Country, NamespaceID: binding.GenerationID}
	if err != nil || len(admitted) != 1 || !admitted.allows(binding) || admitted[scope].RestoreID.String() != pin.RestoreID ||
		admitted[scope].Ref != ref || admitted[scope].InventorySHA256 != head.Checkpoint.InventorySHA256 {
		t.Fatal("exact independent admission was not loaded", err)
	}
	rotated := pin
	rotated.RestoreID = uuid.NewString()
	writeJSON(files.Pin, rotated)
	if admitted.verifyPins(ctx) == nil {
		t.Fatal("active admission ignored an independently rotated incident")
	}
	writeJSON(files.Pin, pin)
	if err := admitted.verifyPins(ctx); err != nil {
		t.Fatal("exact unchanged incident rejected", err)
	}
	if err := os.WriteFile(files.VerificationKey, bytes.Repeat([]byte{2}, 32), 0600); err != nil {
		t.Fatal(err)
	}
	if admitted.verifyPins(ctx) == nil {
		t.Fatal("active admission ignored verification key rotation")
	}
	if err := os.WriteFile(files.VerificationKey, public, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(storeDir, 0755); err != nil {
		t.Fatal(err)
	}
	if admitted.verifyPins(ctx) == nil {
		t.Fatal("active admission ignored an unsafe checkpoint directory mode")
	}
	if err := os.Chmod(storeDir, 0700); err != nil {
		t.Fatal(err)
	}
	other := binding
	other.OriginalBucket = "p4u-other-signature-fixture"
	if admitted.allows(other) {
		t.Fatal("same namespace identifier admitted a different provider descriptor")
	}
	if _, err := loadPhotoRestoreAdmission(ctx, writeConfig(files, files)); !errors.Is(err, media.ErrInvalidRequest) {
		t.Fatal("duplicate restore configuration was accepted", err)
	}
	pin.Checkpoint.SHA256 = strings.Repeat("a", 64)
	writeJSON(files.Pin, pin)
	if _, err := loadPhotoRestoreAdmission(ctx, writeConfig(files)); !errors.Is(err, media.ErrDependency) {
		t.Fatal("mismatched independently pinned checkpoint was accepted", err)
	}
	pin.Checkpoint = ref
	writeJSON(files.Pin, pin)
	if err := admitted.verifyPins(ctx); err != nil {
		t.Fatal("original independent admission did not recover", err)
	}
	authority, err := mediaerasurejournal.NewProtectionAuthority(journal, store, 32, signer)
	if err != nil {
		t.Fatal(err)
	}
	intent := mediaerasurejournal.TerminalPhotoErasureIntent{
		Pin: pin, Asset: mediaerasurejournal.Scope{TenantID: pin.Scope.TenantID, Country: "IN",
			SubjectID: uuid.NewString(), AssetID: uuid.NewString(), NamespaceID: pin.Scope.NamespaceID},
		EvidenceSHA256: strings.Repeat("1", 64), PlanSHA256: strings.Repeat("2", 64),
		InventorySHA256: strings.Repeat("3", 64), VersionManifestSHA256: strings.Repeat("4", 64),
		WriterTrustSHA256: strings.Repeat("5", 64), ReviewerTrustSHA256: strings.Repeat("6", 64),
	}
	if err := authority.ReserveTerminalPhotoErasure(ctx, intent, admissionFixtureErasureGuard{}); err != nil {
		t.Fatal("fixture terminal reservation failed", err)
	}
	if err := admitted.verifyPins(ctx); !errors.Is(err, media.ErrDependency) {
		t.Fatal("running Media continued to admit the original pin after a terminal reservation", err)
	}
	if _, err := loadPhotoRestoreAdmission(ctx, config); !errors.Is(err, media.ErrDependency) {
		t.Fatal("Media startup admitted a terminal reservation", err)
	}
}

type admissionFixtureErasureGuard struct{}

func (admissionFixtureErasureGuard) WithTerminalPhotoErasureAuthority(ctx context.Context, _ mediaerasurejournal.TerminalPhotoErasureIntent,
	apply func(context.Context, func(context.Context) error) error) error {
	return apply(ctx, func(held context.Context) error { return held.Err() })
}

func TestPhotoRestoreStartupRejectsAnEmptySignatureCheckpoint(t *testing.T) {
	ctx := t.Context()
	journalDir, storeDir, filesDir := t.TempDir(), t.TempDir(), t.TempDir()
	for _, path := range []string{journalDir, storeDir} {
		if err := os.Chmod(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	journalID, descriptor := uuid.NewString(), strings.Repeat("c", 64)
	if err := mediaerasurejournal.ProvisionDirectory(ctx, journalDir, journalID, bytes.Repeat([]byte{5}, 32)); err != nil {
		t.Fatal(err)
	}
	journal, err := mediaerasurejournal.OpenDirectory(ctx, journalDir, journalID, bytes.Repeat([]byte{5}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	public, signer, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := mediaerasurejournal.ProvisionCheckpointStore(ctx, storeDir, descriptor, journal, 32, signer); err != nil {
		t.Fatal(err)
	}
	store, err := mediaerasurejournal.OpenCheckpointStore(ctx, storeDir, journalID, descriptor, public)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	_, ref, err := store.Latest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pin := mediaerasurejournal.RestorePin{RestoreID: uuid.NewString(), Scope: mediaerasurejournal.RestoreScope{TenantID: uuid.NewString(), Country: "IN", NamespaceID: uuid.NewString(), NamespaceSHA256: strings.Repeat("d", 64)}, JournalID: journalID, JournalSHA256: descriptor, Checkpoint: ref}
	files := photoRestoreAdmissionFiles{Pin: filepath.Join(filesDir, "incident.json"), CheckpointStore: storeDir, VerificationKey: filepath.Join(filesDir, "public-key")}
	raw, err := json.Marshal(pin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(files.Pin, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(files.VerificationKey, public, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readPhotoRestoreCheckpoint(ctx, files); !errors.Is(err, media.ErrDependency) {
		t.Fatal("photo startup accepted signature cohort with an empty inventory", err)
	}
}
