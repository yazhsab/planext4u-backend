//go:build linux || darwin

package media

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

// S3PhotoBundleRecoveryBroker is operated separately from ordinary Media workers.
// It can replace either exact approved photo version with its authenticated empty
// barrier and delete only that version. Unknown historical versions require a
// separately governed inventory; they cannot inherit authority from this receipt.
type S3PhotoBundleRecoveryBroker struct {
	reader    *S3PhotoBundleRecoveryVerifier
	base      aws.Config
	role      string
	authority PhotoBundleRecoveryAuthority
}

func NewS3PhotoBundleRecoveryBroker(ctx context.Context, base aws.Config, cfg S3PhotoBundleRecoveryConfig,
	readRoleARN string, sealKey []byte, authority PhotoBundleRecoveryAuthority, clock func() time.Time) (*S3PhotoBundleRecoveryBroker, error) {
	if authority == nil {
		return nil, ErrInvalidRequest
	}
	reader, err := NewS3PhotoBundleRecoveryVerifier(ctx, base, cfg, readRoleARN, sealKey, clock)
	if err != nil {
		return nil, err
	}
	return &S3PhotoBundleRecoveryBroker{reader: reader, base: base, role: cfg.RecoveryRoleARN, authority: authority}, nil
}

// RecoverPhotoBundle requires an independently authenticated prior receipt and
// fresh protected approval. Both namespaces are preflighted before any mutation.
// It publishes no receipt and never releases quarantine. Ambiguous requests stay
// fenced until independently drained, even after the callback or caller ends.
func (b *S3PhotoBundleRecoveryBroker) RecoverPhotoBundle(ctx context.Context, request PhotoBundleRecoveryRequest) (string, error) {
	if ctx == nil || b == nil || b.reader == nil || b.reader.verifier == nil || b.reader.verifier.provider == nil || b.authority == nil || !request.valid() {
		return "", ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, versionPurgeTimeout)
	defer cancel()
	var proof string
	err := b.authority.WithExclusivePhotoRecovery(ctx, request, func(held context.Context, auth PhotoBundleRecoveryAuthorization) error {
		if held == nil {
			return ErrInvalidRequest
		}
		held, stop := context.WithCancel(held)
		defer stop()
		watch := context.AfterFunc(ctx, stop)
		defer watch()
		var err error
		proof, err = b.recoverAuthorized(held, request, auth)
		return err
	})
	for _, expected := range []error{ErrInvalidRequest, ErrVersionPurgeBlocked, ErrPrivateUploadWriteFenceRequired} {
		if errors.Is(err, expected) {
			return "", expected
		}
	}
	if err != nil || ctx.Err() != nil || !validSignaturePurgeDigest(proof) {
		return "", ErrDependency
	}
	return proof, nil
}

func (b *S3PhotoBundleRecoveryBroker) recoverAuthorized(ctx context.Context, request PhotoBundleRecoveryRequest, auth PhotoBundleRecoveryAuthorization) (string, error) {
	p := b.reader.verifier.provider
	parts, anchorSHA, cutoff, err := b.reader.recoveryParts(request, auth)
	if err != nil {
		return "", err
	}
	states, err := b.observe(ctx, auth, parts, cutoff)
	if err != nil {
		return "", err
	}
	// Install both barriers before the first deletion. A completed older attempt
	// can leave either barrier or payload missing; exact retries reuse its seals.
	for i := range states {
		if states[i].barrier != "" {
			continue
		}
		writer, err := b.openMutation(ctx, auth, parts[i], states[i].etag)
		if err != nil {
			return "", err
		}
		if err := b.recheck(ctx, auth, parts, cutoff, states); err != nil {
			return "", err
		}
		mutation := &deliveryPhotoProvider{client: writer, binding: p.binding}
		barrier, err := mutation.putBarrier(ctx, parts[i].asset.ObjectKey, parts[i].store.bucket, states[i].etag, parts[i].seal)
		if err != nil || barrier == parts[i].version {
			return "", ErrDependency
		}
		expected := states
		expected[i].barrier, expected[i].etag = barrier, ""
		fresh, err := b.observe(ctx, auth, parts, cutoff)
		if err != nil {
			return "", err
		}
		if fresh != expected {
			return "", ErrVersionPurgeBlocked
		}
		states = fresh
	}
	for i := range states {
		if !states[i].hasPayload {
			continue
		}
		writer, err := b.openMutation(ctx, auth, parts[i], "")
		if err != nil {
			return "", err
		}
		if err := b.recheck(ctx, auth, parts, cutoff, states); err != nil {
			return "", err
		}
		objects := S3Adapter{bucket: parts[i].store.bucket, client: signaturePurgeOwnerClient{client: writer, owner: aws.String(p.binding.AccountID)}}
		if err := objects.deleteListedVersion(ctx, parts[i].asset.ObjectKey, ObjectVersionEntry{VersionID: parts[i].version}); err != nil {
			return "", err
		}
		expected := states
		expected[i].hasPayload = false
		fresh, err := b.observe(ctx, auth, parts, cutoff)
		if err != nil {
			return "", err
		}
		if fresh != expected {
			return "", ErrVersionPurgeBlocked
		}
		states = fresh
	}
	if err := b.recheck(ctx, auth, parts, cutoff, states); err != nil {
		return "", err
	}
	if states[0].hasPayload || states[1].hasPayload || states[0].barrier == "" || states[1].barrier == "" {
		return "", ErrVersionPurgeBlocked
	}
	return photoPurgeProof(anchorSHA, auth.Pending.SHA256, states[0].barrier, states[1].barrier), nil
}

