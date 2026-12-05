package media

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

const signaturePurgeRoleSession = "planext4u-signature-original-erasure"

// SignatureOriginalPurgeJournal reads authenticated independent receipts.
type SignatureOriginalPurgeJournal interface {
	Read(context.Context, mediaerasurejournal.Lookup) (mediaerasurejournal.Status, error)
}

// S3SignatureOriginalPurger leaves a signed empty version current to block
// already-admitted uploads. It never deletes or replaces that barrier.
type S3SignatureOriginalPurger struct {
	storage *S3SignatureOriginalStorage
	objects *S3Adapter
	journal SignatureOriginalPurgeJournal
	sealKey []byte
}

func NewS3SignatureOriginalPurger(ctx context.Context, base aws.Config, cfg S3SignatureOriginalConfig, sealKey []byte, journal SignatureOriginalPurgeJournal, clock func() time.Time) (*S3SignatureOriginalPurger, error) {
	if ctx == nil || clock == nil || journal == nil || len(sealKey) < 32 || len(sealKey) > 64 || base.Region != cfg.Binding.Region || cfg.RecoveryWritersFenced {
		return nil, ErrInvalidRequest
	}
	if _, err := cfg.Binding.Fingerprint(); err != nil {
		return nil, err
	}
	rolePrefix := "arn:" + cfg.Binding.Partition + ":iam::" + cfg.Binding.AccountID + ":role/"
	if !strings.HasPrefix(cfg.UploadRoleARN, rolePrefix) || !strings.HasPrefix(cfg.WorkerRoleARN, rolePrefix) ||
		!barrierRoleARN.MatchString(cfg.UploadRoleARN) || !barrierRoleARN.MatchString(cfg.WorkerRoleARN) || cfg.UploadRoleARN == cfg.WorkerRoleARN {
		return nil, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	worker, err := signatureScopedRoleConfig(ctx, base, cfg.Binding, cfg.WorkerRoleARN, signaturePurgeRoleSession)
	if err != nil {
		return nil, err
	}
	storage, err := NewS3SignatureOriginalStorage(ctx, s3.NewFromConfig(worker), cfg, clock)
	if err != nil {
		return nil, err
	}
	objects := &S3Adapter{client: signaturePurgeOwnerClient{client: storage.client, owner: aws.String(cfg.Binding.AccountID)},
		bucket: cfg.Binding.Bucket, clock: clock}
	return &S3SignatureOriginalPurger{storage: storage, objects: objects, journal: journal, sealKey: append([]byte(nil), sealKey...)}, nil
}

func signatureScopedRoleConfig(ctx context.Context, base aws.Config, binding SignatureOriginalBinding, role, session string) (aws.Config, error) {
	return signatureScopedRolePolicyConfig(ctx, base, binding, role, session, "")
}

func signatureScopedRolePolicyConfig(ctx context.Context, base aws.Config, binding SignatureOriginalBinding, role, session, policy string) (aws.Config, error) {
	return scopedPrivateMediaRoleConfig(ctx, base, binding.Partition, binding.AccountID, role, session, policy)
}

func scopedPrivateMediaRoleConfig(ctx context.Context, base aws.Config, partition, account, role, session, policy string) (aws.Config, error) {
	options := sts.NewFromConfig(base).Options()
	if options.BaseEndpoint != nil || options.EndpointResolver != nil ||
		reflect.TypeOf(options.EndpointResolverV2) != reflect.TypeOf(sts.NewDefaultEndpointResolverV2()) ||
		options.EndpointOptions.DisableHTTPS || options.EndpointOptions.UseDualStackEndpoint == aws.DualStackEndpointStateEnabled ||
		options.EndpointOptions.UseFIPSEndpoint == aws.FIPSEndpointStateEnabled {
		return aws.Config{}, ErrPrivateUploadWriteFenceRequired
	}
	var client http.Client
	switch original := options.HTTPClient.(type) {
	case *awshttp.BuildableClient:
		client = http.Client{Transport: original.GetTransport(), Timeout: original.GetTimeout()}
	case *http.Client:
		client = *original
	default:
		return aws.Config{}, ErrPrivateUploadWriteFenceRequired
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	base.HTTPClient = &client
	base.Retryer = func() aws.Retryer { return aws.NopRetryer{} }
	tokens := sts.NewFromConfig(base)
	base.Credentials = aws.NewCredentialsCache(stscreds.NewAssumeRoleProvider(tokens, role, func(options *stscreds.AssumeRoleOptions) {
		options.RoleSessionName = session
		if policy != "" {
			options.Policy = aws.String(policy)
			options.Duration = 15 * time.Minute
		}
	}))
	identity, err := sts.NewFromConfig(base).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	roleName := role[strings.LastIndex(role, "/")+1:]
	arn := "arn:" + partition + ":sts::" + account + ":assumed-role/" + roleName + "/" + session
	if err != nil || identity == nil || aws.ToString(identity.Account) != account || aws.ToString(identity.Arn) != arn {
		return aws.Config{}, ErrPrivateUploadWriteFenceRequired
	}
	return base, nil
}

// PurgeSignatureOriginal requires current owner authorization and the exact
// already-durable pending receipt. The provider proof records the observed
// barrier for this approval without exposing the object key or version IDs.
func (purger *S3SignatureOriginalPurger) PurgeSignatureOriginal(ctx context.Context, asset Asset, lookup mediaerasurejournal.Lookup, pendingSHA256 string, cutoff time.Time) (string, error) {
	if ctx == nil || purger == nil || !purger.storage.accepts(asset) || asset.State != StateDeleted || asset.Version != 4 ||
		asset.ReadyAt == nil || asset.ReadyAt.IsZero() || asset.ProcessedAt != nil || asset.ProcessingSourceSHA256 != "" ||
		asset.VisualProcessingVersion != "" || asset.PrivateProcessingVersion != "" || cutoff.IsZero() {
		return "", ErrInvalidRequest
	}
	binding := purger.storage.binding
	scope := mediaerasurejournal.Scope{TenantID: asset.TenantID, Country: asset.Country, SubjectID: asset.OwnerID, AssetID: asset.ID, NamespaceID: binding.GenerationID.String()}
	if lookup.Scope != scope || len(lookup.ApprovalChangeID) != 71 || !strings.HasPrefix(lookup.ApprovalChangeID, "change-") ||
		!validSignaturePurgeDigest(lookup.ApprovalChangeID[7:]) || !validSignaturePurgeDigest(pendingSHA256) {
		return "", ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, versionPurgeTimeout)
	defer cancel()
	status, err := purger.journal.Read(ctx, lookup)
	if err != nil {
		return "", ErrDependency
	}
	pending := status.Pending.Pending
	anchor := pending.Anchor
	anchorDigest, err := mediaerasurejournal.AnchorDigest(anchor)
	bindingDigest, _ := binding.Fingerprint() // constructor validated the immutable descriptor.
	if err != nil || anchor.Cohort != mediaerasurejournal.CohortUnusedDeliverySignature || status.Pending.SHA256 != pendingSHA256 || pending.Lookup() != lookup || anchor.NamespaceSHA256 != bindingDigest ||
		anchor.ResourceID != asset.ResourceID || anchor.TombstoneRevision != asset.Version || anchor.ProviderSHA256 != asset.SHA256 ||
		!anchor.UploadExpiresAt.Equal(asset.UploadExpiresAt) || anchor.LastRetainedAt.Before(*asset.ReadyAt) || pending.CutoffAt.IsZero() ||
		pending.AuthorizedAt.IsZero() || pending.CutoffAt.After(pending.AuthorizedAt) || anchor.UploadExpiresAt.After(pending.AuthorizedAt) {
		return "", ErrVersionPurgeBlocked
	}
	now := purger.storage.clock()
	cutoff = earliestSignatureTime(cutoff, pending.CutoffAt, now)
	if anchor.LastRetainedAt.After(cutoff) || anchor.UploadExpiresAt.After(now) {
		return "", ErrVersionPurgeBlocked
	}
	if err := purger.storage.Ready(ctx); err != nil {
		return "", ErrDependency
	}
	seal := signatureBarrierSeal(purger.sealKey, purger.objects.bucket, asset.ObjectKey, anchorDigest)
	barrier, err := purger.purgeBoundSignatureVersions(ctx, asset, anchor, cutoff, seal, status.Verified != nil)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", ErrDependency
	}
	digest := signaturePurgeProof(anchorDigest, pendingSHA256, barrier)
	if status.Verified != nil && status.Verified.Verified.ProofSHA256 != digest {
		return "", ErrVersionPurgeBlocked
	}
	return digest, nil
}

func (purger *S3SignatureOriginalPurger) purgeBoundSignatureVersions(ctx context.Context, asset Asset, anchor mediaerasurejournal.Anchor, cutoff time.Time, seal string, previouslyVerified bool) (string, error) {
	head, err := headSignatureOriginal(ctx, purger.objects, asset.ObjectKey)
	if err != nil {
		return "", err
	}
	barrier := ""
	if head.Metadata[barrierMetadataKey] != "" || aws.ToString(head.ContentType) == barrierContentType {
		if !validSignaturePurgeBarrier(head, seal) || aws.ToString(head.VersionId) == anchor.ProviderVersionID {
			return "", ErrVersionPurgeBlocked
		}
		barrier = *head.VersionId
	} else {
		if previouslyVerified || aws.ToString(head.VersionId) != anchor.ProviderVersionID || !validInventoryToken(aws.ToString(head.ETag)) {
			return "", ErrVersionPurgeBlocked
		}
		if !matchesSignaturePurgeAnchor(asset, head) {
			return "", ErrVersionPurgeBlocked
		}
	}
	inventory, err := signaturePurgeInventory(ctx, purger.objects, asset)
	if err != nil {
		return "", err
	}
	remaining := make(map[string]ObjectVersionEntry, len(inventory))
	data := make([]ObjectVersionEntry, 0, len(inventory))
	currentFound := false
	for _, item := range inventory {
		if item.VersionID == *head.VersionId {
			if item.DeleteMarker {
				return "", ErrDependency
			}
			currentFound = true
		}
		if item.VersionID == barrier {
			continue
		}
		if item.LastModified.IsZero() || item.LastModified.After(cutoff) || previouslyVerified ||
			(item.DeleteMarker && item.VersionID == anchor.ProviderVersionID) {
			return "", ErrVersionPurgeBlocked
		}
		remaining[item.VersionID] = item
		if !item.DeleteMarker {
			if barrier != "" && item.VersionID == anchor.ProviderVersionID {
				anchorHead, err := purger.objects.client.HeadObject(ctx, &s3.HeadObjectInput{
					Bucket: aws.String(purger.objects.bucket), Key: aws.String(asset.ObjectKey), VersionId: aws.String(item.VersionID), ChecksumMode: types.ChecksumModeEnabled,
				}, purgeNoRetry)
				if err != nil || anchorHead == nil || aws.ToString(anchorHead.VersionId) != item.VersionID || !matchesSignaturePurgeAnchor(asset, anchorHead) {
					return "", ErrVersionPurgeBlocked
				}
			}
			data = append(data, item)
		}
	}
	if !currentFound {
		return "", ErrDependency
	}
	if len(data) > 0 {
		if err := purger.objects.checkVersionProtection(ctx, asset.ObjectKey, data); err != nil {
			return "", err
		}
	}
	if barrier == "" {
		barrier, err = purger.placeSignatureBarrier(ctx, asset.ObjectKey, *head.ETag, seal)
		if err != nil || barrier == anchor.ProviderVersionID {
			return "", ErrDependency
		}
	}
	fenced, err := verifySignatureBarrier(ctx, purger.objects, asset, barrier, seal, remaining)
	if err != nil {
		return "", err
	}
	for i := len(data) - 1; i >= 0; i-- {
		if err := purger.objects.deleteListedVersion(ctx, asset.ObjectKey, data[i]); err != nil {
			return "", err
		}
		delete(remaining, data[i].VersionID)
	}
	if len(data) > 0 {
		fenced, err = verifySignatureBarrier(ctx, purger.objects, asset, barrier, seal, remaining)
		if err != nil {
			return "", err
		}
	}
	for _, entry := range fenced {
		if entry.DeleteMarker {
			if err := purger.objects.deleteListedVersion(ctx, asset.ObjectKey, entry); err != nil {
				return "", err
			}
		}
	}
	if _, err := verifySignatureBarrier(ctx, purger.objects, asset, barrier, seal, nil); err != nil {
		return "", err
	}
	return barrier, nil
}

func matchesSignaturePurgeAnchor(asset Asset, head *s3.HeadObjectOutput) bool {
	_, err := signatureOriginalProof(asset, head.VersionId, head.ContentType, head.ContentLength, head.ChecksumSHA256, head.ChecksumType,
		head.DeleteMarker, head.ContentEncoding, head.WebsiteRedirectLocation)
	return err == nil
}

func headSignatureOriginal(ctx context.Context, objects *S3Adapter, key string) (*s3.HeadObjectOutput, error) {
	head, err := objects.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(objects.bucket), Key: aws.String(key), ChecksumMode: types.ChecksumModeEnabled}, purgeNoRetry)
	var response *smithyhttp.ResponseError
	if errors.As(err, &response) && response.HTTPStatusCode() == http.StatusNotFound {
		return nil, ErrVersionPurgeBlocked
	}
	if err != nil || head == nil || !validSignatureOriginalVersionID(aws.ToString(head.VersionId)) || aws.ToBool(head.DeleteMarker) {
		return nil, ErrDependency
	}
	return head, nil
}

