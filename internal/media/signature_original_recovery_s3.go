package media

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

// SignatureOriginalRecoveryRequest identifies one retained original approval
// and its new recovery approval in the exact pinned restore incident.
type SignatureOriginalRecoveryRequest struct {
	RestoreID             string
	OriginalPendingSHA256 string
	PendingSHA256         string
}

type SignatureOriginalRecoveryAuthorization struct {
	Pin             mediaerasurejournal.RestorePin
	OriginalPending mediaerasurejournal.PendingReceipt
	Pending         mediaerasurejournal.PendingReceipt
	Cutoff          time.Time
	CheckExclusive  func(context.Context) error
}

// SignatureOriginalRecoveryAuthority must authenticate the exact original
// receipt under the pinned incident and the independently protected new PENDING
// approval for that incident. It holds the quarantine and current retention
// approval, proves admitted uploads have drained and establishes exclusive
// managed writer access before running apply. The fence covers uploader,
// ordinary worker, competing recovery, configuration changes and in-flight
// writes, including ambiguous requests after cancellation. It must hold for the
// entire callback. CheckExclusive revalidates the authority before dispatch.
type SignatureOriginalRecoveryAuthority interface {
	WithExclusiveRecovery(ctx context.Context, request SignatureOriginalRecoveryRequest,
		apply func(context.Context, SignatureOriginalRecoveryAuthorization) error) error
}

// S3SignatureOriginalRecoveryBroker has no HTTP or worker entry point. Its
// dedicated role must trust only the independently operated broker. Recovery
// requires the exact policy that denies ordinary writes. The independent
// authority also verifies the drain of requests admitted before that policy.
type S3SignatureOriginalRecoveryBroker struct {
	reader    *S3SignatureOriginalRestoreVerifier
	base      aws.Config
	role      string
	authority SignatureOriginalRecoveryAuthority
}

func NewS3SignatureOriginalRecoveryBroker(ctx context.Context, base aws.Config, cfg S3SignatureOriginalConfig,
	readRoleARN string, sealKey []byte, authority SignatureOriginalRecoveryAuthority, clock func() time.Time) (*S3SignatureOriginalRecoveryBroker, error) {
	if !cfg.RecoveryWritersFenced || cfg.RecoveryRoleARN == "" || authority == nil {
		return nil, ErrInvalidRequest
	}
	if _, err := signatureOriginalBucketPolicy(cfg); err != nil {
		return nil, err
	}
	reader, err := NewS3SignatureOriginalRestoreVerifier(ctx, base, cfg, readRoleARN, sealKey, clock)
	if err != nil {
		return nil, err
	}
	return &S3SignatureOriginalRecoveryBroker{reader: reader, base: base, role: cfg.RecoveryRoleARN, authority: authority}, nil
}

// RecoverSignatureOriginal verifies one exact original, places an authenticated
// empty barrier, and deletes only that original version. Success proves the
// barrier is the sole exact-key version. It does not publish a journal receipt
// or release quarantine. An ambiguous outcome requires fresh exact retry.
func (broker *S3SignatureOriginalRecoveryBroker) RecoverSignatureOriginal(ctx context.Context, request SignatureOriginalRecoveryRequest) (string, error) {
	if ctx == nil || broker == nil || broker.authority == nil ||
		!canonicalSignatureUUID(request.RestoreID) || !validSignaturePurgeDigest(request.OriginalPendingSHA256) ||
		!validSignaturePurgeDigest(request.PendingSHA256) || request.OriginalPendingSHA256 == request.PendingSHA256 {
		return "", ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, versionPurgeTimeout)
	defer cancel()

	var proof string
	err := broker.authority.WithExclusiveRecovery(ctx, request, func(fenced context.Context, auth SignatureOriginalRecoveryAuthorization) error {
		if fenced == nil {
			return ErrInvalidRequest
		}
		fenced, stop := context.WithCancel(fenced)
		defer stop()
		stopWatching := context.AfterFunc(ctx, stop)
		defer stopWatching()
		var err error
		proof, err = broker.recoverAuthorized(fenced, request, auth)
		return err
	})
	if errors.Is(err, ErrInvalidRequest) {
		return "", ErrInvalidRequest
	}
	if errors.Is(err, ErrVersionPurgeBlocked) {
		return "", ErrVersionPurgeBlocked
	}
	if errors.Is(err, ErrPrivateUploadWriteFenceRequired) {
		return "", ErrPrivateUploadWriteFenceRequired
	}
	if ctx.Err() != nil || err != nil || !validSignaturePurgeDigest(proof) {
		return "", ErrDependency
	}
	return proof, nil
}

