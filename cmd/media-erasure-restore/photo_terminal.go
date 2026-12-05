//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediawriterfence"
)

type terminalPhotoReader interface {
	Inspect(context.Context, media.TerminalPhotoEvidenceRequest, media.TerminalPhotoEvidence, func(context.Context) error) (media.TerminalPhotoInventory, error)
}

type terminalPhotoReaderOpener func(context.Context, media.S3PhotoBundleRecoveryConfig, string) (terminalPhotoReader, error)

type terminalPhotoDependencies struct {
	openReader terminalPhotoReaderOpener
	loadAWS    func(context.Context, media.DeliveryPhotoStorageBinding) (aws.Config, error)
	clock      func() time.Time
}

func openTerminalPhotoReader(ctx context.Context, cfg media.S3PhotoBundleRecoveryConfig, role string) (terminalPhotoReader, error) {
	base, err := loadApprovedPhotoAWS(ctx, cfg.Binding)
	if err != nil {
		return nil, err
	}
	return media.NewS3TerminalPhotoInventoryReader(ctx, base, cfg, role, time.Now)
}

type terminalPhotoEvidenceDocument = media.TerminalPhotoEvidenceDocument

const terminalReferenceInventoryFormat = "P4U_TERMINAL_PHOTO_INVENTORY_V2"

type terminalPhotoInventoryDocument struct {
	Format    string                              `json:"format"`
	Scope     mediawriterfence.TerminalPhotoScope `json:"scope"`
	Evidence  terminalPhotoEvidenceDocument       `json:"evidence"`
	Inventory media.TerminalPhotoInventory        `json:"inventory"`
}