func (purger *S3SignatureOriginalPurger) placeSignatureBarrier(ctx context.Context, key, etag, seal string) (string, error) {
	return putSignatureBarrier(ctx, purger.storage.client, purger.storage.binding, key, etag, seal)
}

func putSignatureBarrier(ctx context.Context, writer *s3.Client, binding SignatureOriginalBinding, key, etag, seal string) (string, error) {
	result, err := writer.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(binding.Bucket), Key: aws.String(key), ExpectedBucketOwner: aws.String(binding.AccountID),
		Body: strings.NewReader(""), ContentLength: aws.Int64(0), ContentType: aws.String(barrierContentType),
		ChecksumSHA256: aws.String(signatureEmptySHA256), IfMatch: aws.String(etag), Metadata: map[string]string{barrierMetadataKey: seal},
	}, purgeNoRetry)
	if err != nil || result == nil || !validSignatureOriginalVersionID(aws.ToString(result.VersionId)) {
		return "", ErrDependency
	}
	return *result.VersionId, nil
}

const signatureEmptySHA256 = "47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU="

func validSignaturePurgeBarrier(head *s3.HeadObjectOutput, seal string) bool {
	return validBarrier(head, seal) && head.ChecksumType == types.ChecksumTypeFullObject &&
		aws.ToString(head.ChecksumSHA256) == signatureEmptySHA256 && aws.ToString(head.ContentEncoding) == "" && aws.ToString(head.WebsiteRedirectLocation) == ""
}