func (broker *S3SignatureOriginalRecoveryBroker) recoverAuthorized(ctx context.Context, request SignatureOriginalRecoveryRequest,
	auth SignatureOriginalRecoveryAuthorization) (string, error) {
	binding := broker.reader.storage.binding
	original, pending, pin := auth.OriginalPending, auth.Pending, auth.Pin
	anchor := pending.Pending.Anchor
	fingerprint, _ := binding.Fingerprint() // validated by the constructor.
	if anchor.Cohort != mediaerasurejournal.CohortUnusedDeliverySignature || original.Pending.Anchor.Cohort != mediaerasurejournal.CohortUnusedDeliverySignature ||
		!pin.Valid() || pin.RestoreID != request.RestoreID ||
		!original.Valid() || original.SHA256 != request.OriginalPendingSHA256 || !pending.Valid() || pending.SHA256 != request.PendingSHA256 ||
		pending.Pending.ApprovalChangeID == original.Pending.ApprovalChangeID || pending.Pending.PolicyRevision <= original.Pending.PolicyRevision ||
		!pending.Pending.AuthorizedAt.After(original.Pending.AuthorizedAt) ||
		anchor.Scope.TenantID != pin.Scope.TenantID || anchor.Scope.Country != pin.Scope.Country ||
		anchor.Scope.NamespaceID != pin.Scope.NamespaceID || anchor.NamespaceSHA256 != pin.Scope.NamespaceSHA256 ||
		binding.TenantID.String() != pin.Scope.TenantID || binding.Country != pin.Scope.Country ||
		binding.GenerationID.String() != pin.Scope.NamespaceID || fingerprint != pin.Scope.NamespaceSHA256 || auth.Cutoff.IsZero() ||
		!validSignatureOriginalVersionID(anchor.ProviderVersionID) {
		return "", ErrInvalidRequest
	}
	anchorSHA, err := mediaerasurejournal.AnchorDigest(anchor)
	originalAnchorSHA, originalErr := mediaerasurejournal.AnchorDigest(original.Pending.Anchor)
	if err != nil || originalErr != nil || anchorSHA != originalAnchorSHA {
		return "", ErrInvalidRequest
	}
	if err := auth.checkExclusive(ctx); err != nil {
		return "", err
	}
	now := broker.reader.storage.clock()
	cutoff := earliestSignatureTime(auth.Cutoff, pending.Pending.CutoffAt, now)
	if original.Pending.CutoffAt.Before(cutoff) {
		cutoff = original.Pending.CutoffAt
	}
	if now.IsZero() || pending.Pending.AuthorizedAt.After(now) || anchor.LastRetainedAt.After(cutoff) || anchor.UploadExpiresAt.After(now) {
		return "", ErrVersionPurgeBlocked
	}
	key := objectKey(anchor.Scope.TenantID, anchor.Scope.SubjectID, anchor.Scope.AssetID)
	seal := signatureBarrierSeal(broker.reader.sealKey, binding.Bucket, key, anchorSHA)
	state, err := broker.observe(ctx, anchor, key, seal, cutoff)
	if err != nil {
		return "", err
	}
	if state.barrier == "" {
		writer, err := broker.openMutation(ctx, key, anchor.ProviderVersionID, state.etag)
		if err != nil {
			return "", err
		}
		fresh, err := broker.observe(ctx, anchor, key, seal, cutoff)
		if err != nil {
			return "", err
		}
		if fresh != state {
			return "", ErrVersionPurgeBlocked
		}
		if err := auth.checkExclusive(ctx); err != nil {
			return "", err
		}
		barrier, err := putSignatureBarrier(ctx, writer, binding, key, state.etag, seal)
		if err != nil || barrier == anchor.ProviderVersionID {
			return "", ErrDependency
		}
		state, err = broker.observe(ctx, anchor, key, seal, cutoff)
		if err != nil {
			return "", err
		}
		if state.barrier != barrier {
			return "", ErrVersionPurgeBlocked
		}
	}
	if state.hasOriginal {
		writer, err := broker.openMutation(ctx, key, anchor.ProviderVersionID, "")
		if err != nil {
			return "", err
		}
		fresh, err := broker.observe(ctx, anchor, key, seal, cutoff)
		if err != nil {
			return "", err
		}
		if fresh != state {
			return "", ErrVersionPurgeBlocked
		}
		if err := auth.checkExclusive(ctx); err != nil {
			return "", err
		}
		objects := S3Adapter{client: signaturePurgeOwnerClient{client: writer, owner: aws.String(binding.AccountID)}, bucket: binding.Bucket}
		if err := objects.deleteListedVersion(ctx, key, ObjectVersionEntry{VersionID: anchor.ProviderVersionID}); err != nil {
			return "", err
		}
		fresh, err = broker.observe(ctx, anchor, key, seal, cutoff)
		if err != nil {
			return "", err
		}
		if fresh.barrier != state.barrier || fresh.hasOriginal {
			return "", ErrVersionPurgeBlocked
		}
	}
	if err := auth.checkExclusive(ctx); err != nil {
		return "", err
	}
	return signaturePurgeProof(anchorSHA, pending.SHA256, state.barrier), nil
}

