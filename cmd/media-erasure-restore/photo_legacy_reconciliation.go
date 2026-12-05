//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"

	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

const legacyTerminalPhotoReceiptFormat = "P4U_LEGACY_TERMINAL_PHOTO_ERASURE_RECEIPT_V1"

func reconcileLegacyTerminalPhoto(ctx context.Context, cfg restoreConfig, phase, login, receiptPath, provenancePath, planPath,
	successorID, pinOutput string, signer ed25519.PrivateKey, value func(string) string) (originalRecoveryResult, error) {
	source, err := openPhotoPinnedSource(ctx, cfg)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	defer source.close()

	var receipt terminalPhotoErasureReceipt
	receiptInput, err := readTerminalRestoreInput(receiptPath, &receipt)
	intent := receipt.Intent
	replaying := phase == "replay-legacy-terminal-photo-erasure"
	if err != nil || receipt.Format != legacyTerminalPhotoReceiptFormat || !intent.Valid() ||
		(!replaying && intent.Pin != source.pin) || receipt.ProofSHA256 != media.TerminalPhotoErasureProofSHA256(intent) {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	var provenance legacyTerminalPhotoProvenance
	provenanceInput, err := readTerminalRestoreInput(provenancePath, &provenance)
	if err != nil || provenance.Format != "P4U_LEGACY_TERMINAL_PHOTO_PROVENANCE_V1" ||
		terminalPhotoDigest(provenanceInput.body) != intent.InventorySHA256 {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	var plan media.LegacyTerminalPhotoErasurePlan
	planInput, err := readTerminalRestoreInput(planPath, &plan)
	if err != nil || terminalPhotoDigest(planInput.body) != intent.PlanSHA256 || provenance.Scope != plan.Scope {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	check := func(ctx context.Context) error {
		if source.check(ctx) != nil || receiptInput.check() != nil || provenanceInput.check() != nil || planInput.check() != nil {
			return errRestoreBlocked
		}
		if signer != nil {
			current, err := loadRecoverySigner(value, cfg)
			defer clear(current)
			if err != nil || !bytes.Equal(current, signer) {
				return errRestoreBlocked
			}
		}
		return ctx.Err()
	}
	if err := check(ctx); err != nil {
		return originalRecoveryResult{}, err
	}
	pool, err := openPhotoRestoreDatabase(ctx, cfg, login)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	defer pool.Close()
	evidence := media.LegacyTerminalPhotoErasureEvidence{
		Binding: provenance.Binding, Evidence: provenance.Evidence, Inventory: provenance.Inventory, Plan: plan,
	}
	receiptSHA := terminalPhotoDigest(receiptInput.body)
	result := originalRecoveryResult{InventorySHA256: intent.InventorySHA256}
	switch {
	case replaying:
		if _, err := source.plan(ctx); err != nil {
			return originalRecoveryResult{}, err
		}
		proof, err := media.ReplayAdoptedLegacyTerminalPhotoRestore(ctx, pool, source.store, source.pin, intent, evidence, receiptSHA, check)
		if err != nil {
			return originalRecoveryResult{}, err
		}
		result.Status, result.ProofSHA256, result.Checkpoint = "LEGACY_TERMINAL_ERASURE_REPLAYED_OWNER_RELEASE_REQUIRED", proof.SHA256(), &source.pin.Checkpoint
	case signer != nil:
		authority, err := mediaerasurejournal.NewProtectionAuthority(source.journal, source.store, cfg.maxFiles, signer)
		if err != nil {
			return originalRecoveryResult{}, err
		}
		successor, err := media.AdoptLegacyTerminalPhotoRestore(ctx, pool, authority, intent, evidence, receiptSHA, successorID, check)
		if err != nil {
			return originalRecoveryResult{}, err
		}
		body, err := json.Marshal(successor)
		if err != nil || writeRecoveryEvidenceBytes(originalRecoveryConfig{source: cfg, scopeFile: pinOutput}, body, 2048,
			func() error { return check(ctx) }) != nil {
			return originalRecoveryResult{}, errRestoreBlocked
		}
		result.Status, result.Checkpoint = "LEGACY_TERMINAL_ERASURE_SUCCESSOR_PIN_PUBLISHED", &successor.Checkpoint
	default:
		proof, err := media.ReconcileLegacyTerminalPhotoRestore(ctx, pool, source.store, intent, evidence, receiptSHA, check)
		if err != nil {
			return originalRecoveryResult{}, err
		}
		result.Status, result.ProofSHA256 = "LEGACY_TERMINAL_ERASURE_OWNER_RECONCILED_RESTORE_FENCED", proof.SHA256()
	}
	return result, nil
}
