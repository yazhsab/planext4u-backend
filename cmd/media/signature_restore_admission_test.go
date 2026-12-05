package main

import (
	"bytes"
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

func TestSignatureRestoreStartupRequiresExactIndependentPin(t *testing.T) {
	ctx := t.Context()
	if admitted, err := loadSignatureRestoreAdmission(ctx, ""); err != nil || len(admitted) != 0 {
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
	if err := mediaerasurejournal.ProvisionDirectory(ctx, journalDir, journalID, journalKey); err != nil {
		t.Fatal(err)
	}
	journal, err := mediaerasurejournal.OpenDirectory(ctx, journalDir, journalID, journalKey)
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
	binding := media.SignatureOriginalBinding{TenantID: tenant, GenerationID: uuid.New(), Country: "IN", Partition: "aws",
		AccountID: "123456789012", Region: "ap-south-1", Bucket: "p4u-signature-restore-fixture", KeyPrefix: "tenants/" + tenant.String() + "/owners/"}
	fingerprint, err := binding.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	pin := mediaerasurejournal.RestorePin{
		RestoreID: uuid.NewString(), Scope: mediaerasurejournal.RestoreScope{TenantID: tenant.String(), Country: binding.Country,
			NamespaceID: binding.GenerationID.String(), NamespaceSHA256: fingerprint},
		JournalID: journalID, JournalSHA256: journalDescriptor, Checkpoint: ref,
	}
	files := signatureRestoreAdmissionFiles{Pin: filepath.Join(configDir, "incident.json"), CheckpointStore: storeDir,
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
	writeConfig := func(scopes ...signatureRestoreAdmissionFiles) string {
		t.Helper()
		path := filepath.Join(configDir, "media-admissions.json")
		writeJSON(path, struct {
			Scopes []signatureRestoreAdmissionFiles `json:"scopes"`
		}{Scopes: scopes})
		return path
	}
	if err := os.WriteFile(files.VerificationKey, public, 0o600); err != nil {
		t.Fatal(err)
	}
	writeJSON(files.Pin, pin)
	config := writeConfig(files)
	admitted, err := loadSignatureRestoreAdmission(ctx, config)
	scope := media.SignatureRestoreScope{TenantID: tenant, Country: binding.Country, NamespaceID: binding.GenerationID}
	if err != nil || len(admitted) != 1 || !admitted.allows(binding) || admitted[scope].RestoreID.String() != pin.RestoreID ||
		admitted[scope].Ref != ref || admitted[scope].InventorySHA256 != head.Checkpoint.InventorySHA256 {
		t.Fatal("exact independent admission was not loaded", err)
	}
	other := binding
	other.Bucket = "p4u-other-signature-fixture"
	if admitted.allows(other) {
		t.Fatal("same namespace identifier admitted a different provider descriptor")
	}
	if _, err := loadSignatureRestoreAdmission(ctx, writeConfig(files, files)); !errors.Is(err, media.ErrInvalidRequest) {
		t.Fatal("duplicate restore configuration was accepted", err)
	}
	pin.Checkpoint.SHA256 = strings.Repeat("a", 64)
	writeJSON(files.Pin, pin)
	if _, err := loadSignatureRestoreAdmission(ctx, writeConfig(files)); !errors.Is(err, mediaerasurejournal.ErrCheckpointMismatch) {
		t.Fatal("mismatched independently pinned checkpoint was accepted", err)
	}
}
