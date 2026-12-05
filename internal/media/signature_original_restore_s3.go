package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

const signatureRestoreRoleSession = "planext4u-signature-original-restore"

// S3SignatureOriginalRestoreVerifier uses a distinct read-only role to verify
// that an authenticated empty barrier is current and is the sole version
// at the exact original key described by an independently pinned receipt.
type S3SignatureOriginalRestoreVerifier struct {
	storage *S3SignatureOriginalStorage
	objects *S3Adapter
	sealKey []byte
}

func NewS3SignatureOriginalRestoreVerifier(ctx context.Context, base aws.Config, cfg S3SignatureOriginalConfig,
	readRoleARN string, sealKey []byte, clock func() time.Time) (*S3SignatureOriginalRestoreVerifier, error) {
	if ctx == nil || clock == nil || base.Region != cfg.Binding.Region || len(sealKey) < 32 || len(sealKey) > 64 ||
		!barrierRoleARN.MatchString(readRoleARN) || readRoleARN == cfg.UploadRoleARN || readRoleARN == cfg.WorkerRoleARN || readRoleARN == cfg.RecoveryRoleARN ||
		!strings.HasPrefix(readRoleARN, "arn:"+cfg.Binding.Partition+":iam::"+cfg.Binding.AccountID+":role/") {
		return nil, ErrInvalidRequest
	}
	if _, err := cfg.Binding.Fingerprint(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	reader, err := signatureScopedRoleConfig(ctx, base, cfg.Binding, readRoleARN, signatureRestoreRoleSession)
	if err != nil {
		return nil, err
	}
	storage, err := NewS3SignatureOriginalStorage(ctx, s3.NewFromConfig(reader), cfg, clock)
	if err != nil {
		return nil, err
	}
	objects := &S3Adapter{client: signaturePurgeOwnerClient{client: storage.client, owner: aws.String(cfg.Binding.AccountID)},
		bucket: cfg.Binding.Bucket, clock: clock}
	return &S3SignatureOriginalRestoreVerifier{storage: storage, objects: objects, sealKey: append([]byte(nil), sealKey...)}, nil
}

func (verifier *S3SignatureOriginalRestoreVerifier) VerifySignatureOriginalRestore(ctx context.Context,
	status mediaerasurejournal.Status) (string, time.Time, error) {
	if status.Verified == nil || !validSignaturePurgeDigest(status.Verified.SHA256) ||
		!validSignaturePurgeDigest(status.Verified.Verified.ProofSHA256) {
		return "", time.Time{}, ErrInvalidRequest
	}
	pending, verified := status.Pending.Pending, status.Verified.Verified
	if verified.Lookup != pending.Lookup() || verified.PendingSHA256 != status.Pending.SHA256 ||
		verified.ObservedAt.IsZero() || verified.ObservedAt.Before(pending.AuthorizedAt) {
		return "", time.Time{}, ErrInvalidRequest
	}
	observation, err := verifier.observeOriginalBarrier(ctx, status.Pending, verified.ObservedAt, verified.ProofSHA256)
	if err != nil {
		return "", time.Time{}, err
	}
	proof := sha256.Sum256([]byte("P4U_SIGNATURE_ORIGINAL_RESTORE_PROOF_V1\n" + observation.anchorSHA + "\n" + status.Verified.SHA256 + "\n" + observation.version))
	return hex.EncodeToString(proof[:]), observation.at, nil
}

// VerifyPendingSignatureOriginalRestore recovers evidence of an already
// completed provider purge. The caller must independently authenticate the
// exact pending receipt and fence the incident before requesting observation.
// This method neither mutates the provider nor publishes the returned receipt.
func (verifier *S3SignatureOriginalRestoreVerifier) VerifyPendingSignatureOriginalRestore(ctx context.Context,
	pending mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error) {
	observation, err := verifier.observeOriginalBarrier(ctx, pending, pending.Pending.AuthorizedAt, "")
	if err != nil {
		return mediaerasurejournal.Verified{}, err
	}
	return mediaerasurejournal.Verified{
		Lookup: pending.Pending.Lookup(), PendingSHA256: pending.SHA256, ObservedAt: observation.at,
		ProofSHA256: signaturePurgeProof(observation.anchorSHA, pending.SHA256, observation.version),
	}, nil
}

type signatureBarrierObservation struct {
	anchorSHA string
	version   string
	at        time.Time
}

func (verifier *S3SignatureOriginalRestoreVerifier) observeOriginalBarrier(ctx context.Context,
	pending mediaerasurejournal.PendingReceipt, earliest time.Time, retainedProof string) (signatureBarrierObservation, error) {
	if ctx == nil || verifier == nil || verifier.storage == nil || !pending.Valid() {
		return signatureBarrierObservation{}, ErrInvalidRequest
	}
	anchor, binding := pending.Pending.Anchor, verifier.storage.binding
	anchorDigest, err := mediaerasurejournal.AnchorDigest(anchor)
	bindingDigest, _ := binding.Fingerprint() // validated at construction
	if err != nil || anchor.Cohort != mediaerasurejournal.CohortUnusedDeliverySignature || anchor.Scope.TenantID != binding.TenantID.String() || anchor.Scope.Country != binding.Country ||
		anchor.Scope.NamespaceID != binding.GenerationID.String() || anchor.NamespaceSHA256 != bindingDigest {
		return signatureBarrierObservation{}, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, versionPurgeTimeout)
	defer cancel()
	if err := verifier.storage.Ready(ctx); err != nil {
		return signatureBarrierObservation{}, ErrDependency
	}
	asset := Asset{ID: anchor.Scope.AssetID, TenantID: anchor.Scope.TenantID, Country: anchor.Scope.Country,
		OwnerID: anchor.Scope.SubjectID, ResourceID: anchor.ResourceID, Purpose: PurposeDeliverySignature,
		ObjectKey: objectKey(anchor.Scope.TenantID, anchor.Scope.SubjectID, anchor.Scope.AssetID), SHA256: anchor.ProviderSHA256}
	head, err := headSignatureOriginal(ctx, verifier.objects, asset.ObjectKey)
	if err != nil {
		return signatureBarrierObservation{}, err
	}
	barrier := aws.ToString(head.VersionId)
	seal := signatureBarrierSeal(verifier.sealKey, binding.Bucket, asset.ObjectKey, anchorDigest)
	if barrier == anchor.ProviderVersionID || !validSignaturePurgeBarrier(head, seal) ||
		(retainedProof != "" && signaturePurgeProof(anchorDigest, pending.SHA256, barrier) != retainedProof) {
		return signatureBarrierObservation{}, ErrVersionPurgeBlocked
	}
	if _, err := verifySignatureBarrier(ctx, verifier.objects, asset, barrier, seal, nil); err != nil {
		return signatureBarrierObservation{}, err
	}
	observed := verifier.storage.clock().UTC()
	if ctx.Err() != nil || observed.IsZero() || observed.Year() > 9999 || observed.Before(earliest) {
		return signatureBarrierObservation{}, ErrDependency
	}
	return signatureBarrierObservation{anchorSHA: anchorDigest, version: barrier, at: observed}, nil
}
