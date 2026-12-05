package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

type signatureRestoreAdmission map[media.SignatureRestoreScope]media.SignatureRestoreCheckpoint

type signatureRestoreAdmissionFiles struct {
	Pin             string `json:"pin_file"`
	CheckpointStore string `json:"checkpoint_store"`
	VerificationKey string `json:"verification_key_file"`
}

func loadSignatureRestoreAdmission(ctx context.Context, configPath string) (signatureRestoreAdmission, error) {
	const maxScopes = 32
	admitted := make(signatureRestoreAdmission)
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
		Scopes []signatureRestoreAdmissionFiles `json:"scopes"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&config) != nil || decoder.Decode(new(any)) != io.EOF || len(config.Scopes) == 0 || len(config.Scopes) > maxScopes {
		return nil, media.ErrInvalidRequest
	}
	for _, files := range config.Scopes {
		checkpoint, err := readSignatureRestoreCheckpoint(ctx, files)
		if err != nil {
			return nil, err
		}
		if _, duplicate := admitted[checkpoint.SignatureRestoreScope]; duplicate {
			return nil, media.ErrInvalidRequest
		}
		admitted[checkpoint.SignatureRestoreScope] = checkpoint
	}
	return admitted, nil
}

func readSignatureRestoreCheckpoint(ctx context.Context, files signatureRestoreAdmissionFiles) (media.SignatureRestoreCheckpoint, error) {
	if !absoluteRestorePath(files.Pin) || !absoluteRestorePath(files.CheckpointStore) || !absoluteRestorePath(files.VerificationKey) {
		return media.SignatureRestoreCheckpoint{}, media.ErrInvalidRequest
	}
	pin, err := mediaerasurejournal.ReadRestorePin(files.Pin)
	if err != nil {
		return media.SignatureRestoreCheckpoint{}, err
	}
	key, err := readRegularFile(files.VerificationKey, ed25519.PublicKeySize)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return media.SignatureRestoreCheckpoint{}, media.ErrInvalidRequest
	}
	store, err := mediaerasurejournal.OpenCheckpointStore(ctx, files.CheckpointStore, pin.JournalID, pin.JournalSHA256, ed25519.PublicKey(key))
	if err != nil {
		return media.SignatureRestoreCheckpoint{}, err
	}
	defer store.Close()
	head, err := store.PinnedLatest(ctx, pin)
	if err != nil {
		return media.SignatureRestoreCheckpoint{}, err
	}
	return media.SignatureRestoreCheckpoint{
		SignatureRestoreScope: media.SignatureRestoreScope{TenantID: uuid.MustParse(pin.Scope.TenantID), Country: pin.Scope.Country,
			NamespaceID: uuid.MustParse(pin.Scope.NamespaceID)},
		JournalID: uuid.MustParse(pin.JournalID), RestoreID: uuid.MustParse(pin.RestoreID),
		DescriptorSHA256: pin.Scope.NamespaceSHA256, JournalDescriptorSHA256: pin.JournalSHA256,
		Ref: pin.Checkpoint, InventorySHA256: head.Checkpoint.InventorySHA256,
	}, nil
}

func absoluteRestorePath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path
}

func (admitted signatureRestoreAdmission) ready(ctx context.Context, repository *media.PostgresRepository) error {
	if err := repository.SignatureRestoreAuthorityReady(ctx); err != nil {
		return err
	}
	required, err := repository.SignatureRestoreRequiredScopes(ctx)
	if err != nil {
		return err
	}
	for _, scope := range required {
		if _, exists := admitted[scope]; !exists {
			return media.ErrDependency
		}
	}
	for _, checkpoint := range admitted {
		if err := repository.SignatureRestoreCheckpointReady(ctx, checkpoint); err != nil {
			return err
		}
	}
	return nil
}

func (admitted signatureRestoreAdmission) allows(binding media.SignatureOriginalBinding) bool {
	checkpoint, ok := admitted[media.SignatureRestoreScope{TenantID: binding.TenantID, Country: binding.Country, NamespaceID: binding.GenerationID}]
	fingerprint, err := binding.Fingerprint()
	return ok && err == nil && checkpoint.DescriptorSHA256 == fingerprint
}

func (admitted signatureRestoreAdmission) configure(repository *media.PostgresRepository) {
	checkpoints := make([]media.SignatureRestoreCheckpoint, 0, len(admitted))
	for _, checkpoint := range admitted {
		checkpoints = append(checkpoints, checkpoint)
	}
	repository.SetSignatureRestoreCheckpoints(checkpoints)
}