func signatureBarrierSeal(sealKey []byte, bucket, key, anchorDigest string) string {
	mac := hmac.New(sha256.New, sealKey)
	mac.Write([]byte("P4U_SIGNATURE_ORIGINAL_ERASURE_BARRIER_V1\n" + bucket + "\n" + key + "\n" + anchorDigest))
	return hex.EncodeToString(mac.Sum(nil))
}

func signaturePurgeProof(anchorDigest, pendingSHA256, barrier string) string {
	proof := sha256.Sum256([]byte("P4U_SIGNATURE_ORIGINAL_ERASURE_PROOF_V1\n" + anchorDigest + "\n" + pendingSHA256 + "\n" + barrier))
	return hex.EncodeToString(proof[:])
}

func signaturePurgeInventory(ctx context.Context, objects *S3Adapter, asset Asset) ([]ObjectVersionEntry, error) {
	inventory, err := objects.completePurgeInventory(ctx, asset)
	if err != nil || inventory.BucketVersioning != types.BucketVersioningStatusEnabled {
		return nil, ErrDependency
	}
	for _, entry := range inventory.Entries {
		if !validSignatureOriginalVersionID(entry.VersionID) {
			return nil, ErrVersionPurgeBlocked
		}
	}
	return inventory.Entries, nil
}