func runTerminalPhotoOperation(ctx context.Context, phase string, value func(string) string, output, diagnostic io.Writer, deps terminalPhotoDependencies) int {
	if value("TERMINAL_INSPECTION_ENABLED") != "true" {
		fmt.Fprintln(diagnostic, "terminal photo inspection is disabled")
		return 2
	}
	describe, planning := phase == "describe-terminal-photo", phase == "plan-terminal-photo-erasure"
	reserving, erasing := phase == "reserve-terminal-photo-erasure", phase == "erase-terminal-photo"
	verifying := phase == "verify-terminal-photo-erasure"
	protected := reserving || erasing || verifying
	if planning && value("TERMINAL_ERASURE_PLAN_ENABLED") != "true" {
		fmt.Fprintln(diagnostic, "terminal photo erasure planning is disabled")
		return 2
	}
	if (reserving || erasing) && value("TERMINAL_ERASURE_EXECUTION_ENABLED") != "true" {
		fmt.Fprintln(diagnostic, "terminal photo erasure execution is disabled")
		return 2
	}
	if verifying && value("TERMINAL_ERASURE_VERIFICATION_ENABLED") != "true" {
		fmt.Fprintln(diagnostic, "terminal photo erasure verification is disabled")
		return 2
	}
	cfg, err := loadRestoreConfig(value, true)
	login, path := value("DATABASE_LOGIN_ROLE"), value("PROVIDER_VERSION_INVENTORY_FILE")
	if describe {
		path = value("PROVIDER_FENCE_SCOPE_FILE")
	}
	fence, fenceKey := value("PROVIDER_FENCE_FILE"), value("PROVIDER_FENCE_PUBLIC_KEY_FILE")
	inputs := []string{cfg.pinFile, cfg.journalKeyFile, cfg.verifierFile, cfg.databaseURLFile}
	if !describe {
		inputs = append(inputs, fence, fenceKey)
	}
	request, requestOK := parseTerminalPhotoRequest(value)
	referenceFlag := value("TERMINAL_REFERENCE_PROOF_ENABLED")
	signer, receipt := value("RECOVERY_SIGNING_SEED_FILE"), value("TERMINAL_ERASURE_RECEIPT_FILE")
	needsSigner, needsReceipt := reserving || verifying, erasing || verifying
	if ctx == nil || (!describe && !planning && !protected && phase != "inspect-terminal-photo") || err != nil || !photoSQLName.MatchString(login) ||
		login == "planext4u_media_owner" || !requestOK ||
		!originalRecoveryOutputPath(cfg, path) || checkOriginalRecoveryFiles(cfg, inputs) != nil ||
		(referenceFlag != "" && referenceFlag != "false" && referenceFlag != "true") ||
		(needsSigner != (signer != "")) || (needsReceipt != (receipt != "")) || value("BARRIER_SEAL_FILE") != "" ||
		deps.clock == nil || (erasing && deps.loadAWS == nil) ||
		(!describe && !reserving && !erasing && deps.openReader == nil) || (describe && (fence != "" || fenceKey != "")) {
		fmt.Fprintln(diagnostic, "invalid terminal photo inspection configuration")
		return 2
	}
	for _, input := range inputs {
		if path == input {
			fmt.Fprintln(diagnostic, "terminal photo evidence requires a separate output path")
			return 2
		}
	}
	var planFiles *terminalPhotoErasureFiles
	if planning || protected {
		files := terminalPhotoErasureFiles{
			inventory: path,
			approval:  value("TERMINAL_ERASURE_APPROVAL_FILE"),
			publicKey: value("TERMINAL_ERASURE_APPROVAL_PUBLIC_KEY_FILE"),
			planFile:  value("TERMINAL_ERASURE_PLAN_FILE"),
		}
		if referenceFlag != "true" || files.validate(cfg, inputs) != nil {
			fmt.Fprintln(diagnostic, "invalid terminal photo erasure plan configuration")
			return 2
		}
		planFiles = &files
		if protected {
			if needsSigner {
				inputs = append(inputs, signer)
			}
			// Recheck file identities across every trust input, including
			// the completed plan and the signing seed in its separate role.
			inputs = append(inputs, files.approval, files.publicKey, files.planFile)
			if checkPhotoInventoryFile(cfg, files.inventory, inputs) != nil ||
				needsReceipt && !terminalPhotoReceiptPath(cfg, receipt, append(inputs, files.inventory)) {
				fmt.Fprintln(diagnostic, "invalid terminal photo erasure execution configuration")
				return 2
			}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	result, err := executeTerminalPhotoOperation(ctx, phase, value, cfg, login, path, fence, fenceKey, planFiles, deps, request)
	if err != nil {
		fmt.Fprintln(diagnostic, "terminal photo operation blocked")
		return 1
	}
	if json.NewEncoder(output).Encode(result) != nil {
		return 1
	}
	return 3
}

func parseTerminalPhotoRequest(value func(string) string) (media.TerminalPhotoEvidenceRequest, bool) {
	asset, assetOK := originalRecoveryUUID(value("TERMINAL_ASSET_ID"))
	evidence, evidenceOK := originalRecoveryUUID(value("TERMINAL_POLICY_EVIDENCE_ID"))
	catalog, rawRevision, rawDrain, rawCutoff := value("TERMINAL_CATALOG_SHA256"), value("TERMINAL_POLICY_REVISION"), value("TERMINAL_DRAIN_SECONDS"), value("TERMINAL_CUTOFF_AT")
	revision, revErr := strconv.ParseInt(rawRevision, 10, 64)
	drain, drainErr := strconv.Atoi(rawDrain)
	cutoff, cutoffErr := time.Parse(time.RFC3339Nano, rawCutoff)
	if !assetOK || !evidenceOK || !validSHA(catalog) || revErr != nil || revision <= 0 ||
		strconv.FormatInt(revision, 10) != rawRevision || drainErr != nil || drain < 1 || drain > 86400 ||
		strconv.Itoa(drain) != rawDrain || cutoffErr != nil || cutoff.IsZero() || cutoff.UTC().Format(time.RFC3339Nano) != rawCutoff {
		return media.TerminalPhotoEvidenceRequest{}, false
	}
	return media.TerminalPhotoEvidenceRequest{AssetID: asset, PolicyEvidenceID: evidence, CatalogSHA256: catalog,
		PolicyRevision: revision, CutoffAt: cutoff.UTC(), DrainSeconds: drain}, true
}

func executeTerminalPhotoOperation(ctx context.Context, phase string, value func(string) string, cfg restoreConfig, login, path, fence, fenceKey string,
	planFiles *terminalPhotoErasureFiles, deps terminalPhotoDependencies, request media.TerminalPhotoEvidenceRequest) (originalRecoveryResult, error) {
	describe := phase == "describe-terminal-photo"
	protected := phase == "reserve-terminal-photo-erasure" || phase == "erase-terminal-photo" || phase == "verify-terminal-photo-erasure"
	source, err := openPhotoPinnedSource(ctx, cfg)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	defer source.close()
	if !protected {
		if _, err := source.plan(ctx); err != nil {
			return originalRecoveryResult{}, err
		}
	}
	binding, role, err := photoRestoreProviderBinding(value, source.pin)
	if err != nil || value("RECOVERY_WRITERS_FENCED") != "true" {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	providerCfg := media.S3PhotoBundleRecoveryConfig{Binding: binding, RecoveryRoleARN: value("RECOVERY_ROLE_ARN"), RecoveryWritersFenced: true}
	policy, err := media.PhotoBundleRecoveryPolicyFingerprint(providerCfg)
	if err != nil || role == providerCfg.RecoveryRoleARN {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	request.TenantID, request.NamespaceID, request.DescriptorSHA256 = binding.TenantID, binding.GenerationID, source.pin.Scope.NamespaceSHA256
	pool, err := openPhotoRestoreDatabase(ctx, cfg, login)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	defer pool.Close()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return originalRecoveryResult{}, err
	}
	defer tx.Rollback(ctx)
	loadGrant := media.LockTerminalPhotoEvidence
	referenceProof, format := "", "P4U_TERMINAL_PHOTO_INVENTORY_V1"
	if value("TERMINAL_REFERENCE_PROOF_ENABLED") == "true" {
		loadGrant = media.LockUnreferencedTerminalPhotoEvidence
		referenceProof, format = media.TerminalPhotoReferenceProofVersion, terminalReferenceInventoryFormat
	}
	loadDocument := func(ctx context.Context) (terminalPhotoEvidenceDocument, error) {
		grant, err := loadGrant(ctx, tx, request)
		return terminalPhotoEvidenceDocument{Request: request, Grant: grant, ReferenceProof: referenceProof}, err
	}
	document, err := loadDocument(ctx)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	evidence := document.Grant
	body, err := json.Marshal(document)
	original, processed, keyErr := evidence.ObjectKeys(request)
	if err != nil || keyErr != nil {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	scope := mediawriterfence.TerminalPhotoScope{
		TenantID: binding.TenantID.String(), Country: binding.Country, NamespaceID: binding.GenerationID.String(),
		RestoreID: source.pin.RestoreID, CheckpointSHA256: source.pin.Checkpoint.SHA256, ProviderBindingSHA256: request.DescriptorSHA256,
		BucketPolicySHA256: policy, TerminalEvidenceSHA256: terminalPhotoDigest(body), OriginalObjectKeySHA256: terminalPhotoDigest([]byte(original)),
		ProcessedObjectKeySHA256: terminalPhotoDigest([]byte(processed)), UploadRoleARN: binding.UploadRoleARN, ProcessorRoleARN: binding.ProcessorRoleARN,
		ErasureRoleARN: binding.ErasureRoleARN, RecoveryRoleARN: providerCfg.RecoveryRoleARN, DrainSeconds: request.DrainSeconds,
	}
	if !scope.Valid() {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	checkOwner := func(ctx context.Context) error {
		if err := source.check(ctx); err != nil {
			return err
		}
		if !protected {
			if _, err := source.store.PinnedLatest(ctx, source.pin); err != nil {
				return errRestoreBlocked
			}
		}
		current, err := loadDocument(ctx)
		if err != nil {
			return err
		}
		observed, err := json.Marshal(current)
		if err != nil || !bytes.Equal(observed, body) {
			return errRestoreBlocked
		}
		return ctx.Err()
	}
	if describe {
		signedScope, err := json.Marshal(scope)
		if err != nil || writeRecoveryFenceScopeBytes(originalRecoveryConfig{source: cfg, scopeFile: path}, signedScope, func() error { return checkOwner(ctx) }) != nil {
			return originalRecoveryResult{}, errRestoreBlocked
		}
		return originalRecoveryResult{Status: "TERMINAL_SCOPE_WRITTEN"}, nil
	}
	key, err := readIndependentRecoveryFenceKey(source.pinnedSource, fenceKey, nil)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	until, _ := ctx.Deadline()
	verifier, err := mediawriterfence.OpenTerminalPhoto(ctx, fence, key, scope, evidence.ClosedAt, evidence.GrantExpiresAt, until, deps.clock)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	check := func(ctx context.Context) error {
		if err := checkOwner(ctx); err != nil {
			return err
		}
		current, err := readIndependentRecoveryFenceKey(source.pinnedSource, fenceKey, nil)
		if err != nil || !bytes.Equal(current, key) {
			return errRestoreBlocked
		}
		return verifier.Check(ctx)
	}
	if err := check(ctx); err != nil {
		return originalRecoveryResult{}, err
	}
	var reviewed *terminalPhotoReviewedInventory
	if planFiles != nil {
		reviewed, err = openTerminalPhotoReviewedInventory(ctx, source, *planFiles, scope, document, verifier)
		if err != nil {
			return originalRecoveryResult{}, err
		}
		checkFence := check
		check = func(ctx context.Context) error {
			if err := checkFence(ctx); err != nil {
				return err
			}
			return reviewed.check(ctx, source)
		}
		if err := check(ctx); err != nil {
			return originalRecoveryResult{}, err
		}
	}
	if protected {
		return applyTerminalPhotoErasure(ctx, phase, value, source, reviewed, document, key, check, deps, providerCfg, role)
	}
	reader, err := deps.openReader(ctx, providerCfg, role)
	if err != nil || reader == nil {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	inventory, err := reader.Inspect(ctx, request, evidence, check)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	output, err := json.Marshal(terminalPhotoInventoryDocument{format, scope, document, inventory})
	if reviewed != nil {
		if err != nil || !bytes.Equal(output, reviewed.body) {
			return originalRecoveryResult{}, errRestoreBlocked
		}
		return reviewed.writePlan(ctx, cfg, check)
	}
	if err != nil || writeRecoveryEvidenceBytes(originalRecoveryConfig{source: cfg, scopeFile: path}, output, maxPhotoHistoryInventoryBytes, func() error { return check(ctx) }) != nil {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	return originalRecoveryResult{Status: "TERMINAL_INVENTORY_WRITTEN", InventorySHA256: terminalPhotoDigest(output)}, nil
}
