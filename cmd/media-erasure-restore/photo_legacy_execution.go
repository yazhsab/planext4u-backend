//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
	"github.com/yazhsab/planext4u-backend/internal/mediawriterfence"
)

type legacyTerminalErasureFiles struct {
	archive, provenance, plan         string
	fence, writer, approval, reviewer string
	receipt                           string
}

func runLegacyTerminalErasureOperation(ctx context.Context, phase string, value func(string) string, output, diagnostic io.Writer,
	loadAWS func(context.Context, string) (aws.Config, error), clock func() time.Time) int {
	reserving, verifying := phase == "reserve-legacy-terminal-photo-erasure", phase == "verify-legacy-terminal-photo-erasure"
	flag := "LEGACY_TERMINAL_ERASURE_EXECUTION_ENABLED"
	if verifying {
		flag = "LEGACY_TERMINAL_ERASURE_VERIFICATION_ENABLED"
	}
	if value(flag) != "true" {
		fmt.Fprintln(diagnostic, "legacy terminal photo erasure phase is disabled")
		return 2
	}
	cfg, err := loadRestoreConfig(value, true)
	login := value("DATABASE_LOGIN_ROLE")
	files := legacyTerminalErasureFiles{
		archive: value("LEGACY_STORAGE_ARCHIVE_FILE"), provenance: value("LEGACY_PROVENANCE_INPUT_FILE"),
		plan: value("LEGACY_ERASURE_PLAN_FILE"), fence: value("LEGACY_PROVENANCE_FILE"),
		writer: value("LEGACY_PROVENANCE_PUBLIC_KEY_FILE"), approval: value("LEGACY_ERASURE_APPROVAL_FILE"),
		reviewer: value("LEGACY_ERASURE_APPROVAL_PUBLIC_KEY_FILE"), receipt: value("TERMINAL_ERASURE_RECEIPT_FILE"),
	}
	signer := value("RECOVERY_SIGNING_SEED_FILE")
	paths := []string{cfg.pinFile, cfg.journalKeyFile, cfg.verifierFile, cfg.databaseURLFile,
		files.plan, files.fence, files.writer, files.approval, files.reviewer}
	if signer != "" {
		paths = append(paths, signer)
	}
	if ctx == nil || err != nil || clock == nil || (!reserving && loadAWS == nil) ||
		(!reserving && !verifying && phase != "erase-legacy-terminal-photo") ||
		!photoSQLName.MatchString(login) || login == "planext4u_media_owner" ||
		(signer != "") != (reserving || verifying) || (files.receipt != "") == reserving ||
		value("BARRIER_SEAL_FILE") != "" || value("PROVIDER_BARRIER_SEAL_FILE") != "" ||
		checkPhotoInventoryFile(cfg, files.archive, paths) != nil ||
		checkPhotoInventoryFile(cfg, files.provenance, paths) != nil ||
		(!reserving && !terminalPhotoReceiptPath(cfg, files.receipt, append(paths, files.provenance, files.archive))) {
		fmt.Fprintln(diagnostic, "invalid legacy terminal photo erasure configuration")
		return 2
	}
	ctx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	result, err := executeLegacyTerminalErasureOperation(ctx, phase, value, cfg, login, files, loadAWS, clock)
	if err != nil {
		fmt.Fprintln(diagnostic, "legacy terminal photo erasure phase blocked")
		return 1
	}
	if json.NewEncoder(output).Encode(result) != nil {
		return 1
	}
	return 3
}

