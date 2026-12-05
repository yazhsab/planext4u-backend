package media

import (
	"context"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
)

// Bind immutable storage references after releasing the inventory query's
// connection. Missing configuration must never turn a bound object into a
// misleading empty observation in the legacy bucket.
func (a *ErasureAssessment) bindErasureStorage(ctx context.Context, assets []Asset) {
	for i := range assets {
		asset := &assets[i]
		if canonicalDeliveryPhoto(*asset) {
			record, err := a.repository.readDeliveryPhoto(ctx, *asset)
			if err != nil {
				asset.erasureStorageKind = "UNAVAILABLE"
			} else if record != nil {
				asset.erasureStorageKind = "PHOTO"
				asset.erasureNamespaceID = record.namespace.String()
				asset.erasureDescriptor = record.fingerprint
			}
		} else if hasCanonicalSignatureScope(*asset) {
			record, err := a.repository.readSignatureOriginal(ctx, *asset)
			if err != nil {
				asset.erasureStorageKind = "UNAVAILABLE"
			} else if record != nil {
				asset.erasureStorageKind = "SIGNATURE"
				asset.erasureNamespaceID = record.namespaceID.String()
				asset.erasureDescriptor = record.fingerprint
			}
		}
	}
}

func (a *ErasureAssessment) erasureObjectStore(asset Asset) *S3Adapter {
	switch asset.erasureStorageKind {
	case "":
		return a.objects
	case "PHOTO":
		if a.deliveryPhotos == nil {
			return nil
		}
		binding := a.deliveryPhotos.Binding()
		fingerprint, err := binding.Fingerprint()
		if err != nil || binding.TenantID.String() != asset.TenantID || binding.Country != asset.Country || binding.GenerationID.String() != asset.erasureNamespaceID || fingerprint != asset.erasureDescriptor {
			return nil
		}
		if asset.PrivateProcessingVersion == PrivateProcessingVersion {
			return a.deliveryPhotos.process.processed
		}
		return a.deliveryPhotos.upload.original
	case "SIGNATURE":
		if a.signatureOriginals == nil {
			return nil
		}
		binding := a.signatureOriginals.Binding()
		fingerprint, err := binding.Fingerprint()
		if err != nil || binding.TenantID.String() != asset.TenantID || binding.Country != asset.Country || binding.GenerationID.String() != asset.erasureNamespaceID || fingerprint != asset.erasureDescriptor {
			return nil
		}
		return &S3Adapter{client: signaturePurgeOwnerClient{client: a.signatureOriginals.client, owner: aws.String(binding.AccountID)}, bucket: binding.Bucket, clock: a.signatureOriginals.clock}
	default:
		return nil
	}
}

func (a *ErasureAssessment) observeBoundVersionNamespace(ctx context.Context, asset Asset) versionNamespaceObservation {
	store := a.erasureObjectStore(asset)
	if store == nil {
		return versionNamespaceObservation{state: VersionInventoryUnavailable}
	}
	if asset.erasureStorageKind != "PHOTO" {
		return store.observeVersionNamespace(ctx, asset)
	}
	var pair [2]versionNamespaceObservation
	var wait sync.WaitGroup
	root := objectKey(asset.TenantID, asset.OwnerID, asset.ID)
	original, processed := asset, asset
	original.ObjectKey = root
	original.PrivateProcessingVersion = ""
	original.VisualProcessingVersion = ""
	original.ProcessingSourceSHA256 = ""
	source := asset.ProcessingSourceSHA256
	if source == "" {
		source = asset.SHA256
	}
	processed.ObjectKey = root + "/" + PrivateProcessingVersion + "/" + source
	processed.PrivateProcessingVersion = PrivateProcessingVersion
	processed.VisualProcessingVersion = ""
	processed.ProcessingSourceSHA256 = source
	wait.Go(func() { pair[0] = a.deliveryPhotos.upload.original.observeVersionNamespace(ctx, original) })
	wait.Go(func() { pair[1] = a.deliveryPhotos.process.processed.observeVersionNamespace(ctx, processed) })
	wait.Wait()
	state := VersionInventoryComplete
	for _, v := range pair {
		switch v.state {
		case VersionInventoryUnavailable, "":
			return versionNamespaceObservation{state: VersionInventoryUnavailable}
		case VersionInventoryUnversioned:
			state = VersionInventoryUnversioned
		case VersionInventoryTruncated:
			if state != VersionInventoryUnversioned {
				state = VersionInventoryTruncated
			}
		case VersionInventoryComplete:
		default:
			return versionNamespaceObservation{state: VersionInventoryUnavailable}
		}
	}
	return versionNamespaceObservation{state: state, original: pair[0].original || pair[1].original, recorded: pair[0].recorded || pair[1].recorded, additional: pair[0].additional || pair[1].additional, unexpected: pair[0].unexpected || pair[1].unexpected, markers: pair[0].markers || pair[1].markers}
}
