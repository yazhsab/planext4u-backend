//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"os"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

func verifyTerminalPhotoErasure(ctx context.Context, value func(string) string, source *photoPinnedSource,
	authorization media.TerminalPhotoErasureAuthorization, receiptPath string, expectedReceipt []byte,
	deps terminalPhotoDependencies, cfg media.S3PhotoBundleRecoveryConfig, role string) (originalRecoveryResult, error) {
	body, receipt, err := readPhotoHistoryInventory(receiptPath)
	if err != nil || !bytes.Equal(body, expectedReceipt) {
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

	checkAuthority := func(ctx context.Context) error {
		if err := authorization.CheckExclusive(ctx); err != nil {
			return err
		}
		current, info, err := readPhotoHistoryInventory(receiptPath)
		if err != nil || !os.SameFile(receipt, info) || !receipt.ModTime().Equal(info.ModTime()) ||
			receipt.Mode() != info.Mode() || !bytes.Equal(current, body) {
			return errRestoreBlocked
		}
		currentSigner, err := loadRecoverySigner(value, source.config)
		defer clear(currentSigner)
		if err != nil || !bytes.Equal(currentSigner, signer) {
			return errRestoreBlocked
		}
		return ctx.Err()
	}
	intent := authorization.Intent
	checkProtected := func(ctx context.Context) error {
		if err := checkAuthority(ctx); err != nil {
			return err
		}
		return source.store.CheckTerminalPhotoErasure(ctx, intent)
	}
	if err := checkProtected(ctx); err != nil {
		return originalRecoveryResult{}, err
	}
	startup, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	reader, err := deps.openReader(startup, cfg, role)
	if err != nil || reader == nil {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	evidence := authorization.Evidence
	inventory, err := reader.Inspect(ctx, evidence.Request, evidence.Grant, checkProtected)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	for _, part := range []media.TerminalPhotoObjectInventory{inventory.Original, inventory.Processed} {
		if part.Versions == nil || len(part.Versions) != 0 || part.CurrentVersionID != "" || part.CurrentETag != "" {
			return originalRecoveryResult{}, errRestoreBlocked
		}
	}
	observedAt := deps.clock().UTC()
	if observedAt.Before(evidence.Request.CutoffAt) || checkProtected(ctx) != nil {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	proof, err := authority.SealTerminalPhotoErasureVerification(ctx, intent, terminalPhotoDigest(body),
		inventory.ManifestSHA256(), observedAt, terminalErasureGuard{intent, checkAuthority})
	if err != nil {
		return originalRecoveryResult{}, err
	}
	return originalRecoveryResult{Status: "TERMINAL_ERASURE_VERIFIED_RESTORE_FENCED",
		InventorySHA256: intent.InventorySHA256, ProofSHA256: proof.SHA256()}, nil
}
