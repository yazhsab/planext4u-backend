//go:build linux || darwin

package media

import (
	"context"
	"slices"
	"sort"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

const photoRecoveryInventoryTimeout = 45 * time.Second

// PhotoRecoveryVersion is one exact payload version or historical delete
// marker at the key committed by the provider fence.
type PhotoRecoveryVersion struct {
	VersionID    string    `json:"version_id"`
	DeleteMarker bool      `json:"delete_marker"`
	LastModified time.Time `json:"last_modified"`
}

type PhotoRecoveryObjectInventory struct {
	CurrentVersionID string                 `json:"current_version_id"`
	BarrierCurrent   bool                   `json:"barrier_current"`
	Versions         []PhotoRecoveryVersion `json:"versions"`
}

// PhotoRecoveryInventory records two complete, matching observations made
// under the protected recovery approval and both provider fences. The current
// authenticated barrier, if present, is excluded from the version candidates.
type PhotoRecoveryInventory struct {
	CutoffAt  time.Time                    `json:"cutoff_at"`
	Original  PhotoRecoveryObjectInventory `json:"original"`
	Processed PhotoRecoveryObjectInventory `json:"processed"`
}

type photoRecoveryObservedObject struct {
	PhotoRecoveryObjectInventory
	etag string
}

func (s photoRecoveryObservedObject) equal(other photoRecoveryObservedObject) bool {
	return s.CurrentVersionID == other.CurrentVersionID && s.BarrierCurrent == other.BarrierCurrent &&
		s.etag == other.etag && slices.Equal(s.Versions, other.Versions)
}

// InspectPhotoBundleRecovery uses the independent reader to assemble evidence
// for review. It cannot issue a mutation or change the protected journal.
func (v *S3PhotoBundleRecoveryVerifier) InspectPhotoBundleRecovery(ctx context.Context, request PhotoBundleRecoveryRequest,
	authority PhotoBundleRecoveryAuthority) (PhotoRecoveryInventory, error) {
	if ctx == nil || v == nil || v.verifier == nil || v.verifier.provider == nil || authority == nil || !request.valid() {
		return PhotoRecoveryInventory{}, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, photoRecoveryInventoryTimeout)
	defer cancel()
	var inventory PhotoRecoveryInventory
	err := authority.WithExclusivePhotoRecovery(ctx, request, func(held context.Context, auth PhotoBundleRecoveryAuthorization) error {
		if err := auth.checkExclusive(held); err != nil {
			return err
		}
		held, stop := context.WithCancel(held)
		defer stop()
		watch := context.AfterFunc(ctx, stop)
		defer watch()
		parts, _, cutoff, err := v.recoveryParts(request, auth)
		if err != nil {
			return err
		}
		first, err := v.readRecoveryInventory(held, auth, parts, cutoff)
		if err != nil {
			return err
		}
		second, err := v.readRecoveryInventory(held, auth, parts, cutoff)
		if err != nil {
			return err
		}
		for i := range first {
			if !first[i].equal(second[i]) {
				return ErrVersionPurgeBlocked
			}
		}
		inventory = PhotoRecoveryInventory{CutoffAt: cutoff.UTC(), Original: second[0].PhotoRecoveryObjectInventory, Processed: second[1].PhotoRecoveryObjectInventory}
		return auth.checkExclusive(held)
	})
	if err != nil {
		return PhotoRecoveryInventory{}, err
	}
	if ctx.Err() != nil || inventory.CutoffAt.IsZero() {
		return PhotoRecoveryInventory{}, ErrDependency
	}
	return inventory, nil
}

func (v *S3PhotoBundleRecoveryVerifier) readRecoveryInventory(ctx context.Context, auth PhotoBundleRecoveryAuthorization,
	parts []photoPurgePart, cutoff time.Time) ([2]photoRecoveryObservedObject, error) {
	var observed [2]photoRecoveryObservedObject
	if err := auth.checkExclusive(ctx); err != nil {
		return observed, err
	}
	if err := v.verifier.provider.ready(ctx); err != nil {
		return observed, err
	}
	root := objectKey(auth.Asset.TenantID, auth.Asset.OwnerID, auth.Asset.ID)
	for i, part := range parts {
		if err := auth.checkExclusive(ctx); err != nil {
			return observed, err
		}
		if err := checkPhotoObjectPaths(ctx, part.store, root, part.asset.ObjectKey); err != nil {
			return observed, err
		}
		if err := part.prepare(ctx, cutoff, false); err != nil {
			return observed, err
		}
		var etag string
		if part.barrier == "" {
			etag = aws.ToString(part.head.ETag)
			if !strongSignatureRecoveryETag.MatchString(etag) {
				return observed, ErrVersionPurgeBlocked
			}
		}
		versions := make([]PhotoRecoveryVersion, 0, len(part.remaining))
		for _, entry := range part.remaining {
			versions = append(versions, PhotoRecoveryVersion{VersionID: entry.VersionID, DeleteMarker: entry.DeleteMarker, LastModified: entry.LastModified})
		}
		sort.Slice(versions, func(a, b int) bool { return versions[a].VersionID < versions[b].VersionID })
		observed[i] = photoRecoveryObservedObject{
			PhotoRecoveryObjectInventory: PhotoRecoveryObjectInventory{CurrentVersionID: aws.ToString(part.head.VersionId), BarrierCurrent: part.barrier != "", Versions: versions},
			etag:                         etag,
		}
	}
	return observed, auth.checkExclusive(ctx)
}
