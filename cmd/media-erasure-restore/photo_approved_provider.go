//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
	"github.com/yazhsab/planext4u-backend/internal/mediawriterfence"
)

type approvedPhotoProvider struct {
	cfg              media.S3PhotoBundleRecoveryConfig
	reader, sealFile string
	seal             []byte
	deps             approvedPhotoDependencies
	history          photoHistoryFiles
}

func loadApprovedPhotoProvider(phase string, value func(string) string, source *photoPinnedSource, deps approvedPhotoDependencies) (*approvedPhotoProvider, error) {
	binding, reader, err := photoRestoreProviderBinding(value, source.pin)
	if err != nil || value("RECOVERY_WRITERS_FENCED") != "true" {
		return nil, errRestoreBlocked
	}
	cfg := media.S3PhotoBundleRecoveryConfig{Binding: binding, RecoveryRoleARN: value("RECOVERY_ROLE_ARN"), RecoveryWritersFenced: true}
	if _, err := media.PhotoBundleRecoveryPolicyFingerprint(cfg); err != nil || reader == cfg.RecoveryRoleARN {
		return nil, errRestoreBlocked
	}
	p := &approvedPhotoProvider{cfg: cfg, reader: reader, deps: deps}
	if phase != "describe-photo-recovery" {
		if deps.loadAWS == nil || (phase == "erase-photo-recovery" || phase == "erase-history-photo-recovery") && deps.broker == nil ||
			phase == "verify-photo-recovery" && deps.verifier == nil || phase == "inspect-photo-recovery" && deps.inventoryReader == nil {
			return nil, errRestoreBlocked
		}
		_, _, seal, _, err := photoRestoreProviderConfig(value, source.pin, source.config)
		if err != nil {
			return nil, err
		}
		p.seal, p.sealFile = seal, value("BARRIER_SEAL_FILE")
	}
	if phase == "erase-history-photo-recovery" {
		p.history = photoHistoryConfig(value)
	}
	return p, nil
}

func (p *approvedPhotoProvider) close() { clear(p.seal) }
func (p *approvedPhotoProvider) checkSecret() error {
	if p == nil {
		return errRestoreBlocked
	}
	if p.sealFile == "" {
		return nil // Offline describe phase mounts no storage secret.
	}
	seal, err := readPrivateFile(p.sealFile, 64)
	defer clear(seal)
	if err != nil || !bytes.Equal(seal, p.seal) {
		return errRestoreBlocked
	}
	return nil
}

func loadApprovedPhotoAWS(ctx context.Context, binding media.DeliveryPhotoStorageBinding) (aws.Config, error) {
	return loadPhotoAWSForRegion(ctx, binding.Region)
}

func loadPhotoAWSForRegion(ctx context.Context, region string) (aws.Config, error) {
	client := &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region), awsconfig.WithHTTPClient(client))
}

