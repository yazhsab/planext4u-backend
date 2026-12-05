//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

type terminalErasureGuard struct {
	intent mediaerasurejournal.TerminalPhotoErasureIntent
	check  func(context.Context) error
}

func (g terminalErasureGuard) WithTerminalPhotoErasureAuthority(ctx context.Context,
	intent mediaerasurejournal.TerminalPhotoErasureIntent, apply func(context.Context, func(context.Context) error) error) error {
	if g.intent != intent {
		return errRestoreBlocked
	}
	return apply(ctx, g.check)
}

type terminalPhotoErasureReceipt struct {
	Format      string                                         `json:"format"`
	Intent      mediaerasurejournal.TerminalPhotoErasureIntent `json:"intent"`
	ProofSHA256 string                                         `json:"proof_sha256"`
}

const terminalPhotoErasureReceiptFormat = "P4U_TERMINAL_PHOTO_ERASURE_RECEIPT_V1"

func terminalPhotoReceiptPath(cfg restoreConfig, path string, inputs []string) bool {
	if !originalRecoveryOutputPath(cfg, path) {
		return false
	}
	parent := filepath.Dir(path)
	physical, err := filepath.EvalSymlinks(parent)
	if err != nil || physical != parent {
		return false
	}
	info, err := os.Stat(parent)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o022 != 0 {
		return false
	}
	info, err = os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) || err == nil && !privateFile(info, 16<<10) {
		return false
	}
	for _, input := range inputs {
		if path == input {
			return false
		}
		if info != nil {
			other, err := os.Lstat(input)
			if err != nil || os.SameFile(info, other) {
				return false
			}
		}
	}
	return true
}

func terminalPhotoDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func applyTerminalPhotoErasure(ctx context.Context, phase string, value func(string) string, source *photoPinnedSource,
	review *terminalPhotoReviewedInventory, evidence terminalPhotoEvidenceDocument, writerKey ed25519.PublicKey,
	checkAuthority func(context.Context) error, deps terminalPhotoDependencies, cfg media.S3PhotoBundleRecoveryConfig,
	role string) (originalRecoveryResult, error) {
	path := review.files.planFile
	body, file, err := readPhotoHistoryInventory(path)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	var plan terminalPhotoErasurePlan
	if json.Unmarshal(body, &plan) != nil {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	canonical, err := json.Marshal(plan)
	_, approvalIDOK := originalRecoveryUUID(plan.ApprovalID)
	currentPlan := review.plan()
	if err != nil || !bytes.Equal(canonical, body) || plan.Format != currentPlan.Format || plan.Scope != currentPlan.Scope ||
		plan.VersionInventorySHA256 != currentPlan.VersionInventorySHA256 || plan.Original != currentPlan.Original ||
		plan.Processed != currentPlan.Processed || !approvalIDOK ||
		!validSHA(plan.WriterFenceSHA256) || !validSHA(plan.ApprovalEnvelopeSHA256) {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	request := evidence.Request
	intent := mediaerasurejournal.TerminalPhotoErasureIntent{
		Pin: source.pin,
		Asset: mediaerasurejournal.Scope{TenantID: request.TenantID.String(), Country: source.pin.Scope.Country,
			SubjectID: evidence.Grant.OwnerID, AssetID: request.AssetID.String(), NamespaceID: request.NamespaceID.String()},
		EvidenceSHA256: plan.Scope.TerminalEvidenceSHA256, PlanSHA256: terminalPhotoDigest(body),
		InventorySHA256: plan.VersionInventorySHA256, VersionManifestSHA256: review.inventory.ManifestSHA256(),
		WriterTrustSHA256: terminalPhotoDigest(writerKey), ReviewerTrustSHA256: terminalPhotoDigest(review.key),
	}
	if !intent.Valid() {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	check := func(ctx context.Context) error {
		if err := checkAuthority(ctx); err != nil {
			return err
		}
		current, info, err := readPhotoHistoryInventory(path)
		if err != nil || !os.SameFile(file, info) || !file.ModTime().Equal(info.ModTime()) ||
			file.Mode() != info.Mode() || terminalPhotoDigest(current) != intent.PlanSHA256 {
			return errRestoreBlocked
		}
		return nil
	}
	if err := check(ctx); err != nil {
		return originalRecoveryResult{}, err
	}
	authorization := media.TerminalPhotoErasureAuthorization{
		Evidence: evidence, Inventory: review.inventory, Intent: intent, CheckExclusive: check,
	}
	if err := authorization.Validate(cfg); err != nil {
		return originalRecoveryResult{}, err
	}
	result := originalRecoveryResult{InventorySHA256: intent.InventorySHA256}
	if phase == "reserve-terminal-photo-erasure" {
		// A new reservation must use the approvals captured by planning.
		// Fresh signatures may renew only an already protected intent.
		if plan != currentPlan && source.store.CheckTerminalPhotoErasure(ctx, intent) != nil {
			return originalRecoveryResult{}, errRestoreBlocked
		}
		signer, err := loadRecoverySigner(value, source.config)
		if err != nil {
			return originalRecoveryResult{}, err
		}
		defer clear(signer)
		authority, err := mediaerasurejournal.NewProtectionAuthority(source.journal, source.store, source.config.maxFiles, signer)
		if err != nil {
			return originalRecoveryResult{}, err
		}
		if err := authority.ReserveTerminalPhotoErasure(ctx, intent, terminalErasureGuard{intent, check}); err != nil {
			return originalRecoveryResult{}, err
		}
		result.Status, result.ProofSHA256 = "TERMINAL_ERASURE_RESERVED", intent.PlanSHA256
		return result, nil
	}
	receiptPath := value("TERMINAL_ERASURE_RECEIPT_FILE")
	expectedProof := media.TerminalPhotoErasureProofSHA256(intent)
	receipt, err := json.Marshal(terminalPhotoErasureReceipt{
		Format: terminalPhotoErasureReceiptFormat, Intent: intent, ProofSHA256: expectedProof,
	})
	if err != nil {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	if phase == "verify-terminal-photo-erasure" {
		return verifyTerminalPhotoErasure(ctx, value, source, authorization, receiptPath, receipt, deps, cfg, role)
	}
	checkProtected := func(ctx context.Context) error {
		if err := check(ctx); err != nil {
			return err
		}
		return source.store.CheckPendingTerminalPhotoErasure(ctx, intent)
	}
	if err := checkProtected(ctx); err != nil {
		return originalRecoveryResult{}, err
	}
	if _, err := os.Lstat(receiptPath); err == nil {
		previous, _, err := readPhotoHistoryInventory(receiptPath)
		if err != nil || !bytes.Equal(previous, receipt) {
			return originalRecoveryResult{}, errRestoreBlocked
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	startup, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	base, err := deps.loadAWS(startup, cfg.Binding)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	proof, err := media.EraseTerminalPhotoVersions(ctx, base, cfg, role, source.store, authorization, deps.clock)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	if proof != expectedProof || writeRecoveryEvidenceBytes(originalRecoveryConfig{source: source.config, scopeFile: receiptPath},
		receipt, 16<<10, func() error { return checkProtected(ctx) }) != nil {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	result.Status, result.ProofSHA256 = "TERMINAL_VERSIONS_ERASED_RESTORE_FENCED", proof
	return result, nil
}
