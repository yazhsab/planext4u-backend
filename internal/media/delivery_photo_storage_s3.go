package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
)

const (
	photoStorageGenerationTag = "planext4u:photo-storage-generation"
	photoStorageKindTag       = "planext4u:photo-storage-kind"
	photoPurgeRoleSession     = "planext4u-delivery-photo-erasure"
	photoRestoreRoleSession   = "planext4u-delivery-photo-restore"
)

// DeliveryPhotoStorageBinding identifies two dedicated, versioned namespaces.
// Uploaders and processors can only create objects; neither can displace an
// erasure barrier. All write principals form part of the frozen descriptor.
type DeliveryPhotoStorageBinding struct {
	GenerationID     uuid.UUID
	TenantID         uuid.UUID
	Country          string
	Partition        string
	AccountID        string
	Region           string
	OriginalBucket   string
	ProcessedBucket  string
	KeyPrefix        string
	UploadRoleARN    string
	ProcessorRoleARN string
	ErasureRoleARN   string
}

func (b DeliveryPhotoStorageBinding) Fingerprint() (string, error) {
	region := b.Partition == "aws" && signatureS3Region.MatchString(b.Region) ||
		b.Partition == "aws-cn" && signatureS3China.MatchString(b.Region) ||
		b.Partition == "aws-us-gov" && signatureS3Gov.MatchString(b.Region)
	if b.GenerationID == uuid.Nil || b.TenantID == uuid.Nil || b.Country != "IN" || !region ||
		!signatureS3Account.MatchString(b.AccountID) || !photoStorageBucket(b.OriginalBucket) ||
		!photoStorageBucket(b.ProcessedBucket) || b.OriginalBucket == b.ProcessedBucket ||
		b.KeyPrefix != "tenants/"+b.TenantID.String()+"/owners/" ||
		!b.validRole(b.UploadRoleARN) || !b.validRole(b.ProcessorRoleARN) || !b.validRole(b.ErasureRoleARN) ||
		b.UploadRoleARN == b.ProcessorRoleARN || b.UploadRoleARN == b.ErasureRoleARN || b.ProcessorRoleARN == b.ErasureRoleARN {
		return "", ErrInvalidRequest
	}
	value := strings.Join([]string{"P4U_DELIVERY_PHOTO_STORAGE_V1", "AWS_S3_VERSIONED", b.GenerationID.String(), b.TenantID.String(),
		b.Country, b.Partition, b.AccountID, b.Region, b.OriginalBucket, b.ProcessedBucket, b.KeyPrefix,
		b.UploadRoleARN, b.ProcessorRoleARN, b.ErasureRoleARN}, "\n")
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:]), nil
}

func photoStorageBucket(bucket string) bool {
	return validBucket(bucket) && !strings.Contains(bucket, ".") && !strings.HasSuffix(bucket, "-s3alias") &&
		!strings.HasSuffix(bucket, "--x-s3") && !strings.HasSuffix(bucket, "--ol-s3") && !strings.HasSuffix(bucket, "--table-s3")
}

func (b DeliveryPhotoStorageBinding) validRole(role string) bool {
	return barrierRoleARN.MatchString(role) && strings.HasPrefix(role, "arn:"+b.Partition+":iam::"+b.AccountID+":role/")
}

// DeliveryPhotoBucketPolicies returns deny policies, not permission grants.
// The keys are ORIGINAL and PROCESSED. Provisioning is outside these adapters.
func DeliveryPhotoBucketPolicies(b DeliveryPhotoStorageBinding) (map[string][]byte, error) {
	if _, err := b.Fingerprint(); err != nil {
		return nil, err
	}
	result := make(map[string][]byte, 2)
	for _, part := range []struct{ kind, bucket, writer string }{
		{"ORIGINAL", b.OriginalBucket, b.UploadRoleARN}, {"PROCESSED", b.ProcessedBucket, b.ProcessorRoleARN},
	} {
		policy, err := S3PrivateBarrierBucketPolicy(S3PrivateBarrierConfig{Bucket: part.bucket, TenantID: b.TenantID,
			UploadRoleARN: part.writer, WorkerRoleARN: b.ErasureRoleARN})
		if err != nil {
			return nil, err
		}
		result[part.kind] = policy
	}
	return result, nil
}

type deliveryPhotoProvider struct {
	binding             DeliveryPhotoStorageBinding
	client              *s3.Client
	original, processed *S3Adapter
	policies            map[string][]byte
	clock               func() time.Time
}

func newDeliveryPhotoProvider(ctx context.Context, base aws.Config, binding DeliveryPhotoStorageBinding, role, session string, clock func() time.Time) (*deliveryPhotoProvider, error) {
	policies, err := DeliveryPhotoBucketPolicies(binding)
	if err != nil {
		return nil, err
	}
	return newDeliveryPhotoProviderWithPolicies(ctx, base, binding, role, session, policies, clock)
}

