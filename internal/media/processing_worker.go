package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"
)

func (service *Service) queueProcessing(ctx context.Context, asset Asset) (Asset, error) {
	if asset.State == StateRejected || asset.State == StateReady && (sealedVisualAsset(asset) || sealedPrivateAsset(asset)) {
		return asset, nil
	}
	if asset.State == StateExpired {
		return Asset{}, ErrExpired
	}
	if asset.State != StatePendingUpload && asset.State != StatePendingScan && asset.State != StateReady {
		return Asset{}, ErrConflict
	}
	if asset.State == StatePendingUpload {
		if !service.clock().UTC().Before(asset.UploadExpiresAt) {
			asset.State, asset.Version = StateExpired, asset.Version+1
			_ = service.repository.Update(ctx, asset, asset.Version-1)
			return Asset{}, ErrExpired
		}
		metadata, err := service.objects.Inspect(ctx, asset.ObjectKey)
		if err != nil {
			return Asset{}, ErrDependency
		}
		if !metadataMatches(asset, metadata) {
			asset.State, asset.RejectedCode, asset.Version = StateRejected, "UPLOAD_METADATA_MISMATCH", asset.Version+1
			if err = service.repository.Update(ctx, asset, asset.Version-1); err != nil {
				return Asset{}, err
			}
			_ = service.objects.Delete(ctx, asset.ObjectKey)
			return asset, nil
		}
	}
	queue, ok := service.repository.(ProcessingQueue)
	if !ok {
		return Asset{}, ErrDependency
	}
	return queue.QueueProcessing(ctx, asset)
}

// ProcessVisualJobs owns all slow sanitization work, including actual visual
// codecs and protected external blur/audio processors. Complete only records
// durable intent and returns PENDING_SCAN; process restart cannot lose a job.
func (service *Service) ProcessVisualJobs(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalidRequest
	}
	queue, ok := service.repository.(ProcessingQueue)
	if !ok {
		return 0, ErrDependency
	}
	count := 0
	var failure error
	for range limit {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		job, found, err := queue.ClaimProcessing(ctx)
		if err != nil {
			return count, err
		}
		if !found {
			break
		}
		asset, err := service.repository.Get(ctx, job.TenantID, job.OwnerID, job.AssetID)
		if errors.Is(err, ErrNotFound) {
			if deletions, ok := service.repository.(ProcessingDeletionQueue); ok {
				deleted, tombstoned, readErr := deletions.DeletedProcessingAsset(ctx, job)
				if readErr != nil {
					return count, readErr
				}
				if tombstoned {
					if requiresGovernedDeletion(deleted) {
						return count, ErrRetained
					}
					cleanup, supported := service.objects.(AssetObjectDeleter)
					if !supported || service.clock().UTC().Before(deleted.UploadExpiresAt) || cleanup.DeleteAssetObjects(ctx, deleted.TenantID, deleted.OwnerID, deleted.ID) != nil {
						if finishErr := queue.FinishProcessing(ctx, job, Asset{}, 0, false); finishErr != nil {
							return count, finishErr
						}
						failure = ErrDependency
						continue
					}
				}
			}
			// Owner reads intentionally hide deleted assets. The repository
			// independently verifies terminal state before acknowledging it.
			if finishErr := queue.FinishProcessing(ctx, job, Asset{}, 0, true); finishErr == nil {
				count++
				continue
			}
		}
		if err != nil {
			if finishErr := queue.FinishProcessing(ctx, job, Asset{}, 0, false); finishErr != nil {
				return count, finishErr
			}
			failure = ErrDependency
			continue
		}
		if asset.Country != job.Country {
			return count, ErrConflict
		}
		if asset.State != StatePendingScan {
			if err = queue.FinishProcessing(ctx, job, asset, 0, true); err != nil {
				return count, err
			}
			count++
			continue
		}
		expected, sourceKey := asset.Version, asset.ObjectKey
		attempt, cancel := context.WithTimeout(ctx, 90*time.Second)
		if handled, photoErr := service.processBoundDeliveryPhoto(attempt, job, asset); handled {
			cancel()
			if photoErr != nil {
				if retryErr := queue.FinishProcessing(ctx, job, Asset{}, 0, false); retryErr != nil {
					return count, retryErr
				}
				failure = ErrDependency
				continue
			}
			count++
			continue
		}
		err = service.processQueuedAsset(attempt, &asset)
		cancel()
		if err != nil && !errors.Is(err, ErrInvalidRequest) {
			if finishErr := queue.FinishProcessing(ctx, job, Asset{}, 0, false); finishErr != nil {
				return count, finishErr
			}
			failure = ErrDependency
			continue
		}
		if errors.Is(err, ErrInvalidRequest) {
			asset.State, asset.RejectedCode = StateRejected, "VISUAL_CONTENT_INVALID"
		}
		asset.Version = expected + 1
		if err = queue.FinishProcessing(ctx, job, asset, expected, true); err != nil {
			return count, err
		}
		if asset.ObjectKey != sourceKey || asset.State == StateRejected {
			_ = service.objects.Delete(ctx, sourceKey)
		}
		count++
	}
	return count, failure
}

