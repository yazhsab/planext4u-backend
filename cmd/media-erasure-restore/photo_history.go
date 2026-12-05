//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediawriterfence"
)

const photoHistoryInventoryFormat = "P4U_PHOTO_RECOVERY_VERSION_INVENTORY_V1"
const maxPhotoHistoryInventoryBytes = 12 << 20

type photoHistoryInventoryDocument struct {
	Format    string                       `json:"format"`
	Scope     mediawriterfence.PhotoScope  `json:"scope"`
	Inventory media.PhotoRecoveryInventory `json:"inventory"`
}

type photoHistoryFiles struct {
	inventory, approval, publicKey string
}

func photoHistoryConfig(value func(string) string) photoHistoryFiles {
	return photoHistoryFiles{value("PROVIDER_VERSION_INVENTORY_FILE"), value("HISTORICAL_APPROVAL_FILE"), value("HISTORICAL_APPROVAL_PUBLIC_KEY_FILE")}
}

func checkPhotoHistoryFiles(cfg originalRecoveryConfig, seal string, files photoHistoryFiles) error {
	// The inventory has its own larger bound. Check its identity alongside the
	// other trusted inputs so no one file can stand in for two authorities.
	paths := []string{cfg.source.pinFile, cfg.source.journalKeyFile, cfg.source.verifierFile, cfg.source.databaseURLFile, seal,
		cfg.fenceFile, cfg.fenceKeyFile, files.approval, files.publicKey}
	return checkPhotoInventoryFile(cfg.source, files.inventory, paths)
}

func checkPhotoInventoryFile(config restoreConfig, inventoryPath string, paths []string) error {
	if err := checkOriginalRecoveryFiles(config, paths); err != nil {
		return err
	}
	inventoryInfo, err := os.Lstat(inventoryPath)
	if err != nil || !originalRecoveryOutputPath(config, inventoryPath) || !privateFile(inventoryInfo, maxPhotoHistoryInventoryBytes) {
		return errRestoreBlocked
	}
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err != nil || os.SameFile(inventoryInfo, info) {
			return errRestoreBlocked
		}
	}
	return nil
}

func readPhotoHistoryInventory(path string) ([]byte, os.FileInfo, error) {
	physical, err := filepath.EvalSymlinks(path)
	if err != nil || physical != path || !absolutePath(path) {
		return nil, nil, errRestoreBlocked
	}
	before, err := os.Lstat(path)
	if err != nil || !privateFile(before, maxPhotoHistoryInventoryBytes) {
		return nil, nil, errRestoreBlocked
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, errRestoreBlocked
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !privateFile(opened, maxPhotoHistoryInventoryBytes) || !os.SameFile(before, opened) {
		return nil, nil, errRestoreBlocked
	}
	body, err := io.ReadAll(io.LimitReader(file, maxPhotoHistoryInventoryBytes+1))
	after, statErr := os.Lstat(path)
	if err != nil || statErr != nil || !privateFile(after, maxPhotoHistoryInventoryBytes) || !os.SameFile(opened, after) ||
		int64(len(body)) != opened.Size() || opened.Size() != after.Size() || !opened.ModTime().Equal(after.ModTime()) {
		return nil, nil, errRestoreBlocked
	}
	return body, opened, nil
}

func (op approvedPhotoOperation) openPhotoHistory(ctx context.Context, provider *approvedPhotoProvider, scope mediawriterfence.PhotoScope,
	auth media.PhotoRestoreRecoveryDatabaseAuthorization, fenceKey ed25519.PublicKey) (*media.PhotoHistoricalRecoveryInventory, func(context.Context) error, error) {
	files := provider.history
	key, err := readIndependentRecoveryFenceKey(op.source.pinnedSource, files.publicKey, provider.seal)
	if err != nil || bytes.Equal(key, fenceKey) || checkpointSeedMatches(key, fenceKey) || checkpointSeedMatches(fenceKey, key) {
		return nil, nil, errRestoreBlocked
	}
	body, info, err := readPhotoHistoryInventory(files.inventory)
	if err != nil {
		return nil, nil, errRestoreBlocked
	}
	var document photoHistoryInventoryDocument
	if json.Unmarshal(body, &document) != nil || document.Format != photoHistoryInventoryFormat || document.Scope != scope {
		return nil, nil, errRestoreBlocked
	}
	canonical, err := json.Marshal(document)
	if err != nil || !bytes.Equal(canonical, body) {
		return nil, nil, errRestoreBlocked
	}
	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])
	review, err := mediawriterfence.OpenPhotoHistoryApproval(ctx, files.approval, key, scope, digest, auth.AttemptSHA256,
		auth.Pending.Pending.AuthorizedAt, auth.LeaseUntil, time.Now)
	if err != nil {
		return nil, nil, errRestoreBlocked
	}
	check := func(ctx context.Context) error {
		currentKey, err := readIndependentRecoveryFenceKey(op.source.pinnedSource, files.publicKey, provider.seal)
		if err != nil || !bytes.Equal(key, currentKey) {
			return errRestoreBlocked
		}
		current, currentInfo, err := readPhotoHistoryInventory(files.inventory)
		if err != nil || !os.SameFile(info, currentInfo) || info.Mode() != currentInfo.Mode() ||
			!info.ModTime().Equal(currentInfo.ModTime()) || sum != sha256.Sum256(current) {
			return errRestoreBlocked
		}
		return review.Check(ctx, auth.AttemptSHA256, auth.LeaseUntil)
	}
	return &media.PhotoHistoricalRecoveryInventory{Inventory: document.Inventory, SHA256: digest}, check, nil
}