func (auth SignatureOriginalRecoveryAuthorization) checkExclusive(ctx context.Context) error {
	if ctx.Err() != nil || auth.CheckExclusive == nil || auth.CheckExclusive(ctx) != nil || ctx.Err() != nil {
		return ErrPrivateUploadWriteFenceRequired
	}
	return nil
}

type signatureRecoveryObservation struct {
	barrier, etag string
	hasOriginal   bool
}

func (broker *S3SignatureOriginalRecoveryBroker) observe(ctx context.Context, anchor mediaerasurejournal.Anchor,
	key, seal string, cutoff time.Time) (signatureRecoveryObservation, error) {
	var state signatureRecoveryObservation
	if err := broker.reader.storage.Ready(ctx); err != nil {
		return state, err
	}
	objects := broker.reader.objects
	asset := Asset{ID: anchor.Scope.AssetID, TenantID: anchor.Scope.TenantID, OwnerID: anchor.Scope.SubjectID, Country: anchor.Scope.Country,
		ObjectKey: key, SHA256: anchor.ProviderSHA256, ContentType: "image/png"}
	inventory, err := signaturePurgeInventory(ctx, objects, asset)
	if err != nil {
		return state, err
	}
	head, err := headSignatureOriginal(ctx, objects, key)
	if err != nil {
		return state, err
	}
	if *head.VersionId != anchor.ProviderVersionID {
		if !validSignaturePurgeBarrier(head, seal) {
			return state, ErrVersionPurgeBlocked
		}
		state.barrier = *head.VersionId
	} else {
		state.etag = aws.ToString(head.ETag)
		if !strongSignatureRecoveryETag.MatchString(state.etag) {
			return state, ErrVersionPurgeBlocked
		}
	}

	var barrierFound bool
	for _, entry := range inventory {
		if entry.DeleteMarker || entry.LastModified.IsZero() {
			return state, ErrVersionPurgeBlocked
		}
		switch {
		case entry.VersionID == state.barrier && !barrierFound:
			barrierFound = true
		case entry.VersionID == anchor.ProviderVersionID && !state.hasOriginal:
			if entry.LastModified.After(cutoff) {
				return state, ErrVersionPurgeBlocked
			}
			original := head
			if state.barrier != "" {
				original, err = objects.client.HeadObject(ctx, &s3.HeadObjectInput{
					Bucket: aws.String(objects.bucket), Key: aws.String(key), VersionId: aws.String(entry.VersionID), ChecksumMode: types.ChecksumModeEnabled,
				}, purgeNoRetry)
			}
			if original != nil {
				asset.SizeBytes = aws.ToInt64(original.ContentLength)
			}
			metadata := ObjectMetadata{ContentType: asset.ContentType, SizeBytes: asset.SizeBytes, SHA256: asset.SHA256}
			if err != nil || original == nil || aws.ToString(original.VersionId) != entry.VersionID ||
				!validMetadata(metadata, PurposeDeliverySignature) || !matchesSignaturePurgeAnchor(asset, original) {
				return state, ErrVersionPurgeBlocked
			}
			if err := objects.checkVersionProtection(ctx, key, []ObjectVersionEntry{entry}); err != nil {
				return state, err
			}
			state.hasOriginal = true
		default:
			return state, ErrVersionPurgeBlocked
		}
	}
	if (state.barrier == "" && !state.hasOriginal) || (state.barrier != "" && !barrierFound) {
		return state, ErrVersionPurgeBlocked
	}
	return state, nil
}

