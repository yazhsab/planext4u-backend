package media

import "context"

const VisualProcessingVersion = "visual-v1"

type VisualProcessor interface {
	ProcessVisual(context.Context, string, Purpose) (ProcessedVisual, error)
}

func (service *Service) SetVisualProcessor(processor VisualProcessor) error {
	if processor == nil {
		return ErrInvalidRequest
	}
	service.visualProcessor = processor
	return nil
}

func visualPurpose(purpose Purpose) bool {
	return purpose == PurposeAvatar || purpose == PurposeSocialImage || purpose == PurposeSocialVideo || listingImagePurpose(purpose)
}

func validProcessedVisual(value ProcessedVisual, purpose Purpose, sourceKey string) bool {
	if !visualPurpose(purpose) || value.ObjectKey != sourceKey+"/"+VisualProcessingVersion+"/"+value.SHA256 || value.Width < 1 || value.Width > 4096 || value.Height < 1 || value.Height > 4096 || int64(value.Width)*int64(value.Height) > 20000000 || !validMetadata(ObjectMetadata{ContentType: value.ContentType, SizeBytes: value.SizeBytes, SHA256: value.SHA256}, purpose) {
		return false
	}
	if purpose == PurposeSocialVideo {
		return value.ContentType == "video/mp4" && value.DurationMS > 0 && value.DurationMS <= 120000
	}
	return (value.ContentType == "image/jpeg" || value.ContentType == "image/png") && value.DurationMS == 0
}

func sealedVisualAsset(asset Asset) bool {
	if asset.VisualProcessingVersion != VisualProcessingVersion || asset.ProcessedAt == nil {
		return false
	}
	return validProcessedVisual(ProcessedVisual{ObjectKey: asset.ObjectKey, ContentType: asset.ContentType, SizeBytes: asset.SizeBytes, SHA256: asset.SHA256, Width: asset.Width, Height: asset.Height, DurationMS: asset.DurationMS}, asset.Purpose, objectKey(asset.TenantID, asset.OwnerID, asset.ID))
}

// The owner-scoped media API omits storage keys and owner/tenant internals.
// Domain validators require the actual processing metadata while the media
// service additionally enforces the immutable object-key binding above.
func sealedVisualAssetReference(asset Asset) bool {
	if asset.VisualProcessingVersion != VisualProcessingVersion || asset.ProcessedAt == nil {
		return false
	}
	return validProcessedVisual(ProcessedVisual{ObjectKey: "reference/" + VisualProcessingVersion + "/" + asset.SHA256, ContentType: asset.ContentType, SizeBytes: asset.SizeBytes, SHA256: asset.SHA256, Width: asset.Width, Height: asset.Height, DurationMS: asset.DurationMS}, asset.Purpose, "reference")
}

func (service *Service) processVisual(ctx context.Context, asset *Asset) (ScanResult, error) {
	if service.visualProcessor == nil {
		return ScanResult{}, ErrDependency
	}
	processed, err := service.visualProcessor.ProcessVisual(ctx, asset.ObjectKey, asset.Purpose)
	if err != nil {
		return ScanResult{}, err
	}
	if !validProcessedVisual(processed, asset.Purpose, asset.ObjectKey) {
		return ScanResult{}, ErrDependency
	}
	stored, err := service.objects.Inspect(ctx, processed.ObjectKey)
	if err != nil || stored.ContentType != processed.ContentType || stored.SizeBytes != processed.SizeBytes || stored.SHA256 != processed.SHA256 {
		return ScanResult{}, ErrDependency
	}
	result, err := service.scanner.Scan(ctx, processed.ObjectKey)
	if err != nil {
		return ScanResult{}, ErrDependency
	}
	if !result.Clean {
		_ = service.objects.Delete(ctx, processed.ObjectKey)
		return result, nil
	}
	asset.ObjectKey, asset.ContentType, asset.SizeBytes, asset.SHA256 = processed.ObjectKey, processed.ContentType, processed.SizeBytes, processed.SHA256
	asset.Width, asset.Height, asset.DurationMS = processed.Width, processed.Height, processed.DurationMS
	asset.VisualProcessingVersion = VisualProcessingVersion
	now := service.clock().UTC()
	asset.ProcessedAt = &now
	return result, nil
}

const PrivateProcessingVersion = "private-v1"

func externalProcessingPurpose(purpose Purpose) bool {
	return purpose == PurposeDeliveryPhoto || purpose == PurposeServiceCompletion || purpose == PurposeSocialVoice
}
func processingPurpose(purpose Purpose) bool {
	return visualPurpose(purpose) || externalProcessingPurpose(purpose)
}
func sealedPrivateAsset(asset Asset) bool {
	return externalProcessingPurpose(asset.Purpose) && asset.PrivateProcessingVersion == PrivateProcessingVersion && asset.ProcessedAt != nil && regexpSHA256.MatchString(asset.ProcessingSourceSHA256) && asset.ObjectKey == objectKey(asset.TenantID, asset.OwnerID, asset.ID)+"/"+PrivateProcessingVersion+"/"+asset.ProcessingSourceSHA256
}
func sealedPrivateAssetReference(asset Asset) bool {
	return externalProcessingPurpose(asset.Purpose) && asset.PrivateProcessingVersion == PrivateProcessingVersion && asset.ProcessedAt != nil
}