// Only the ordinary and explicitly selected recovery constructors supply this
// profile. The storage descriptor remains v1; recovery policy is bound separately.
func newDeliveryPhotoProviderWithPolicies(ctx context.Context, base aws.Config, binding DeliveryPhotoStorageBinding, role, session string,
	policies map[string][]byte, clock func() time.Time) (*deliveryPhotoProvider, error) {
	if ctx == nil || clock == nil || base.Region != binding.Region || !binding.validRole(role) {
		return nil, ErrInvalidRequest
	}
	if _, err := binding.Fingerprint(); err != nil {
		return nil, err
	}
	if len(policies) != 2 || len(policies["ORIGINAL"]) == 0 || len(policies["PROCESSED"]) == 0 {
		return nil, ErrInvalidRequest
	}
	policies = map[string][]byte{"ORIGINAL": append([]byte(nil), policies["ORIGINAL"]...), "PROCESSED": append([]byte(nil), policies["PROCESSED"]...)}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	scoped, err := scopedPrivateMediaRoleConfig(ctx, base, binding.Partition, binding.AccountID, role, session, "")
	if err != nil {
		return nil, err
	}
	client, err := boundPrivateMediaS3Client(s3.NewFromConfig(scoped), binding.Region)
	if err != nil {
		return nil, err
	}
	owner := signaturePurgeOwnerClient{client: client, owner: aws.String(binding.AccountID)}
	p := &deliveryPhotoProvider{binding: binding, client: client, policies: policies, clock: clock,
		original:  &S3Adapter{client: owner, bucket: binding.OriginalBucket, clock: clock},
		processed: &S3Adapter{client: owner, bucket: binding.ProcessedBucket, clock: clock}}
	if err := p.ready(ctx); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *deliveryPhotoProvider) ready(ctx context.Context) error {
	if ctx == nil || p == nil || p.client == nil {
		return ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for _, part := range []struct {
		kind  string
		store *S3Adapter
	}{{"ORIGINAL", p.original}, {"PROCESSED", p.processed}} {
		bucket, owner := aws.String(part.store.bucket), aws.String(p.binding.AccountID)
		head, err := p.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: bucket, ExpectedBucketOwner: owner}, purgeNoRetry)
		if err != nil || head == nil || aws.ToString(head.BucketRegion) != p.binding.Region {
			return ErrPrivateUploadWriteFenceRequired
		}
		tags, err := p.client.GetBucketTagging(ctx, &s3.GetBucketTaggingInput{Bucket: bucket, ExpectedBucketOwner: owner}, purgeNoRetry)
		if err != nil || tags == nil {
			return ErrPrivateUploadWriteFenceRequired
		}
		generation, kind := false, false
		for _, tag := range tags.TagSet {
			switch aws.ToString(tag.Key) {
			case photoStorageGenerationTag:
				if generation || aws.ToString(tag.Value) != p.binding.GenerationID.String() {
					return ErrPrivateUploadWriteFenceRequired
				}
				generation = true
			case photoStorageKindTag:
				if kind || aws.ToString(tag.Value) != part.kind {
					return ErrPrivateUploadWriteFenceRequired
				}
				kind = true
			}
		}
		if !generation || !kind {
			return ErrPrivateUploadWriteFenceRequired
		}
		versioning, err := p.client.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: bucket, ExpectedBucketOwner: owner}, purgeNoRetry)
		if err != nil || versioning == nil || versioning.Status != types.BucketVersioningStatusEnabled {
			return ErrPrivateUploadWriteFenceRequired
		}
		policy, err := p.client.GetBucketPolicy(ctx, &s3.GetBucketPolicyInput{Bucket: bucket, ExpectedBucketOwner: owner}, purgeNoRetry)
		if err != nil || policy == nil || !sameBarrierPolicy(aws.ToString(policy.Policy), p.policies[part.kind]) {
			return ErrPrivateUploadWriteFenceRequired
		}
		if _, err := p.client.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: bucket, ExpectedBucketOwner: owner}, purgeNoRetry); purgeProviderCode(err) != "NoSuchLifecycleConfiguration" {
			return ErrPrivateUploadWriteFenceRequired
		}
		if _, err := p.client.GetBucketReplication(ctx, &s3.GetBucketReplicationInput{Bucket: bucket, ExpectedBucketOwner: owner}, purgeNoRetry); purgeProviderCode(err) != "ReplicationConfigurationNotFoundError" {
			return ErrPrivateUploadWriteFenceRequired
		}
		if _, err := bucketObjectLock(ctx, signaturePurgeOwnerClient{client: p.client, owner: owner}, bucket); err != nil {
			return err
		}
	}
	return ctx.Err()
}
