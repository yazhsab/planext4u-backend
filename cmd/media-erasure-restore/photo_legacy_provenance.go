//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediawriterfence"
)

type legacyTerminalPhotoFiles struct {
	binding, archive, fence, publicKey, output string
	provenance, recoveryRole                   string
}

type legacyTerminalPhotoReview struct {
	Format   string                                    `json:"format"`
	Scope    mediawriterfence.LegacyTerminalPhotoScope `json:"scope"`
	Evidence media.LegacyTerminalPhotoEvidence         `json:"evidence"`
}

type legacyTerminalPhotoProvenance struct {
	Format    string                                       `json:"format"`
	Scope     mediawriterfence.LegacyTerminalPhotoScope    `json:"scope"`
	Binding   media.LegacyPhotoStorageBinding              `json:"binding"`
	Evidence  media.LegacyTerminalPhotoEvidence            `json:"evidence"`
	Fence     mediawriterfence.LegacyTerminalPhotoEnvelope `json:"fence"`
	Inventory media.LegacyPhotoInventory                   `json:"inventory"`
}

func runLegacyTerminalPhoto(ctx context.Context, phase string, value func(string) string, output, diagnostic io.Writer,
	loadAWS func(context.Context, string) (aws.Config, error), clock func() time.Time) int {
	if value("LEGACY_PHOTO_PROVENANCE_ENABLED") != "true" {
		fmt.Fprintln(diagnostic, "legacy terminal photo provenance is disabled")
		return 2
	}
	describe := phase == "describe-legacy-terminal-photo"
	planning := phase == "plan-legacy-terminal-photo-erasure"
	if planning && value("LEGACY_PHOTO_ERASURE_PLANNING_ENABLED") != "true" {
		fmt.Fprintln(diagnostic, "legacy terminal photo erasure planning is disabled")
		return 2
	}
	cfg, err := loadRestoreConfig(value, true)
	request, valid := parseTerminalPhotoRequest(value)
	login := value("DATABASE_LOGIN_ROLE")
	files := legacyTerminalPhotoFiles{
		binding: value("LEGACY_STORAGE_BINDING_FILE"), archive: value("LEGACY_STORAGE_ARCHIVE_FILE"),
		fence: value("LEGACY_PROVENANCE_FILE"), publicKey: value("LEGACY_PROVENANCE_PUBLIC_KEY_FILE"),
		output:       value("LEGACY_PROVENANCE_OUTPUT_FILE"),
		provenance:   value("LEGACY_PROVENANCE_INPUT_FILE"),
		recoveryRole: value("LEGACY_ERASURE_ROLE_ARN"),
	}
	inputs := []string{cfg.pinFile, cfg.journalKeyFile, cfg.verifierFile, cfg.databaseURLFile, files.binding}
	if !describe {
		inputs = append(inputs, files.fence, files.publicKey)
	}
	planInputsValid := files.provenance == "" && files.recoveryRole == ""
	if planning {
		planInputsValid = files.recoveryRole != "" && checkPhotoInventoryFile(cfg, files.provenance, append(inputs, files.archive)) == nil
		inputs = append(inputs, files.provenance)
	}
	if ctx == nil || err != nil || !valid || !photoSQLName.MatchString(login) || login == "planext4u_media_owner" ||
		(!describe && (phase != "inspect-legacy-terminal-photo" && !planning || loadAWS == nil || clock == nil)) ||
		!planInputsValid ||
		(describe && (files.fence != "" || files.publicKey != "")) ||
		!originalRecoveryOutputPath(cfg, files.output) ||
		checkOriginalRecoveryFiles(cfg, inputs) != nil || checkPhotoInventoryFile(cfg, files.archive, inputs) != nil ||
		value("BARRIER_SEAL_FILE") != "" || value("RECOVERY_SIGNING_SEED_FILE") != "" {
		fmt.Fprintln(diagnostic, "invalid legacy terminal photo provenance configuration")
		return 2
	}
	for _, input := range append(inputs, files.archive) {
		if files.output == input {
			fmt.Fprintln(diagnostic, "legacy terminal photo provenance requires a separate output path")
			return 2
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	result, err := readLegacyTerminalPhotoProvenance(ctx, cfg, login, files, describe, request, loadAWS, clock)
	if err != nil {
		fmt.Fprintln(diagnostic, "legacy terminal photo provenance blocked")
		return 1
	}
	if json.NewEncoder(output).Encode(result) != nil {
		return 1
	}
	return 3
}

func readLegacyTerminalPhotoProvenance(ctx context.Context, cfg restoreConfig, login string, files legacyTerminalPhotoFiles,
	describe bool, request media.TerminalPhotoEvidenceRequest, loadAWS func(context.Context, string) (aws.Config, error),
	clock func() time.Time) (originalRecoveryResult, error) {
	source, err := openPhotoPinnedSource(ctx, cfg)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	defer source.close()
	if _, err := source.plan(ctx); err != nil {
		return originalRecoveryResult{}, err
	}
	var binding media.LegacyPhotoStorageBinding
	bindingInput, err := readTerminalRestoreInput(files.binding, &binding)
	fingerprint, fpErr := binding.Fingerprint()
	if err != nil || fpErr != nil || fingerprint != source.pin.Scope.NamespaceSHA256 ||
		binding.TenantID.String() != source.pin.Scope.TenantID || binding.GenerationID.String() != source.pin.Scope.NamespaceID {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	archive, archiveInfo, err := readPhotoHistoryInventory(files.archive)
	if err != nil || len(archive) == 0 {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	archiveInput := terminalRestoreInput{files.archive, archive, archiveInfo}
	request.TenantID, request.NamespaceID, request.DescriptorSHA256 = binding.TenantID, binding.GenerationID, fingerprint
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
	evidence, err := media.LockLegacyTerminalPhotoEvidence(ctx, tx, request)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	root, processed, keyErr := evidence.ObjectKeys()
	if keyErr != nil {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	scope := mediawriterfence.LegacyTerminalPhotoScope{
		TenantID: binding.TenantID.String(), Country: binding.Country, NamespaceID: binding.GenerationID.String(),
		RestoreID: source.pin.RestoreID, CheckpointSHA256: source.pin.Checkpoint.SHA256, StorageBindingSHA256: fingerprint,
		ArchiveSHA256: terminalPhotoDigest(archive), OwnerEvidenceSHA256: terminalPhotoJSONEvidenceSHA(evidence),
		RootKeySHA256: terminalPhotoDigest([]byte(root)), GrantCreatedAt: evidence.GrantCreatedAt, RetainedAt: evidence.RetainedAt(),
		CutoffAt: request.CutoffAt, DrainSeconds: request.DrainSeconds,
	}
	if processed != "" {
		scope.ProcessedKeySHA256 = terminalPhotoDigest([]byte(processed))
	}
	if !scope.Valid() {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	checkOwner := func(ctx context.Context) error {
		if source.check(ctx) != nil || bindingInput.check() != nil || archiveInput.check() != nil {
			return errRestoreBlocked
		}
		if _, err := source.store.PinnedLatest(ctx, source.pin); err != nil {
			return errRestoreBlocked
		}
		current, err := media.LockLegacyTerminalPhotoEvidence(ctx, tx, request)
		if err != nil || !current.MatchesArchive(evidence) {
			return errRestoreBlocked
		}
		return ctx.Err()
	}
	destination := originalRecoveryConfig{source: cfg, scopeFile: files.output}
	if describe {
		body, err := json.Marshal(legacyTerminalPhotoReview{"P4U_LEGACY_TERMINAL_PHOTO_REVIEW_V1", scope, evidence})
		if err != nil || writeRecoveryEvidenceBytes(destination, body, maxPhotoHistoryInventoryBytes, func() error { return checkOwner(ctx) }) != nil {
			return originalRecoveryResult{}, errRestoreBlocked
		}
		return originalRecoveryResult{Status: "LEGACY_TERMINAL_SCOPE_WRITTEN"}, nil
	}
	key, err := readIndependentRecoveryFenceKey(source.pinnedSource, files.publicKey, nil)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	until, _ := ctx.Deadline()
	fence, checkFence, err := mediawriterfence.OpenLegacyTerminalPhoto(ctx, files.fence, key, scope, until, clock)
	// A pre-existing signed archive has no scheduling field. Authenticate
	// that exact projection for old approvals, without adding schedule evidence.
	if errors.Is(err, mediawriterfence.ErrUnauthorized) && evidence.Job != nil && evidence.Job.NextAttemptAt != nil {
		evidence = evidence.WithoutJobSchedule()
		scope.OwnerEvidenceSHA256 = terminalPhotoJSONEvidenceSHA(evidence)
		fence, checkFence, err = mediawriterfence.OpenLegacyTerminalPhoto(ctx, files.fence, key, scope, until, clock)
	}
	if err != nil {
		return originalRecoveryResult{}, err
	}
	check := func(ctx context.Context) error {
		if err := checkOwner(ctx); err != nil {
			return err
		}
		current, err := readIndependentRecoveryFenceKey(source.pinnedSource, files.publicKey, nil)
		if err != nil || !bytes.Equal(current, key) {
			return errRestoreBlocked
		}
		return checkFence(ctx)
	}
	var plan media.LegacyTerminalPhotoErasurePlan
	var provenance terminalRestoreInput
	var approved legacyTerminalPhotoProvenance
	if files.provenance != "" {
		provenance, err = readTerminalRestoreInput(files.provenance, &approved)
		if err != nil || approved.Format != "P4U_LEGACY_TERMINAL_PHOTO_PROVENANCE_V1" ||
			approved.Scope != scope || approved.Binding != binding || approved.Fence != fence ||
			terminalPhotoJSONEvidenceSHA(approved.Evidence) != scope.OwnerEvidenceSHA256 {
			return originalRecoveryResult{}, errRestoreBlocked
		}
		plan, err = media.NewLegacyTerminalPhotoErasurePlan(scope, binding, evidence, approved.Inventory,
			terminalPhotoDigest(provenance.body), files.recoveryRole)
		if err != nil {
			return originalRecoveryResult{}, err
		}
		checkInspection := check
		check = func(ctx context.Context) error {
			if err := provenance.check(); err != nil {
				return err
			}
			return checkInspection(ctx)
		}
	}
	if err := check(ctx); err != nil {
		return originalRecoveryResult{}, err
	}
	base, err := loadAWS(ctx, binding.Region)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	inventory, err := media.InspectLegacyTerminalPhoto(ctx, base, binding, evidence, check)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	if files.provenance != "" {
		if inventory.ManifestSHA256() != plan.VersionManifestSHA256 {
			return originalRecoveryResult{}, errRestoreBlocked
		}
		body, err := json.Marshal(plan)
		if err != nil || writeRecoveryEvidenceBytes(destination, body, 16<<10, func() error { return check(ctx) }) != nil {
			return originalRecoveryResult{}, errRestoreBlocked
		}
		return originalRecoveryResult{Status: "LEGACY_TERMINAL_ERASURE_PLAN_WRITTEN", InventorySHA256: plan.ProvenanceSHA256,
			ProofSHA256: plan.SHA256()}, nil
	}
	body, err := json.Marshal(legacyTerminalPhotoProvenance{"P4U_LEGACY_TERMINAL_PHOTO_PROVENANCE_V1", scope, binding, evidence, fence, inventory})
	if err != nil || writeRecoveryEvidenceBytes(destination, body, maxPhotoHistoryInventoryBytes, func() error { return check(ctx) }) != nil {
		return originalRecoveryResult{}, errRestoreBlocked
	}
	return originalRecoveryResult{Status: "LEGACY_TERMINAL_PROVENANCE_WRITTEN", InventorySHA256: terminalPhotoDigest(body)}, nil
}

func terminalPhotoJSONEvidenceSHA(evidence media.LegacyTerminalPhotoEvidence) string {
	body, err := json.Marshal(evidence)
	if err != nil {
		return ""
	}
	return terminalPhotoDigest(body)
}