func (service *Service) processQueuedAsset(ctx context.Context, asset *Asset) error {
	metadata, err := service.objects.Inspect(ctx, asset.ObjectKey)
	if err != nil {
		return ErrDependency
	}
	if !metadataMatches(*asset, metadata) {
		return ErrInvalidRequest
	}
	result, err := service.scanner.Scan(ctx, asset.ObjectKey)
	if err != nil {
		return ErrDependency
	}
	if result.Clean {
		if visualPurpose(asset.Purpose) {
			result, err = service.processVisual(ctx, asset)
		} else {
			result, err = service.processSealedPrivate(ctx, asset)
		}
		if err != nil {
			return err
		}
	}
	if !result.Clean {
		asset.State, asset.RejectedCode = StateRejected, safeReason(result.ReasonCode)
		return nil
	}
	now := service.clock().UTC()
	asset.State, asset.ReadyAt, asset.RejectedCode = StateReady, &now, ""
	return nil
}

func (service *Service) processSealedPrivate(ctx context.Context, asset *Asset) (ScanResult, error) {
	store, ok := service.objects.(ProcessingObjectStore)
	if !ok || service.processor == nil || !externalProcessingPurpose(asset.Purpose) || !regexpSHA256.MatchString(asset.ProcessingSourceSHA256) {
		return ScanResult{}, ErrDependency
	}
	target := objectKey(asset.TenantID, asset.OwnerID, asset.ID) + "/" + PrivateProcessingVersion + "/" + asset.ProcessingSourceSHA256
	_, err := service.objects.Inspect(ctx, target)
	if err != nil {
		// The source checksum was fixed when the durable job was authorized.
		// External processors receive only this server-created work key.
		input, err := store.ReadForProcessing(ctx, asset.ObjectKey, 100<<20)
		if err != nil {
			return ScanResult{}, ErrDependency
		}
		digest := sha256.Sum256(input)
		if hex.EncodeToString(digest[:]) != asset.ProcessingSourceSHA256 {
			return ScanResult{}, ErrInvalidRequest
		}
		if err = store.ReplaceProcessed(ctx, target, asset.ContentType, input); err != nil {
			return ScanResult{}, ErrDependency
		}
	}
	if err = service.processor.Process(ctx, target, asset.Purpose); err != nil {
		return ScanResult{}, ErrDependency
	}
	metadata, err := service.objects.Inspect(ctx, target)
	if err != nil || !validMetadata(metadata, asset.Purpose) {
		return ScanResult{}, ErrDependency
	}
	result, err := service.scanner.Scan(ctx, target)
	if err != nil {
		return ScanResult{}, ErrDependency
	}
	if !result.Clean {
		_ = service.objects.Delete(ctx, target)
		return result, nil
	}
	asset.ObjectKey, asset.ContentType, asset.SizeBytes, asset.SHA256 = target, metadata.ContentType, metadata.SizeBytes, metadata.SHA256
	asset.PrivateProcessingVersion = PrivateProcessingVersion
	now := service.clock().UTC()
	asset.ProcessedAt = &now
	return result, nil
}