func (op approvedPhotoOperation) scope(cfg originalRecoveryConfig, provider *approvedPhotoProvider, expected mediaerasurejournal.CheckpointRef, auth media.PhotoRestoreRecoveryDatabaseAuthorization) (mediawriterfence.PhotoScope, error) {
	if provider == nil || auth.Pin != op.request.Pin || auth.Pending.Pending != op.request.Candidate || !auth.OriginalPending.Valid() || !auth.Pending.Valid() ||
		auth.OriginalPending.SHA256 != op.request.PriorPendingSHA256 || auth.OriginalPending.Pending.Lookup() != op.request.PriorLookup ||
		auth.OriginalPending.Pending.Anchor != auth.Pending.Pending.Anchor || auth.Cutoff.IsZero() || auth.Cutoff.After(auth.Pending.Pending.CutoffAt) || auth.Cutoff.After(auth.OriginalPending.Pending.CutoffAt) ||
		expected.Generation != auth.Pin.Checkpoint.Generation+1 || expected.SHA256 != cfg.pendingHead {
		return mediawriterfence.PhotoScope{}, errRestoreBlocked
	}
	anchor := auth.Pending.Pending.Anchor
	binding := provider.cfg.Binding
	fingerprint, err := binding.Fingerprint()
	policy, policyErr := media.PhotoBundleRecoveryPolicyFingerprint(provider.cfg)
	anchorSHA, anchorErr := mediaerasurejournal.AnchorDigest(anchor)
	if err != nil || policyErr != nil || anchorErr != nil || binding.TenantID.String() != auth.Pin.Scope.TenantID || binding.GenerationID.String() != auth.Pin.Scope.NamespaceID ||
		fingerprint != auth.Pin.Scope.NamespaceSHA256 || anchor.Cohort != mediaerasurejournal.CohortUnusedDeliveryPhoto ||
		auth.Asset.ID != anchor.Scope.AssetID || auth.Asset.OwnerID != anchor.Scope.SubjectID || auth.Asset.TenantID != anchor.Scope.TenantID || auth.Asset.Country != "IN" ||
		auth.Asset.ResourceID != anchor.ResourceID || cfg.drain%time.Second != 0 {
		return mediawriterfence.PhotoScope{}, errRestoreBlocked
	}
	originalKey := binding.KeyPrefix + anchor.Scope.SubjectID + "/media/" + anchor.Scope.AssetID
	processedKey := originalKey + "/" + media.PrivateProcessingVersion + "/" + anchor.ProviderSHA256
	if auth.Asset.ObjectKey != processedKey {
		return mediawriterfence.PhotoScope{}, errRestoreBlocked
	}
	originalSHA, processedSHA := sha256.Sum256([]byte(originalKey)), sha256.Sum256([]byte(processedKey))
	scope := mediawriterfence.PhotoScope{Scope: mediawriterfence.Scope{TenantID: auth.Pin.Scope.TenantID, Country: "IN", NamespaceID: auth.Pin.Scope.NamespaceID,
		ProviderBindingSHA256: fingerprint, BucketPolicySHA256: policy, UploadRoleARN: binding.UploadRoleARN, WorkerRoleARN: binding.ErasureRoleARN, RecoveryRoleARN: provider.cfg.RecoveryRoleARN,
		RestoreID: auth.Pin.RestoreID, SourceCheckpointSHA256: auth.Pin.Checkpoint.SHA256, SourceInventorySHA256: cfg.inventory, PendingCheckpointSHA256: expected.SHA256,
		ReservationSHA256: op.request.ReservationSHA256, AnchorSHA256: anchorSHA, ObjectKeySHA256: hex.EncodeToString(originalSHA[:]),
		OriginalPendingSHA256: auth.OriginalPending.SHA256, PendingSHA256: auth.Pending.SHA256, DrainSeconds: int(cfg.drain / time.Second)},
		Cohort: mediawriterfence.PhotoRecoveryCohort, ProcessorRoleARN: binding.ProcessorRoleARN, ProcessedObjectKeySHA256: hex.EncodeToString(processedSHA[:])}
	if !scope.Valid() {
		return mediawriterfence.PhotoScope{}, errRestoreBlocked
	}
	return scope, nil
}

func (op approvedPhotoOperation) checkOwner(ctx context.Context, auth media.PhotoRestoreRecoveryDatabaseAuthorization) error {
	if auth.CheckDatabaseAuthority == nil || op.CheckPhotoRecoveryPin(ctx, auth.Pin) != nil || auth.CheckDatabaseAuthority(ctx) != nil || op.CheckPhotoRecoveryPin(ctx, auth.Pin) != nil {
		return errRestoreBlocked
	}
	return nil
}

