package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"os"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

type photoRestoreAdmissionEntry struct {
	media.PhotoRestoreCheckpoint
	pin   mediaerasurejournal.RestorePin
	files photoRestoreAdmissionFiles
	key   []byte
	root  os.FileInfo
}
type photoRestoreAdmission map[media.PhotoRestoreScope]photoRestoreAdmissionEntry

type photoRestoreAdmissionFiles struct {
	Pin             string `json:"pin_file"`
	CheckpointStore string `json:"checkpoint_store"`
	VerificationKey string `json:"verification_key_file"`
}

func loadPhotoRestoreAdmission(ctx context.Context, configPath string) (photoRestoreAdmission, error) {
	const maxScopes = 32
	admitted := make(photoRestoreAdmission)
	if configPath == "" {
		return admitted, nil
	}
	if !absoluteRestorePath(configPath) {
		return nil, media.ErrInvalidRequest
	}
	data, err := readRegularFile(configPath, 32<<10)
	if err != nil {
		return nil, err
	}
	var config struct {
		Scopes []photoRestoreAdmissionFiles `json:"scopes"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&config) != nil || decoder.Decode(new(any)) != io.EOF || len(config.Scopes) == 0 || len(config.Scopes) > maxScopes {
		return nil, media.ErrInvalidRequest
	}
	for _, files := range config.Scopes {
		checkpoint, err := readPhotoRestoreCheckpoint(ctx, files)
		if err != nil {
			return nil, err
		}
		if _, duplicate := admitted[checkpoint.PhotoRestoreScope]; duplicate {
			return nil, media.ErrInvalidRequest
		}
		admitted[checkpoint.PhotoRestoreScope] = checkpoint
	}
	return admitted, nil
}

func readPhotoRestoreCheckpoint(ctx context.Context, files photoRestoreAdmissionFiles) (photoRestoreAdmissionEntry, error) {
	if !absoluteRestorePath(files.Pin) || !absoluteRestorePath(files.CheckpointStore) || !absoluteRestorePath(files.VerificationKey) {
		return photoRestoreAdmissionEntry{}, media.ErrInvalidRequest
	}
	pin, err := mediaerasurejournal.ReadRestorePin(files.Pin)
	if err != nil || pin.Scope.Country != "IN" {
		return photoRestoreAdmissionEntry{}, media.ErrInvalidRequest
	}
	key, err := readRegularFile(files.VerificationKey, ed25519.PublicKeySize)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return photoRestoreAdmissionEntry{}, media.ErrInvalidRequest
	}
	root, err := os.Lstat(files.CheckpointStore)
	if err != nil || !root.IsDir() || root.Mode().Perm() != 0700 || root.Mode()&os.ModeSymlink != 0 {
		return photoRestoreAdmissionEntry{}, media.ErrDependency
	}
	store, err := mediaerasurejournal.OpenCheckpointStore(ctx, files.CheckpointStore, pin.JournalID, pin.JournalSHA256, ed25519.PublicKey(key))
	if err != nil {
		return photoRestoreAdmissionEntry{}, err
	}
	defer store.Close()
	head, err := store.PinnedLatest(ctx, pin)
	if err != nil || head.Checkpoint.Cohort != mediaerasurejournal.CohortUnusedDeliveryPhoto {
		return photoRestoreAdmissionEntry{}, media.ErrDependency
	}
	receipts, err := head.Checkpoint.TerminalPhotoReceiptsSHA256(pin.Scope)
	if err != nil {
		return photoRestoreAdmissionEntry{}, media.ErrDependency
	}
	entry := photoRestoreAdmissionEntry{PhotoRestoreCheckpoint: media.PhotoRestoreCheckpoint{
		PhotoRestoreScope: media.PhotoRestoreScope{TenantID: uuid.MustParse(pin.Scope.TenantID), Country: pin.Scope.Country,
			NamespaceID: uuid.MustParse(pin.Scope.NamespaceID)},
		JournalID: uuid.MustParse(pin.JournalID), RestoreID: uuid.MustParse(pin.RestoreID),
		DescriptorSHA256: pin.Scope.NamespaceSHA256, JournalDescriptorSHA256: pin.JournalSHA256,
		Ref: pin.Checkpoint, InventorySHA256: head.Checkpoint.InventorySHA256, TerminalReceiptsSHA256: receipts,
	}, pin: pin, files: files, key: append([]byte(nil), key...), root: root}
	if err := entry.verify(ctx); err != nil {
		return photoRestoreAdmissionEntry{}, err
	}
	return entry, nil
}

func (admitted photoRestoreAdmission) ready(ctx context.Context, repository *media.PostgresRepository) error {
	if err := admitted.verifyPins(ctx); err != nil {
		return err
	}
	if err := repository.PhotoRestoreAuthorityReady(ctx); err != nil {
		return err
	}
	required, err := repository.PhotoRestoreRequiredScopes(ctx)
	if err != nil {
		return err
	}
	for _, scope := range required {
		if _, exists := admitted[scope]; !exists {
			return media.ErrDependency
		}
	}
	for _, checkpoint := range admitted {
		if err := repository.PhotoRestoreCheckpointReady(ctx, checkpoint.PhotoRestoreCheckpoint); err != nil {
			return err
		}
	}
	return nil
}

func (admitted photoRestoreAdmission) allows(binding media.DeliveryPhotoStorageBinding) bool {
	checkpoint, ok := admitted[media.PhotoRestoreScope{TenantID: binding.TenantID, Country: binding.Country, NamespaceID: binding.GenerationID}]
	fingerprint, err := binding.Fingerprint()
	return ok && err == nil && checkpoint.DescriptorSHA256 == fingerprint
}

func (admitted photoRestoreAdmission) configure(repository *media.PostgresRepository) {
	checkpoints := make([]media.PhotoRestoreCheckpoint, 0, len(admitted))
	for _, checkpoint := range admitted {
		checkpoints = append(checkpoints, checkpoint.PhotoRestoreCheckpoint)
	}
	repository.SetPhotoRestoreCheckpoints(checkpoints)
	repository.SetPhotoRestorePinGuard(admitted.verifyPins)
}

func (entry photoRestoreAdmissionEntry) verify(ctx context.Context) error {
	if ctx == nil || ctx.Err() != nil {
		return media.ErrDependency
	}
	pin, err := mediaerasurejournal.ReadRestorePin(entry.files.Pin)
	if err != nil || pin != entry.pin {
		return media.ErrDependency
	}
	key, err := readRegularFile(entry.files.VerificationKey, ed25519.PublicKeySize)
	if err != nil || !bytes.Equal(key, entry.key) {
		return media.ErrDependency
	}
	root, err := os.Lstat(entry.files.CheckpointStore)
	if err != nil || !root.IsDir() || root.Mode().Perm() != 0700 || root.Mode()&os.ModeSymlink != 0 || !os.SameFile(entry.root, root) {
		return media.ErrDependency
	}
	store, err := mediaerasurejournal.OpenCheckpointStore(ctx, entry.files.CheckpointStore, pin.JournalID, pin.JournalSHA256, ed25519.PublicKey(key))
	if err != nil {
		return media.ErrDependency
	}
	defer store.Close()
	head, err := store.PinnedLatest(ctx, pin)
	if err != nil || head.Checkpoint.Cohort != mediaerasurejournal.CohortUnusedDeliveryPhoto ||
		head.Checkpoint.InventorySHA256 != entry.InventorySHA256 {
		return media.ErrDependency
	}
	return nil
}
func (admitted photoRestoreAdmission) verifyPins(ctx context.Context) error {
	for _, entry := range admitted {
		if err := entry.verify(ctx); err != nil {
			return err
		}
	}
	return nil
}
