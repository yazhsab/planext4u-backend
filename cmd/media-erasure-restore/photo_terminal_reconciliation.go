//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

func runTerminalPhotoReconciliation(ctx context.Context, phase string, value func(string) string, output, diagnostic io.Writer) int {
	legacy := phase == "reconcile-legacy-terminal-photo-erasure" || phase == "adopt-legacy-terminal-photo-erasure" ||
		phase == "replay-legacy-terminal-photo-erasure"
	adopting := phase == "adopt-terminal-photo-erasure" || phase == "adopt-legacy-terminal-photo-erasure"
	enable := "TERMINAL_ERASURE_RECONCILIATION_ENABLED"
	switch phase {
	case "adopt-terminal-photo-erasure", "adopt-legacy-terminal-photo-erasure":
		enable = "TERMINAL_ERASURE_ADOPTION_ENABLED"
	case "replay-terminal-photo-erasure", "replay-legacy-terminal-photo-erasure":
		enable = "TERMINAL_ERASURE_REPLAY_ENABLED"
	}
	if legacy {
		enable = "LEGACY_" + enable
	}
	if value(enable) != "true" {
		fmt.Fprintln(diagnostic, "terminal photo restore phase is disabled")
		return 2
	}
	cfg, err := loadRestoreConfig(value, true)
	login, receipt := value("DATABASE_LOGIN_ROLE"), value("TERMINAL_ERASURE_RECEIPT_FILE")
	inventory := value("PROVIDER_VERSION_INVENTORY_FILE")
	var legacyPlan string
	paths := []string{cfg.pinFile, cfg.journalKeyFile, cfg.verifierFile, cfg.databaseURLFile, receipt}
	if legacy {
		inventory, legacyPlan = value("LEGACY_PROVENANCE_INPUT_FILE"), value("LEGACY_ERASURE_PLAN_FILE")
		paths = append(paths, legacyPlan)
	}
	seed := value("RECOVERY_SIGNING_SEED_FILE")
	if adopting {
		paths = append(paths, seed)
	}
	if ctx == nil || err != nil || !photoSQLName.MatchString(login) || login == "planext4u_media_owner" ||
		!adopting && seed != "" || value("BARRIER_SEAL_FILE") != "" ||
		checkPhotoInventoryFile(cfg, inventory, paths) != nil {
		fmt.Fprintln(diagnostic, "invalid terminal photo restore configuration")
		return 2
	}
	successorID, pinOutput := "", ""
	var signer ed25519.PrivateKey
	if adopting {
		successorID, pinOutput = value("RECOVERY_SUCCESSOR_RESTORE_ID"), value("TERMINAL_SUCCESSOR_PIN_FILE")
		if !validTerminalSuccessorOutput(cfg, pinOutput, successorID, append(paths, inventory)) {
			fmt.Fprintln(diagnostic, "invalid terminal successor pin destination")
			return 2
		}
		signer, err = loadRecoverySigner(value, cfg)
		if err != nil {
			fmt.Fprintln(diagnostic, "independent terminal restore signer unavailable")
			return 2
		}
		defer clear(signer)
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var result originalRecoveryResult
	if legacy {
		result, err = reconcileLegacyTerminalPhoto(ctx, cfg, phase, login, receipt, inventory, legacyPlan, successorID, pinOutput, signer, value)
	} else {
		result, err = reconcileTerminalPhoto(ctx, cfg, phase, login, receipt, inventory, successorID, pinOutput, signer, value)
	}
	if err != nil {
		fmt.Fprintln(diagnostic, "terminal photo restore phase blocked")
		return 1
	}
	if json.NewEncoder(output).Encode(result) != nil {
		return 1
	}
	return 3
}

func validTerminalSuccessorOutput(cfg restoreConfig, path, successorID string, inputs []string) bool {
	id, err := uuid.Parse(successorID)
	if !originalRecoveryOutputPath(cfg, path) || err != nil || id == uuid.Nil || id.String() != successorID {
		return false
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil || parent != filepath.Dir(path) {
		return false
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return true
	}
	if err != nil {
		return false
	}
	for _, input := range inputs {
		other, err := os.Lstat(input)
		if err != nil || os.SameFile(info, other) {
			return false
		}
	}
	existing, err := mediaerasurejournal.ReadRestorePin(path)
	return err == nil && existing.RestoreID == successorID
}

type terminalRestoreInput struct {
	path string
	body []byte
	file os.FileInfo
}

func readTerminalRestoreInput(path string, target any) (terminalRestoreInput, error) {
	body, file, err := readPhotoHistoryInventory(path)
	if err != nil || json.Unmarshal(body, target) != nil {
		return terminalRestoreInput{}, errRestoreBlocked
	}
	canonical, err := json.Marshal(target)
	if err != nil || !bytes.Equal(body, canonical) {
		return terminalRestoreInput{}, errRestoreBlocked
	}
	return terminalRestoreInput{path, body, file}, nil
}

func (input terminalRestoreInput) check() error {
	body, file, err := readPhotoHistoryInventory(input.path)
	if err != nil || !os.SameFile(file, input.file) || file.Mode() != input.file.Mode() ||
		!file.ModTime().Equal(input.file.ModTime()) || !bytes.Equal(body, input.body) {
		return errRestoreBlocked
	}
	return nil
}

func reconcileTerminalPhoto(ctx context.Context, cfg restoreConfig, phase, login, receiptPath, inventoryPath, successorID, pinOutput string,
	signer ed25519.PrivateKey, value func(string) string) (originalRecoveryResult, error) {
	source, err := openPhotoPinnedSource(ctx, cfg)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	defer source.close()
	var receipt terminalPhotoErasureReceipt
	receiptInput, err := readTerminalRestoreInput(receiptPath, &receipt)
	intent := receipt.Intent
	if err != nil || receipt.Format != terminalPhotoErasureReceiptFormat || !intent.Valid() || (phase != "replay-terminal-photo-erasure" && intent.Pin != source.pin) ||
		receipt.ProofSHA256 != media.TerminalPhotoErasureProofSHA256(intent) {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	var inventory terminalPhotoInventoryDocument
	inventoryInput, err := readTerminalRestoreInput(inventoryPath, &inventory)
	if err != nil || inventory.Format != terminalReferenceInventoryFormat || terminalPhotoDigest(inventoryInput.body) != intent.InventorySHA256 ||
		inventory.Inventory.ManifestSHA256() != intent.VersionManifestSHA256 {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	checkSource := func(ctx context.Context) error {
		if source.check(ctx) != nil || receiptInput.check() != nil || inventoryInput.check() != nil {
			return errRestoreBlocked
		}
		return ctx.Err()
	}
	if err := checkSource(ctx); err != nil {
		return originalRecoveryResult{}, err
	}
	pool, err := openPhotoRestoreDatabase(ctx, cfg, login)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	defer pool.Close()
	receiptSHA := terminalPhotoDigest(receiptInput.body)
	if phase == "replay-terminal-photo-erasure" {
		if _, err := source.plan(ctx); err != nil {
			return originalRecoveryResult{}, err
		}
		proof, err := media.ReplayAdoptedTerminalPhotoRestore(ctx, pool, source.store, source.pin, intent,
			inventory.Evidence, receiptSHA, checkSource)
		if err != nil {
			return originalRecoveryResult{}, err
		}
		return originalRecoveryResult{Status: "TERMINAL_ERASURE_REPLAYED_OWNER_RELEASE_REQUIRED", Checkpoint: &source.pin.Checkpoint,
			InventorySHA256: intent.InventorySHA256, ProofSHA256: proof.SHA256()}, nil
	}
	if signer != nil {
		check := func(ctx context.Context) error {
			current, err := loadRecoverySigner(value, cfg)
			defer clear(current)
			if err != nil || !bytes.Equal(current, signer) {
				return errRestoreBlocked
			}
			return checkSource(ctx)
		}
		authority, err := mediaerasurejournal.NewProtectionAuthority(source.journal, source.store, cfg.maxFiles, signer)
		if err != nil {
			return originalRecoveryResult{}, err
		}
		successor, err := media.AdoptTerminalPhotoRestore(ctx, pool, authority, intent, inventory.Evidence, receiptSHA, successorID, check)
		if err != nil {
			return originalRecoveryResult{}, err
		}
		body, err := json.Marshal(successor)
		if err != nil || writeRecoveryEvidenceBytes(originalRecoveryConfig{source: cfg, scopeFile: pinOutput}, body, 2048,
			func() error { return check(ctx) }) != nil {
			return originalRecoveryResult{}, errRestoreBlocked
		}
		return originalRecoveryResult{Status: "TERMINAL_ERASURE_SUCCESSOR_PIN_PUBLISHED", Checkpoint: &successor.Checkpoint,
			InventorySHA256: intent.InventorySHA256}, nil
	}
	proof, err := media.ReconcileTerminalPhotoRestore(ctx, pool, source.store, intent, inventory.Evidence,
		receiptSHA, checkSource)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	return originalRecoveryResult{Status: "TERMINAL_ERASURE_OWNER_RECONCILED_RESTORE_FENCED",
		InventorySHA256: intent.InventorySHA256, ProofSHA256: proof.SHA256()}, nil
}
