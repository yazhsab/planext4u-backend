//go:build linux || darwin

package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// RecoverHistoricalPhotoBundle applies only the separately approved historical
// inventory. Both authenticated barriers must be current before any version
// deletion. Ambiguous replies can be retried against the same approval.
func (b *S3PhotoBundleRecoveryBroker) RecoverHistoricalPhotoBundle(ctx context.Context, request PhotoBundleRecoveryRequest) (string, error) {
	if ctx == nil || b == nil || b.reader == nil || b.reader.verifier == nil || b.reader.verifier.provider == nil || b.authority == nil || !request.valid() {
		return "", ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var proof string
	err := b.authority.WithExclusivePhotoRecovery(ctx, request, func(held context.Context, auth PhotoBundleRecoveryAuthorization) error {
		if auth.Historical == nil || !validSignaturePurgeDigest(auth.Historical.SHA256) {
			return ErrVersionPurgeBlocked
		}
		if err := auth.checkExclusive(held); err != nil {
			return err
		}
		held, stop := context.WithCancel(held)
		defer stop()
		watch := context.AfterFunc(ctx, stop)
		defer watch()
		var err error
		proof, err = b.recoverHistoricalAuthorized(held, request, auth)
		return err
	})
	if err != nil {
		return "", err
	}
	if ctx.Err() != nil || !validSignaturePurgeDigest(proof) {
		return "", ErrDependency
	}
	return proof, nil
}

func (b *S3PhotoBundleRecoveryBroker) recoverHistoricalAuthorized(ctx context.Context, request PhotoBundleRecoveryRequest,
	auth PhotoBundleRecoveryAuthorization) (string, error) {
	parts, anchor, cutoff, err := b.reader.recoveryParts(request, auth)
	if err != nil {
		return "", err
	}
	binding := b.reader.verifier.provider.binding
	inventory := auth.Historical.Inventory
	if inventory.CutoffAt.IsZero() || inventory.CutoffAt != inventory.CutoffAt.UTC() {
		return "", ErrInvalidRequest
	}
	if inventory.CutoffAt.Before(cutoff) {
		cutoff = inventory.CutoffAt
	}
	reviewed := [2]PhotoRecoveryObjectInventory{inventory.Original, inventory.Processed}
	if !validHistoricalPhotoInventory(binding, parts, reviewed, cutoff) {
		return "", ErrVersionPurgeBlocked
	}
	observe := func() ([2]photoRecoveryObservedObject, error) {
		return b.reader.readRecoveryInventory(ctx, auth, parts, cutoff)
	}
	states, err := observe()
	if err != nil {
		return "", err
	}
	if !matchesHistoricalPhotoInventory(reviewed, states) {
		return "", ErrVersionPurgeBlocked
	}
	for i, state := range states {
		for _, item := range state.Versions {
			if !item.DeleteMarker && item.VersionID != parts[i].version {
				if err := checkHistoricalPhotoPayload(ctx, auth, parts[i], item.VersionID); err != nil {
					return "", err
				}
			}
		}
	}
	recheck := func(expected [2]photoRecoveryObservedObject) error {
		fresh, err := observe()
		if err != nil {
			return err
		}
		if !fresh[0].equal(expected[0]) || !fresh[1].equal(expected[1]) {
			return ErrVersionPurgeBlocked
		}
		return auth.checkExclusive(ctx)
	}
	for i, state := range states {
		if state.BarrierCurrent {
			continue
		}
		part := parts[i]
		writer, err := b.openMutation(ctx, auth, part, state.etag)
		if err != nil {
			return "", err
		}
		if err := recheck(states); err != nil {
			return "", err
		}
		mutation := &deliveryPhotoProvider{client: writer, binding: binding}
		barrier, err := mutation.putBarrier(ctx, part.asset.ObjectKey, part.store.bucket, state.etag, part.seal)
		if err != nil {
			return "", err
		}
		if historicalVersionIndex(reviewed[i].Versions, barrier) >= 0 {
			return "", ErrVersionPurgeBlocked
		}
		states[i].CurrentVersionID, states[i].BarrierCurrent, states[i].etag = barrier, true, ""
		if err := recheck(states); err != nil {
			return "", err
		}
	}
	if !states[0].BarrierCurrent || !states[1].BarrierCurrent {
		return "", ErrVersionPurgeBlocked
	}
	// Remove all payloads before touching historical markers. The latest
	// authenticated barrier is never part of the version-scoped delete set.
	for _, marker := range []bool{false, true} {
		for i, inventory := range reviewed {
			for _, item := range inventory.Versions {
				if item.DeleteMarker != marker {
					continue
				}
				index := historicalVersionIndex(states[i].Versions, item.VersionID)
				if index < 0 {
					continue
				}
				part := parts[i]
				part.version = item.VersionID
				writer, err := b.openMutation(ctx, auth, part, "")
				if err != nil {
					return "", err
				}
				if err := recheck(states); err != nil {
					return "", err
				}
				objects := S3Adapter{bucket: part.store.bucket, client: signaturePurgeOwnerClient{client: writer, owner: aws.String(binding.AccountID)}}
				if err := objects.deleteListedVersion(ctx, part.asset.ObjectKey, ObjectVersionEntry{VersionID: item.VersionID, DeleteMarker: item.DeleteMarker}); err != nil {
					return "", err
				}
				states[i].Versions = slices.Delete(states[i].Versions, index, index+1)
				if err := recheck(states); err != nil {
					return "", err
				}
			}
		}
	}
	if len(states[0].Versions) != 0 || len(states[1].Versions) != 0 {
		return "", ErrVersionPurgeBlocked
	}
	if err := recheck(states); err != nil {
		return "", err
	}
	baseProof := photoPurgeProof(anchor, auth.Pending.SHA256, states[0].CurrentVersionID, states[1].CurrentVersionID)
	sum := sha256.Sum256([]byte("P4U_DELIVERY_PHOTO_HISTORICAL_ERASURE_PROOF_V1\n" + auth.Historical.SHA256 + "\n" + baseProof))
	return hex.EncodeToString(sum[:]), nil
}

func validHistoricalPhotoInventory(binding DeliveryPhotoStorageBinding, parts []photoPurgePart,
	reviewed [2]PhotoRecoveryObjectInventory, cutoff time.Time) bool {
	hasHistory := false
	for i, inventory := range reviewed {
		part := parts[i]
		if !validSignatureOriginalVersionID(inventory.CurrentVersionID) || inventory.Versions == nil ||
			len(inventory.Versions) > versionInventoryPageSize*versionInventoryMaxPages {
			return false
		}
		currentIndex := historicalVersionIndex(inventory.Versions, inventory.CurrentVersionID)
		if inventory.BarrierCurrent {
			if currentIndex >= 0 || inventory.CurrentVersionID == part.version {
				return false
			}
		} else if inventory.CurrentVersionID != part.version || currentIndex < 0 || inventory.Versions[currentIndex].DeleteMarker {
			return false
		}
		for n, item := range inventory.Versions {
			if item.LastModified.IsZero() || item.LastModified != item.LastModified.UTC() || item.LastModified.After(cutoff) ||
				(n > 0 && inventory.Versions[n-1].VersionID >= item.VersionID) ||
				(item.VersionID == part.version && item.DeleteMarker) {
				return false
			}
			if _, _, err := photoRecoverySessionPolicy(binding, part.store.bucket, part.asset.ObjectKey, item.VersionID, ""); err != nil {
				return false
			}
			hasHistory = hasHistory || item.VersionID != part.version
		}
	}
	return hasHistory
}

func matchesHistoricalPhotoInventory(reviewed [2]PhotoRecoveryObjectInventory, states [2]photoRecoveryObservedObject) bool {
	bothFenced := states[0].BarrierCurrent && states[1].BarrierCurrent
	for i, state := range states {
		approved := reviewed[i]
		if (approved.BarrierCurrent && (!state.BarrierCurrent || state.CurrentVersionID != approved.CurrentVersionID)) ||
			(!state.BarrierCurrent && state.CurrentVersionID != approved.CurrentVersionID) ||
			(state.BarrierCurrent && historicalVersionIndex(approved.Versions, state.CurrentVersionID) >= 0) ||
			(!bothFenced && !slices.Equal(approved.Versions, state.Versions)) {
			return false
		}
		for _, item := range state.Versions {
			index := historicalVersionIndex(approved.Versions, item.VersionID)
			if index < 0 || approved.Versions[index] != item {
				return false
			}
		}
	}
	return true
}

func historicalVersionIndex(versions []PhotoRecoveryVersion, id string) int {
	index, found := slices.BinarySearchFunc(versions, id, func(item PhotoRecoveryVersion, id string) int {
		return strings.Compare(item.VersionID, id)
	})
	if !found {
		return -1
	}
	return index
}

func checkHistoricalPhotoPayload(ctx context.Context, auth PhotoBundleRecoveryAuthorization, part photoPurgePart, version string) error {
	if err := auth.checkExclusive(ctx); err != nil {
		return err
	}
	head, err := part.store.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(part.store.bucket), Key: aws.String(part.asset.ObjectKey), VersionId: aws.String(version)}, purgeNoRetry)
	if err != nil || head == nil || aws.ToString(head.VersionId) != version || aws.ToBool(head.DeleteMarker) ||
		head.Metadata[barrierMetadataKey] != "" || aws.ToString(head.ContentType) == barrierContentType {
		return ErrVersionPurgeBlocked
	}
	return auth.checkExclusive(ctx)
}