func verifySignatureBarrier(ctx context.Context, objects *S3Adapter, asset Asset, barrier, seal string, expected map[string]ObjectVersionEntry) ([]ObjectVersionEntry, error) {
	entries, err := signaturePurgeInventory(ctx, objects, asset)
	if err != nil || len(entries) != len(expected)+1 {
		return nil, ErrDependency
	}
	barrierFound := false
	for _, entry := range entries {
		if entry.VersionID == barrier && !entry.DeleteMarker && !entry.LastModified.IsZero() {
			barrierFound = true
			continue
		}
		want, known := expected[entry.VersionID]
		if !known || want.DeleteMarker != entry.DeleteMarker || !want.LastModified.Equal(entry.LastModified) {
			return nil, ErrDependency
		}
	}
	head, err := headSignatureOriginal(ctx, objects, asset.ObjectKey)
	if err != nil || !barrierFound || !validSignaturePurgeBarrier(head, seal) || aws.ToString(head.VersionId) != barrier {
		return nil, ErrDependency
	}
	return entries, nil
}

func earliestSignatureTime(first, second, third time.Time) time.Time {
	if second.Before(first) {
		first = second
	}
	if third.Before(first) {
		return third
	}
	return first
}

func validSignaturePurgeDigest(value string) bool {
	return len(value) == sha256.Size*2 && value == strings.ToLower(value) && strings.Trim(value, "0") != "" && regexpSHA256.MatchString(value)
}