func (v *S3PhotoBundleRecoveryVerifier) recoveryParts(request PhotoBundleRecoveryRequest, auth PhotoBundleRecoveryAuthorization) ([]photoPurgePart, string, time.Time, error) {
	p := v.verifier.provider
	prior, pending, pin := auth.OriginalPending, auth.Pending, auth.Pin
	anchor := pending.Pending.Anchor
	fingerprint, _ := p.binding.Fingerprint()
	if !pin.Valid() || pin.Scope.Country != "IN" || pin.RestoreID != request.RestoreID ||
		!prior.Valid() || !pending.Valid() || prior.SHA256 != request.OriginalPendingSHA256 || pending.SHA256 != request.PendingSHA256 ||
		prior.Pending.Anchor.Cohort != mediaerasurejournal.CohortUnusedDeliveryPhoto || anchor.Cohort != mediaerasurejournal.CohortUnusedDeliveryPhoto ||
		prior.Pending.Anchor != anchor || pending.Pending.ApprovalChangeID == prior.Pending.ApprovalChangeID ||
		pending.Pending.PolicyRevision <= prior.Pending.PolicyRevision || !pending.Pending.AuthorizedAt.After(prior.Pending.AuthorizedAt) ||
		pending.Pending.CutoffAt.After(prior.Pending.CutoffAt) || auth.Cutoff.IsZero() || !photoPurgeAsset(auth.Asset) ||
		pin.Scope.TenantID != p.binding.TenantID.String() || pin.Scope.NamespaceID != p.binding.GenerationID.String() || pin.Scope.NamespaceSHA256 != fingerprint ||
		anchor.Scope.TenantID != pin.Scope.TenantID || anchor.Scope.Country != pin.Scope.Country || anchor.Scope.NamespaceID != pin.Scope.NamespaceID || anchor.NamespaceSHA256 != pin.Scope.NamespaceSHA256 ||
		!validMetadata(auth.OriginalMetadata, PurposeDeliveryPhoto) || auth.OriginalMetadata.SHA256 != anchor.ProviderSHA256 ||
		!auth.Asset.UploadExpiresAt.Equal(anchor.UploadExpiresAt) || anchor.LastRetainedAt.Before(*auth.Asset.ReadyAt) || anchor.LastRetainedAt.Before(*auth.Asset.ProcessedAt) {
		return nil, "", time.Time{}, ErrInvalidRequest
	}
	parts, anchorSHA, err := p.parts(anchor, auth.Asset)
	if err != nil {
		return nil, "", time.Time{}, err
	}
	parts[0].asset.ContentType, parts[0].asset.SizeBytes, parts[0].exactMetadata = auth.OriginalMetadata.ContentType, auth.OriginalMetadata.SizeBytes, true
	for i := range parts {
		parts[i].seal = photoBarrierSeal(v.verifier.sealKey, p.binding, parts[i].store.bucket, parts[i].asset.ObjectKey, anchorSHA)
	}
	now := p.clock().UTC()
	cutoff := earliestSignatureTime(auth.Cutoff, pending.Pending.CutoffAt, now)
	if now.IsZero() || now.Year() < 1 || now.Year() > 9999 || pending.Pending.AuthorizedAt.After(now) ||
		anchor.LastRetainedAt.After(cutoff) || anchor.UploadExpiresAt.After(now) {
		return nil, "", time.Time{}, ErrVersionPurgeBlocked
	}
	return parts, anchorSHA, cutoff, nil
}

type photoRecoveryObjectState struct {
	barrier, etag string
	hasPayload    bool
}

func (auth PhotoBundleRecoveryAuthorization) checkExclusive(ctx context.Context) error {
	if ctx == nil || ctx.Err() != nil || auth.CheckExclusive == nil || auth.CheckExclusive(ctx) != nil || ctx.Err() != nil {
		return ErrPrivateUploadWriteFenceRequired
	}
	return nil
}

