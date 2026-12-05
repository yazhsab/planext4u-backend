package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

// S3DeliveryPhotoRestoreVerifier observes both namespaces using a separate
// reader role. It cannot publish receipts or perform provider mutations.
type S3DeliveryPhotoRestoreVerifier struct {
	provider *deliveryPhotoProvider
	sealKey  []byte
}

func NewS3DeliveryPhotoRestoreVerifier(ctx context.Context, base aws.Config, binding DeliveryPhotoStorageBinding,
	readRoleARN string, sealKey []byte, clock func() time.Time) (*S3DeliveryPhotoRestoreVerifier, error) {
	if ctx == nil || len(sealKey) < 32 || len(sealKey) > 64 || !binding.validRole(readRoleARN) ||
		readRoleARN == binding.UploadRoleARN || readRoleARN == binding.ProcessorRoleARN || readRoleARN == binding.ErasureRoleARN {
		return nil, ErrInvalidRequest
	}
	provider, err := newDeliveryPhotoProvider(ctx, base, binding, readRoleARN, photoRestoreRoleSession, clock)
	if err != nil {
		return nil, err
	}
	return &S3DeliveryPhotoRestoreVerifier{provider: provider, sealKey: append([]byte(nil), sealKey...)}, nil
}

func (v *S3DeliveryPhotoRestoreVerifier) VerifyPhotoBundleRestore(ctx context.Context,
	status mediaerasurejournal.Status) (string, time.Time, error) {
	if !status.Pending.Valid() || status.Verified == nil || !status.Verified.Valid() ||
		status.Verified.Verified.Lookup != status.Pending.Pending.Lookup() ||
		status.Verified.Verified.PendingSHA256 != status.Pending.SHA256 ||
		status.Verified.Verified.ObservedAt.Before(status.Pending.Pending.AuthorizedAt) {
		return "", time.Time{}, ErrInvalidRequest
	}
	observation, err := v.observeBundle(ctx, status.Pending, status.Verified.Verified.ObservedAt, status.Verified.Verified.ProofSHA256)
	if err != nil {
		return "", time.Time{}, err
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{"P4U_DELIVERY_PHOTO_RESTORE_PROOF_V1", observation.anchorSHA,
		status.Verified.SHA256, observation.original, observation.processed}, "\n")))
	return hex.EncodeToString(sum[:]), observation.at, nil
}

// VerifyPendingPhotoBundleRestore recovers an observation after a completed
// purge whose VERIFIED response was lost. The caller must independently pin
// the exact receipt and fence the restore incident before observing it.
func (v *S3DeliveryPhotoRestoreVerifier) VerifyPendingPhotoBundleRestore(ctx context.Context,
	pending mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error) {
	observation, err := v.observeBundle(ctx, pending, pending.Pending.AuthorizedAt, "")
	if err != nil {
		return mediaerasurejournal.Verified{}, err
	}
	return mediaerasurejournal.Verified{Lookup: pending.Pending.Lookup(), PendingSHA256: pending.SHA256, ObservedAt: observation.at,
		ProofSHA256: photoPurgeProof(observation.anchorSHA, pending.SHA256, observation.original, observation.processed)}, nil
}

type photoBundleObservation struct {
	anchorSHA, original, processed string
	at                             time.Time
}

func (v *S3DeliveryPhotoRestoreVerifier) observeBundle(ctx context.Context, pending mediaerasurejournal.PendingReceipt,
	earliest time.Time, retainedProof string) (photoBundleObservation, error) {
	if ctx == nil || v == nil || v.provider == nil || !pending.Valid() {
		return photoBundleObservation{}, ErrInvalidRequest
	}
	anchor := pending.Pending.Anchor
	asset := Asset{ID: anchor.Scope.AssetID, TenantID: anchor.Scope.TenantID, Country: anchor.Scope.Country,
		OwnerID: anchor.Scope.SubjectID, ResourceID: anchor.ResourceID, Purpose: PurposeDeliveryPhoto,
		ObjectKey: objectKey(anchor.Scope.TenantID, anchor.Scope.SubjectID, anchor.Scope.AssetID) + "/" + PrivateProcessingVersion + "/" + anchor.ProviderSHA256,
		SHA256:    anchor.PhotoBundle.DerivedSHA256, ProcessingSourceSHA256: anchor.ProviderSHA256, PrivateProcessingVersion: anchor.PhotoBundle.ProcessingVersion}
	parts, anchorSHA, err := v.provider.parts(anchor, asset)
	if err != nil {
		return photoBundleObservation{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, versionPurgeTimeout)
	defer cancel()
	if err := v.provider.ready(ctx); err != nil {
		return photoBundleObservation{}, err
	}
	root := objectKey(anchor.Scope.TenantID, anchor.Scope.SubjectID, anchor.Scope.AssetID)
	for i := range parts {
		part := &parts[i]
		if err := checkPhotoObjectPaths(ctx, part.store, root, part.asset.ObjectKey); err != nil {
			return photoBundleObservation{}, err
		}
		head, err := headSignatureOriginal(ctx, part.store, part.asset.ObjectKey)
		if err != nil {
			return photoBundleObservation{}, err
		}
		part.barrier = aws.ToString(head.VersionId)
		part.seal = photoBarrierSeal(v.sealKey, v.provider.binding, part.store.bucket, part.asset.ObjectKey, anchorSHA)
		if part.barrier == part.version || !validSignaturePurgeBarrier(head, part.seal) {
			return photoBundleObservation{}, ErrVersionPurgeBlocked
		}
	}
	proof := photoPurgeProof(anchorSHA, pending.SHA256, parts[0].barrier, parts[1].barrier)
	if retainedProof != "" && proof != retainedProof {
		return photoBundleObservation{}, ErrVersionPurgeBlocked
	}
	// Both keys must contain only their authenticated barriers. An old version
	// restored into either bucket prevents admission of the whole bundle.
	if err := verifyPhotoParts(ctx, parts); err != nil {
		return photoBundleObservation{}, err
	}
	observed := v.provider.clock().UTC()
	if ctx.Err() != nil || observed.IsZero() || observed.Year() < 1 || observed.Year() > 9999 || observed.Before(earliest) {
		return photoBundleObservation{}, ErrDependency
	}
	return photoBundleObservation{anchorSHA: anchorSHA, original: parts[0].barrier, processed: parts[1].barrier, at: observed}, nil
}