// The existing exact-key inventory and protection logic use these same SDK
// operations. Bind every request to the expected AWS account before signing.
type signaturePurgeOwnerClient struct {
	client *s3.Client
	owner  *string
}

func (client signaturePurgeOwnerClient) HeadBucket(ctx context.Context, input *s3.HeadBucketInput, opts ...func(*s3.Options)) (*s3.HeadBucketOutput, error) {
	input.ExpectedBucketOwner = client.owner
	return client.client.HeadBucket(ctx, input, opts...)
}

func (client signaturePurgeOwnerClient) HeadObject(ctx context.Context, input *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	input.ExpectedBucketOwner = client.owner
	return client.client.HeadObject(ctx, input, opts...)
}

func (client signaturePurgeOwnerClient) DeleteObject(ctx context.Context, input *s3.DeleteObjectInput, opts ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	input.ExpectedBucketOwner = client.owner
	return client.client.DeleteObject(ctx, input, opts...)
}

func (client signaturePurgeOwnerClient) GetBucketVersioning(ctx context.Context, input *s3.GetBucketVersioningInput, opts ...func(*s3.Options)) (*s3.GetBucketVersioningOutput, error) {
	input.ExpectedBucketOwner = client.owner
	return client.client.GetBucketVersioning(ctx, input, opts...)
}

func (client signaturePurgeOwnerClient) ListObjectVersions(ctx context.Context, input *s3.ListObjectVersionsInput, opts ...func(*s3.Options)) (*s3.ListObjectVersionsOutput, error) {
	input.ExpectedBucketOwner = client.owner
	return client.client.ListObjectVersions(ctx, input, opts...)
}

func (client signaturePurgeOwnerClient) GetObjectLockConfiguration(ctx context.Context, input *s3.GetObjectLockConfigurationInput, opts ...func(*s3.Options)) (*s3.GetObjectLockConfigurationOutput, error) {
	input.ExpectedBucketOwner = client.owner
	return client.client.GetObjectLockConfiguration(ctx, input, opts...)
}

func (client signaturePurgeOwnerClient) GetObjectRetention(ctx context.Context, input *s3.GetObjectRetentionInput, opts ...func(*s3.Options)) (*s3.GetObjectRetentionOutput, error) {
	input.ExpectedBucketOwner = client.owner
	return client.client.GetObjectRetention(ctx, input, opts...)
}

func (client signaturePurgeOwnerClient) GetObjectLegalHold(ctx context.Context, input *s3.GetObjectLegalHoldInput, opts ...func(*s3.Options)) (*s3.GetObjectLegalHoldOutput, error) {
	input.ExpectedBucketOwner = client.owner
	return client.client.GetObjectLegalHold(ctx, input, opts...)
}
