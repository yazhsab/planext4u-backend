//go:build linux || darwin

package media

import (
	"context"
	"slices"
	"sort"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

type TerminalPhotoObjectInventory struct {
	CurrentVersionID string                 `json:"current_version_id,omitempty"`
	CurrentETag      string                 `json:"current_etag,omitempty"`
	Versions         []PhotoRecoveryVersion `json:"versions"`
}

type TerminalPhotoInventory struct {
	Original  TerminalPhotoObjectInventory `json:"original"`
	Processed TerminalPhotoObjectInventory `json:"processed"`
}

// S3TerminalPhotoInventoryReader uses only the independent read role.
type S3TerminalPhotoInventoryReader struct {
	provider *deliveryPhotoProvider
	config   S3PhotoBundleRecoveryConfig
}

func NewS3TerminalPhotoInventoryReader(ctx context.Context, base aws.Config, cfg S3PhotoBundleRecoveryConfig,
	readRoleARN string, clock func() time.Time) (*S3TerminalPhotoInventoryReader, error) {
	p, err := newPhotoRecoveryReadProvider(ctx, base, cfg, readRoleARN, clock)
	if err != nil {
		return nil, err
	}
	return &S3TerminalPhotoInventoryReader{provider: p, config: cfg}, nil
}

// Inspect requires two matching inventories under a held owner transaction and
// signed writer fence. Neither a missing original nor a missing derivative is
// interpreted as a successful erasure.
func (v *S3TerminalPhotoInventoryReader) Inspect(ctx context.Context, r TerminalPhotoEvidenceRequest,
	e TerminalPhotoEvidence, check func(context.Context) error) (TerminalPhotoInventory, error) {
	if ctx == nil || v == nil || v.provider == nil || check == nil {
		return TerminalPhotoInventory{}, ErrInvalidRequest
	}
	b := v.provider.binding
	fingerprint, err := b.Fingerprint()
	original, processed, pathErr := e.ObjectKeys(r)
	if err != nil || pathErr != nil || fingerprint != r.DescriptorSHA256 || b.TenantID != r.TenantID || b.GenerationID != r.NamespaceID {
		return TerminalPhotoInventory{}, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, photoRecoveryInventoryTimeout)
	defer cancel()
	asset := Asset{ID: r.AssetID.String(), TenantID: r.TenantID.String(), Country: "IN", OwnerID: e.OwnerID, ObjectKey: original,
		Purpose: PurposeDeliveryPhoto, SHA256: e.GrantSHA256, ContentType: e.GrantContentType, SizeBytes: e.GrantSizeBytes}
	derivative := asset
	derivative.ObjectKey, derivative.PrivateProcessingVersion, derivative.ProcessingSourceSHA256 = processed, PrivateProcessingVersion, e.GrantSHA256
	observe := func() (TerminalPhotoInventory, error) {
		if err := check(ctx); err != nil {
			return TerminalPhotoInventory{}, err
		}
		if err := v.provider.ready(ctx); err != nil {
			return TerminalPhotoInventory{}, err
		}
		first, err := v.observeObject(ctx, v.provider.original, original, asset, e.OriginalVersionID, r.CutoffAt, check)
		if err != nil {
			return TerminalPhotoInventory{}, err
		}
		second, err := v.observeObject(ctx, v.provider.processed, original, derivative, "", r.CutoffAt, check)
		return TerminalPhotoInventory{Original: first, Processed: second}, err
	}
	first, err := observe()
	if err != nil {
		return TerminalPhotoInventory{}, err
	}
	second, err := observe()
	if err != nil {
		return TerminalPhotoInventory{}, err
	}
	equal := func(a, b TerminalPhotoObjectInventory) bool {
		return a.CurrentVersionID == b.CurrentVersionID && a.CurrentETag == b.CurrentETag && slices.Equal(a.Versions, b.Versions)
	}
	if !equal(first.Original, second.Original) || !equal(first.Processed, second.Processed) {
		return TerminalPhotoInventory{}, ErrVersionPurgeBlocked
	}
	if err := check(ctx); err != nil {
		return TerminalPhotoInventory{}, err
	}
	return second, nil
}

func (v *S3TerminalPhotoInventoryReader) observeObject(ctx context.Context, store *S3Adapter, root string, a Asset,
	recorded string, cutoff time.Time, check func(context.Context) error) (TerminalPhotoObjectInventory, error) {
	if err := check(ctx); err != nil {
		return TerminalPhotoObjectInventory{}, err
	}
	if err := checkPhotoObjectPaths(ctx, store, root, a.ObjectKey); err != nil {
		return TerminalPhotoObjectInventory{}, err
	}
	inventory, err := store.inventoryObjectVersions(ctx, a, true)
	if err != nil || inventory.State != VersionInventoryComplete || inventory.BucketVersioning != types.BucketVersioningStatusEnabled || !inventory.latestComplete {
		return TerminalPhotoObjectInventory{}, ErrVersionPurgeBlocked
	}
	observed := TerminalPhotoObjectInventory{CurrentVersionID: inventory.currentVersionID, Versions: make([]PhotoRecoveryVersion, 0, len(inventory.Entries))}
	payloads := make([]ObjectVersionEntry, 0, len(inventory.Entries))
	for _, item := range inventory.Entries {
		if _, _, err := photoRecoverySessionPolicy(v.config.Binding, store.bucket, a.ObjectKey, item.VersionID, ""); err != nil ||
			item.LastModified.IsZero() || item.LastModified.After(cutoff) || item.DeleteMarker && item.VersionID == recorded {
			return TerminalPhotoObjectInventory{}, ErrVersionPurgeBlocked
		}
		observed.Versions = append(observed.Versions, PhotoRecoveryVersion{VersionID: item.VersionID, DeleteMarker: item.DeleteMarker, LastModified: item.LastModified})
		if item.DeleteMarker {
			continue
		}
		if err := check(ctx); err != nil {
			return TerminalPhotoObjectInventory{}, err
		}
		input := &s3.HeadObjectInput{Bucket: aws.String(store.bucket), Key: aws.String(a.ObjectKey), VersionId: aws.String(item.VersionID)}
		if item.VersionID == recorded {
			input.ChecksumMode = types.ChecksumModeEnabled
		}
		head, err := store.client.HeadObject(ctx, input, purgeNoRetry)
		if err != nil || head == nil || aws.ToString(head.VersionId) != item.VersionID || aws.ToBool(head.DeleteMarker) ||
			head.Metadata[barrierMetadataKey] != "" || aws.ToString(head.ContentType) == barrierContentType {
			return TerminalPhotoObjectInventory{}, ErrVersionPurgeBlocked
		}
		if item.VersionID == recorded {
			proof, err := photoHeadVersion(head)
			if err != nil || !metadataMatches(a, proof.Metadata) {
				return TerminalPhotoObjectInventory{}, ErrVersionPurgeBlocked
			}
		}
		if item.VersionID == inventory.currentVersionID {
			observed.CurrentETag = aws.ToString(head.ETag)
			if !strongSignatureRecoveryETag.MatchString(observed.CurrentETag) {
				return TerminalPhotoObjectInventory{}, ErrVersionPurgeBlocked
			}
		}
		payloads = append(payloads, item)
	}
	if len(payloads) != 0 {
		if err := check(ctx); err != nil {
			return TerminalPhotoObjectInventory{}, err
		}
		if err := store.checkVersionProtection(ctx, a.ObjectKey, payloads); err != nil {
			return TerminalPhotoObjectInventory{}, err
		}
	}
	sort.Slice(observed.Versions, func(i, j int) bool { return observed.Versions[i].VersionID < observed.Versions[j].VersionID })
	return observed, check(ctx)
}