func (op approvedPhotoOperation) providerPhase(ctx context.Context, phase string, cfg originalRecoveryConfig, provider *approvedPhotoProvider, expected mediaerasurejournal.CheckpointRef) (originalRecoveryResult, error) {
	prior, pending, err := op.resolve(ctx, op.request, expected)
	if err != nil {
		return originalRecoveryResult{}, err
	}
	request := media.PhotoBundleRecoveryRequest{RestoreID: op.request.Pin.RestoreID, OriginalPendingSHA256: prior.SHA256, PendingSHA256: pending.SHA256}
	result := originalRecoveryResult{Status: "STORAGE_OBSERVED"}
	err = op.lease.WithPhotoProviderRecoveryDatabaseAuthorization(ctx, request, expected, op.resolve, func(held context.Context, auth media.PhotoRestoreRecoveryDatabaseAuthorization) error {
		scope, err := op.scope(cfg, provider, expected, auth)
		if err != nil || op.checkOwner(held, auth) != nil {
			return errRestoreBlocked
		}
		if phase == "describe-photo-recovery" {
			result.Status = "FENCE_SCOPE_WRITTEN"
			body, err := json.Marshal(scope)
			if err != nil {
				return errRestoreBlocked
			}
			return writeRecoveryFenceScopeBytes(cfg, body, func() error { return op.checkOwner(held, auth) })
		}
		key, err := readIndependentRecoveryFenceKey(op.source.pinnedSource, cfg.fenceKeyFile, provider.seal)
		if err != nil {
			return err
		}
		verifier, err := mediawriterfence.OpenPhoto(held, cfg.fenceFile, key, scope, auth.AttemptSHA256, auth.LeaseUntil, time.Now)
		if err != nil {
			return err
		}
		var history *media.PhotoHistoricalRecoveryInventory
		var checkHistory func(context.Context) error
		if phase == "erase-history-photo-recovery" {
			history, checkHistory, err = op.openPhotoHistory(held, provider, scope, auth, key)
			if err != nil {
				return errRestoreBlocked
			}
		}
		check := func(ctx context.Context) error {
			if op.checkOwner(ctx, auth) != nil {
				return errRestoreBlocked
			}
			current, err := readPrivateFile(cfg.fenceKeyFile, ed25519.PublicKeySize)
			if err != nil || !bytes.Equal(current, key) {
				return errRestoreBlocked
			}
			if err := verifier.Check(ctx, auth.AttemptSHA256, auth.LeaseUntil); err != nil {
				return err
			}
			if checkHistory != nil {
				return checkHistory(ctx)
			}
			return nil
		}
		if err := check(held); err != nil {
			return err
		}
		startup, cancel := context.WithTimeout(held, 12*time.Second)
		defer cancel()
		base, err := provider.deps.loadAWS(startup, provider.cfg.Binding)
		if err != nil || check(startup) != nil {
			return errRestoreBlocked
		}
		exclusive := heldApprovedPhotoAuthority{request: request, authorization: media.PhotoBundleRecoveryAuthorization{Pin: auth.Pin, OriginalPending: auth.OriginalPending, Pending: auth.Pending,
			Asset: auth.Asset, OriginalMetadata: auth.OriginalMetadata, Cutoff: auth.Cutoff, CheckExclusive: check, Historical: history}}
		if phase == "inspect-photo-recovery" {
			reader, err := provider.deps.inventoryReader(startup, base, provider.cfg, provider.reader, provider.seal)
			if err != nil || reader == nil || check(held) != nil {
				return errRestoreBlocked
			}
			inventory, err := reader.InspectPhotoBundleRecovery(held, request, exclusive)
			if err != nil {
				return err
			}
			body, err := json.Marshal(photoHistoryInventoryDocument{photoHistoryInventoryFormat, scope, inventory})
			if err != nil || writeRecoveryEvidenceBytes(cfg, body, maxPhotoHistoryInventoryBytes, func() error { return check(held) }) != nil {
				return errRestoreBlocked
			}
			sum := sha256.Sum256(body)
			result = originalRecoveryResult{Status: "VERSION_INVENTORY_WRITTEN", InventorySHA256: hex.EncodeToString(sum[:])}
			return check(held)
		}
		broker, err := provider.deps.broker(startup, base, provider.cfg, provider.reader, provider.seal, exclusive)
		if err != nil || broker == nil || check(held) != nil {
			return errRestoreBlocked
		}
		if phase == "erase-history-photo-recovery" {
			proof, err := broker.RecoverHistoricalPhotoBundle(held, request)
			if err != nil || !validSHA(proof) || check(held) != nil {
				return errRestoreBlocked
			}
			result = originalRecoveryResult{Status: "HISTORICAL_VERSIONS_ERASED", InventorySHA256: history.SHA256, ProofSHA256: proof}
			return nil
		}
		_, err = broker.RecoverPhotoBundle(held, request)
		if err != nil {
			return err
		}
		return check(held)
	})
	return result, err
}

type heldApprovedPhotoAuthority struct {
	request       media.PhotoBundleRecoveryRequest
	authorization media.PhotoBundleRecoveryAuthorization
}

func (a heldApprovedPhotoAuthority) WithExclusivePhotoRecovery(ctx context.Context, request media.PhotoBundleRecoveryRequest, apply func(context.Context, media.PhotoBundleRecoveryAuthorization) error) error {
	if ctx == nil || apply == nil || request != a.request || a.authorization.CheckExclusive == nil || a.authorization.CheckExclusive(ctx) != nil {
		return media.ErrPrivateUploadWriteFenceRequired
	}
	return apply(ctx, a.authorization)
}

type approvedPhotoObserver struct {
	operation approvedPhotoOperation
	provider  *approvedPhotoProvider
	observer  mediaerasurejournal.PhotoRecoveryProviderObserver
}

func (o *approvedPhotoObserver) VerifyPendingPhotoBundleRestore(ctx context.Context, pending mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error) {
	if o == nil || o.provider == nil || pending.Pending != o.operation.request.Candidate || o.operation.CheckPhotoRecoveryPin(ctx, o.operation.request.Pin) != nil {
		return mediaerasurejournal.Verified{}, errRestoreBlocked
	}
	if o.observer == nil {
		base, err := o.provider.deps.loadAWS(ctx, o.provider.cfg.Binding)
		if err != nil || o.operation.CheckPhotoRecoveryPin(ctx, o.operation.request.Pin) != nil {
			return mediaerasurejournal.Verified{}, errRestoreBlocked
		}
		o.observer, err = o.provider.deps.verifier(ctx, base, o.provider.cfg, o.provider.reader, o.provider.seal)
		if err != nil || o.observer == nil {
			return mediaerasurejournal.Verified{}, errRestoreBlocked
		}
	}
	proof, err := o.observer.VerifyPendingPhotoBundleRestore(ctx, pending)
	if err != nil || o.operation.CheckPhotoRecoveryPin(ctx, o.operation.request.Pin) != nil {
		return mediaerasurejournal.Verified{}, errRestoreBlocked
	}
	return proof, nil
}