func (broker *S3SignatureOriginalRecoveryBroker) openMutation(ctx context.Context, key, version, etag string) (*s3.Client, error) {
	binding := broker.reader.storage.binding
	policy, session, err := signatureRecoverySessionPolicy(binding, key, version, etag)
	if err != nil {
		return nil, err
	}
	cfg, err := signatureScopedRolePolicyConfig(ctx, broker.base, binding, broker.role, session, policy)
	if err != nil {
		return nil, err
	}
	return boundSignatureOriginalClient(s3.NewFromConfig(cfg), binding)
}

var strongSignatureRecoveryETag = regexp.MustCompile(`^"[0-9A-Za-z-]{1,128}"$`)
var signatureRecoveryPolicyVersion = regexp.MustCompile(`^[A-Za-z0-9+._=/-]+$`)

type signatureRecoveryPolicyStatement struct {
	Effect    string                       `json:"Effect"`
	Action    string                       `json:"Action"`
	Resource  string                       `json:"Resource"`
	Condition map[string]map[string]string `json:"Condition"`
}

// IAM condition enforcement must also be verified in the managed deployment.
// The broker independently derives and enforces the exact request parameters.
func signatureRecoverySessionPolicy(binding SignatureOriginalBinding, key, version, etag string) (string, string, error) {
	parts := strings.Split(key, "/")
	if len(parts) != 6 || parts[0] != "tenants" || parts[1] != binding.TenantID.String() || parts[2] != "owners" ||
		!canonicalSignatureUUID(parts[3]) || parts[4] != "media" || !canonicalSignatureUUID(parts[5]) ||
		!validSignatureOriginalVersionID(version) || !signatureRecoveryPolicyVersion.MatchString(version) ||
		(etag != "" && !strongSignatureRecoveryETag.MatchString(etag)) {
		return "", "", ErrInvalidRequest
	}
	statement := signatureRecoveryPolicyStatement{
		Effect: "Allow", Action: "s3:DeleteObjectVersion", Resource: "arn:" + binding.Partition + ":s3:::" + binding.Bucket + "/" + key,
		Condition: map[string]map[string]string{"StringEquals": {"s3:VersionId": version}},
	}
	session := "planext4u-signature-recovery-delete"
	if etag != "" {
		session = "planext4u-signature-recovery-put"
		statement.Action = "s3:PutObject"
		statement.Condition = map[string]map[string]string{"StringEquals": {"s3:if-match": etag}}
	}
	policy, err := json.Marshal(struct {
		Version   string                             `json:"Version"`
		Statement []signatureRecoveryPolicyStatement `json:"Statement"`
	}{"2012-10-17", []signatureRecoveryPolicyStatement{statement}})
	if err != nil || len(policy) > 2048 {
		return "", "", ErrInvalidRequest
	}
	return string(policy), session, nil
}