func (b *S3PhotoBundleRecoveryBroker) observe(ctx context.Context, auth PhotoBundleRecoveryAuthorization, parts []photoPurgePart, cutoff time.Time) ([2]photoRecoveryObjectState, error) {
	var states [2]photoRecoveryObjectState
	if len(parts) != len(states) {
		return states, ErrInvalidRequest
	}
	if err := auth.checkExclusive(ctx); err != nil {
		return states, err
	}
	if err := b.reader.verifier.provider.ready(ctx); err != nil {
		return states, err
	}
	root := objectKey(auth.Asset.TenantID, auth.Asset.OwnerID, auth.Asset.ID)
	for i, part := range parts {
		if err := auth.checkExclusive(ctx); err != nil {
			return states, err
		}
		if err := checkPhotoObjectPaths(ctx, part.store, root, part.asset.ObjectKey); err != nil {
			return states, err
		}
		if err := part.prepare(ctx, cutoff, false); err != nil {
			return states, err
		}
		if len(part.markers) != 0 || len(part.remaining) > 1 {
			return states, ErrVersionPurgeBlocked
		}
		_, payload := part.remaining[part.version]
		if len(part.remaining) != 0 && !payload || part.barrier == "" && !payload {
			return states, ErrVersionPurgeBlocked
		}
		state := photoRecoveryObjectState{barrier: part.barrier, hasPayload: payload}
		if part.barrier == "" {
			state.etag = aws.ToString(part.head.ETag)
			if !strongSignatureRecoveryETag.MatchString(state.etag) {
				return states, ErrVersionPurgeBlocked
			}
		}
		states[i] = state
	}
	return states, auth.checkExclusive(ctx)
}

func (b *S3PhotoBundleRecoveryBroker) recheck(ctx context.Context, auth PhotoBundleRecoveryAuthorization, parts []photoPurgePart, cutoff time.Time, expected [2]photoRecoveryObjectState) error {
	fresh, err := b.observe(ctx, auth, parts, cutoff)
	if err != nil {
		return err
	}
	if fresh != expected {
		return ErrVersionPurgeBlocked
	}
	return auth.checkExclusive(ctx)
}

func (b *S3PhotoBundleRecoveryBroker) openMutation(ctx context.Context, auth PhotoBundleRecoveryAuthorization, part photoPurgePart, etag string) (*s3.Client, error) {
	if err := auth.checkExclusive(ctx); err != nil {
		return nil, err
	}
	binding := b.reader.verifier.provider.binding
	policy, session, err := photoRecoverySessionPolicy(binding, part.store.bucket, part.asset.ObjectKey, part.version, etag)
	if err != nil {
		return nil, err
	}
	cfg, err := scopedPrivateMediaRoleConfig(ctx, b.base, binding.Partition, binding.AccountID, b.role, session, policy)
	if err != nil {
		return nil, err
	}
	if err := auth.checkExclusive(ctx); err != nil {
		return nil, err
	}
	return boundPrivateMediaS3Client(s3.NewFromConfig(cfg), binding.Region)
}

func photoRecoverySessionPolicy(binding DeliveryPhotoStorageBinding, bucket, key, version, etag string) (string, string, error) {
	parts := strings.Split(key, "/")
	_, bindingErr := binding.Fingerprint()
	if bindingErr != nil || len(parts) != 6 && len(parts) != 8 || parts[0] != "tenants" || parts[1] != binding.TenantID.String() ||
		parts[2] != "owners" || !canonicalSignatureUUID(parts[3]) || parts[4] != "media" || !canonicalSignatureUUID(parts[5]) ||
		!validSignatureOriginalVersionID(version) || !signatureRecoveryPolicyVersion.MatchString(version) ||
		(etag != "" && !strongSignatureRecoveryETag.MatchString(etag)) {
		return "", "", ErrInvalidRequest
	}
	if !(bucket == binding.OriginalBucket && len(parts) == 6 || bucket == binding.ProcessedBucket && len(parts) == 8 &&
		parts[6] == PrivateProcessingVersion && validSignaturePurgeDigest(parts[7])) {
		return "", "", ErrInvalidRequest
	}
	statement := signatureRecoveryPolicyStatement{Effect: "Allow", Action: "s3:DeleteObjectVersion", Resource: "arn:" + binding.Partition + ":s3:::" + bucket + "/" + key,
		Condition: map[string]map[string]string{"StringEquals": {"s3:VersionId": version}}}
	session := "planext4u-photo-recovery-delete"
	if etag != "" {
		session, statement.Action = "planext4u-photo-recovery-put", "s3:PutObject"
		statement.Condition = map[string]map[string]string{"StringEquals": {"s3:if-match": etag}}
	}
	encoded, err := json.Marshal(struct {
		Version   string                             `json:"Version"`
		Statement []signatureRecoveryPolicyStatement `json:"Statement"`
	}{"2012-10-17", []signatureRecoveryPolicyStatement{statement}})
	if err != nil || len(encoded) > 2048 {
		return "", "", ErrInvalidRequest
	}
	return string(encoded), session, nil
}