func executeLegacyTerminalErasureOperation(ctx context.Context, phase string, value func(string) string, cfg restoreConfig,
	login string, files legacyTerminalErasureFiles, loadAWS func(context.Context, string) (aws.Config, error), clock func() time.Time) (originalRecoveryResult, error) {
	source, err := openPhotoPinnedSource(ctx, cfg)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	defer source.close()
	var provenance legacyTerminalPhotoProvenance
	provenanceInput, err := readTerminalRestoreInput(files.provenance, &provenance)
	if err != nil || provenance.Format != "P4U_LEGACY_TERMINAL_PHOTO_PROVENANCE_V1" {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	var plan media.LegacyTerminalPhotoErasurePlan
	planInput, err := readTerminalRestoreInput(files.plan, &plan)
	if err != nil || provenance.Scope != plan.Scope || provenance.Fence.Attestation.Scope != plan.Scope {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	body, info, err := readPhotoHistoryInventory(files.archive)
	if err != nil || len(body) == 0 || terminalPhotoDigest(body) != plan.Scope.ArchiveSHA256 {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	archive := terminalRestoreInput{files.archive, body, info}
	// Archived evidence and canonical provenance may both be large. Check
	// their file identities without imposing a plan-sized limit on either.
	if os.SameFile(archive.file, provenanceInput.file) {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	writer, err := readIndependentRecoveryFenceKey(source.pinnedSource, files.writer, nil)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	reviewer, err := readIndependentRecoveryFenceKey(source.pinnedSource, files.reviewer, nil)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	request := provenance.Evidence.Request
	intent := mediaerasurejournal.TerminalPhotoErasureIntent{
		Pin: source.pin,
		Asset: mediaerasurejournal.Scope{TenantID: request.TenantID.String(), Country: source.pin.Scope.Country,
			SubjectID: provenance.Evidence.OwnerID, AssetID: request.AssetID.String(), NamespaceID: request.NamespaceID.String()},
		EvidenceSHA256: plan.Scope.OwnerEvidenceSHA256, PlanSHA256: terminalPhotoDigest(planInput.body),
		InventorySHA256: terminalPhotoDigest(provenanceInput.body), VersionManifestSHA256: provenance.Inventory.ManifestSHA256(),
		WriterTrustSHA256: terminalPhotoDigest(writer), ReviewerTrustSHA256: terminalPhotoDigest(reviewer),
	}
	until, _ := ctx.Deadline()
	review, err := mediawriterfence.OpenLegacyTerminalPhotoErasureReview(ctx, files.approval, reviewer, files.fence, writer,
		plan.Scope, intent.PlanSHA256, until, clock)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	pool, err := openPhotoRestoreDatabase(ctx, cfg, login)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	defer pool.Close()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return originalRecoveryResult{}, err
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer stop()
		_ = tx.Rollback(cleanup)
	}()
	if _, err := tx.Exec(ctx, `SET LOCAL search_path=pg_catalog; SET LOCAL lock_timeout='3s'; SET LOCAL statement_timeout='10s'`); err != nil {
		return originalRecoveryResult{}, err
	}
	reserving := phase == "reserve-legacy-terminal-photo-erasure"
	verifying := phase == "verify-legacy-terminal-photo-erasure"
	check := func(ctx context.Context) error {
		if source.check(ctx) != nil || planInput.check() != nil || provenanceInput.check() != nil || archive.check() != nil {
			return errRestoreBlocked
		}
		if current, err := readIndependentRecoveryFenceKey(source.pinnedSource, files.writer, nil); err != nil || !bytes.Equal(current, writer) {
			return errRestoreBlocked
		}
		if current, err := readIndependentRecoveryFenceKey(source.pinnedSource, files.reviewer, nil); err != nil || !bytes.Equal(current, reviewer) {
			return errRestoreBlocked
		}
		if err := review.Check(ctx, plan.Scope, intent.PlanSHA256, intent.WriterTrustSHA256, intent.ReviewerTrustSHA256); err != nil {
			return err
		}
		current, err := media.LockLegacyTerminalPhotoEvidence(ctx, tx, request)
		if err != nil || !current.MatchesArchive(provenance.Evidence) {
			return errRestoreBlocked
		}
		var reconciled bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM media.legacy_terminal_photo_restore_reconciliations WHERE asset_id=$1)`,
			request.AssetID).Scan(&reconciled); err != nil || (reconciled && !verifying) {
			return errRestoreBlocked
		}
		return ctx.Err()
	}
	auth := media.LegacyTerminalPhotoErasureAuthorization{
		LegacyTerminalPhotoErasureEvidence: media.LegacyTerminalPhotoErasureEvidence{
			Binding: provenance.Binding, Evidence: provenance.Evidence, Inventory: provenance.Inventory, Plan: plan,
		},
		Intent: intent, Review: review, CheckExclusive: check,
	}
	if err := auth.Validate(); err != nil {
		return originalRecoveryResult{}, err
	}
	if err := check(ctx); err != nil {
		return originalRecoveryResult{}, err
	}
	if reserving && source.store.CheckPendingTerminalPhotoErasure(ctx, intent) != nil {
		// Only an existing reservation may renew its live fence while
		// retaining an older, privately approved inventory.
		originalFence, err := json.Marshal(provenance.Fence)
		if err != nil || terminalPhotoDigest(originalFence) != review.WriterFenceSHA256() {
			return originalRecoveryResult{}, errRestoreBlocked
		}
		if _, err := source.plan(ctx); err != nil {
			return originalRecoveryResult{}, errRestoreBlocked
		}
	}

	if reserving || verifying {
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
			if err := check(ctx); err != nil {
				return err
			}
			current, err := loadRecoverySigner(value, source.config)
			defer clear(current)
			if err != nil || !bytes.Equal(current, signer) {
				return errRestoreBlocked
			}
			return nil
		}
		if reserving {
			if err := authority.ReserveTerminalPhotoErasure(ctx, intent, terminalErasureGuard{intent, checkAuthority}); err != nil {
				return originalRecoveryResult{}, err
			}
			return originalRecoveryResult{Status: "LEGACY_TERMINAL_ERASURE_RESERVED", InventorySHA256: intent.InventorySHA256,
				ProofSHA256: intent.PlanSHA256}, nil
		}
		return verifyLegacyTerminalErasure(ctx, source, authority, auth, files.receipt, checkAuthority, loadAWS, clock)
	}
	return eraseLegacyTerminalPhoto(ctx, source, auth, files.receipt, loadAWS, clock)
}

func legacyErasureReceipt(intent mediaerasurejournal.TerminalPhotoErasureIntent) terminalPhotoErasureReceipt {
	return terminalPhotoErasureReceipt{
		Format: legacyTerminalPhotoReceiptFormat, Intent: intent, ProofSHA256: media.TerminalPhotoErasureProofSHA256(intent),
	}
}

func eraseLegacyTerminalPhoto(ctx context.Context, source *photoPinnedSource, auth media.LegacyTerminalPhotoErasureAuthorization,
	path string, loadAWS func(context.Context, string) (aws.Config, error), clock func() time.Time) (originalRecoveryResult, error) {
	intent := auth.Intent
	checkProtected := func(ctx context.Context) error {
		if err := auth.CheckExclusive(ctx); err != nil {
			return err
		}
		return source.store.CheckPendingTerminalPhotoErasure(ctx, intent)
	}
	if err := checkProtected(ctx); err != nil {
		return originalRecoveryResult{}, err
	}
	receipt := legacyErasureReceipt(intent)
	if _, err := os.Lstat(path); err == nil {
		var previous terminalPhotoErasureReceipt
		if _, err := readTerminalRestoreInput(path, &previous); err != nil || previous != receipt {
			return originalRecoveryResult{}, errRestoreBlocked
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	base, err := loadLegacyTerminalErasureAWS(ctx, auth.Binding.Region, loadAWS)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	proof, err := media.EraseLegacyTerminalPhotoVersions(ctx, base, source.store, auth, clock)
	if err != nil || proof != receipt.ProofSHA256 ||
		writeRecoveryEvidenceBytes(originalRecoveryConfig{source: source.config, scopeFile: path}, encoded, 16<<10,
			func() error { return checkProtected(ctx) }) != nil {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	return originalRecoveryResult{Status: "LEGACY_TERMINAL_VERSIONS_ERASED_RESTORE_FENCED",
		InventorySHA256: intent.InventorySHA256, ProofSHA256: proof}, nil
}

func verifyLegacyTerminalErasure(ctx context.Context, source *photoPinnedSource, authority *mediaerasurejournal.ProtectionAuthority,
	auth media.LegacyTerminalPhotoErasureAuthorization, path string, checkAuthority func(context.Context) error,
	loadAWS func(context.Context, string) (aws.Config, error), clock func() time.Time) (originalRecoveryResult, error) {
	intent := auth.Intent
	var receipt terminalPhotoErasureReceipt
	input, err := readTerminalRestoreInput(path, &receipt)
	if err != nil || receipt != legacyErasureReceipt(intent) {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	check := func(ctx context.Context) error {
		if err := input.check(); err != nil {
			return err
		}
		return checkAuthority(ctx)
	}
	checkProtected := func(ctx context.Context) error {
		if err := check(ctx); err != nil {
			return err
		}
		return source.store.CheckTerminalPhotoErasure(ctx, intent)
	}
	if err := checkProtected(ctx); err != nil {
		return originalRecoveryResult{}, err
	}
	base, err := loadLegacyTerminalErasureAWS(ctx, auth.Binding.Region, loadAWS)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	inventory, err := media.InspectLegacyTerminalPhoto(ctx, base, auth.Binding, auth.Evidence, checkProtected)
	now := clock().UTC()
	if err != nil || inventory.Versions == nil || len(inventory.Versions) != 0 ||
		inventory.BucketVersioning != auth.Inventory.BucketVersioning || inventory.MFADelete != auth.Inventory.MFADelete ||
		now.Before(auth.Evidence.Request.CutoffAt) {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	proof, err := authority.SealTerminalPhotoErasureVerification(ctx, intent, terminalPhotoDigest(input.body),
		inventory.ManifestSHA256(), now, terminalErasureGuard{intent, check})
	if err != nil {
		return originalRecoveryResult{}, err
	}
	return originalRecoveryResult{Status: "LEGACY_TERMINAL_ERASURE_VERIFIED_RESTORE_FENCED",
		InventorySHA256: intent.InventorySHA256, ProofSHA256: proof.SHA256()}, nil
}

func loadLegacyTerminalErasureAWS(ctx context.Context, region string, loadAWS func(context.Context, string) (aws.Config, error)) (aws.Config, error) {
	startup, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	return loadAWS(startup, region)
}
