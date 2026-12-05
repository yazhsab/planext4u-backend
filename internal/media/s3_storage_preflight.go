package media

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
)

var ErrPrivateUploadWriteFenceRequired = errors.New("private media erasure requires a provider-enforced upload write fence")

// RequirePrivateUploadWriteFence rejects execution with the direct S3 upload
// signer. Its presigns control request admission, not completion of a PUT
// already admitted by the provider.
func (adapter *S3Adapter) RequirePrivateUploadWriteFence() error {
	return ErrPrivateUploadWriteFenceRequired
}

// PrivateStoragePreflight reports read-only observations. Passing them does
// not authorize erasure or establish an upload write fence.
type PrivateStoragePreflight struct {
	Versioning            string `json:"versioning"`
	ObjectLock            string `json:"object_lock"`
	ExactPrefixListing    string `json:"exact_prefix_listing"`
	LifecycleExpiration   string `json:"lifecycle_expiration"`
	StorageReadChecksPass bool   `json:"storage_read_checks_passed"`
	ErasureActivationOK   bool   `json:"erasure_activation_ready"`
}

type s3LifecycleReader interface {
	GetBucketLifecycleConfiguration(context.Context, *s3.GetBucketLifecycleConfigurationInput, ...func(*s3.Options)) (*s3.GetBucketLifecycleConfigurationOutput, error)
}

const preflightUnverified = "UNVERIFIED"

// CheckPrivateStorage uses a fresh synthetic key under one tenant's owner
// namespace. It never reads or returns keys, versions, or object contents.
func (adapter *S3Adapter) CheckPrivateStorage(ctx context.Context, tenantID uuid.UUID) (PrivateStoragePreflight, error) {
	facts := PrivateStoragePreflight{
		Versioning: preflightUnverified, ObjectLock: preflightUnverified,
		ExactPrefixListing: preflightUnverified, LifecycleExpiration: preflightUnverified,
	}
	if ctx == nil || adapter == nil || tenantID == uuid.Nil {
		return facts, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	bucket := aws.String(adapter.bucket)
	privatePrefix := "tenants/" + tenantID.String() + "/owners/"
	probeKey := privatePrefix + uuid.NewString() + "/media/" + uuid.NewString()
	if reader, ok := adapter.client.(s3VersionInventoryAPI); ok {
		version, err := reader.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: bucket}, purgeNoRetry)
		if err == nil && version != nil && ctx.Err() == nil {
			switch version.Status {
			case types.BucketVersioningStatusEnabled:
				facts.Versioning = "ENABLED"
			case types.BucketVersioningStatusSuspended:
				facts.Versioning = "SUSPENDED"
			case "":
				facts.Versioning = "UNVERSIONED"
			}
		}
		page, err := reader.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{
			Bucket: bucket, Prefix: aws.String(probeKey), MaxKeys: aws.Int32(1),
		}, purgeNoRetry)
		if err == nil && page != nil && ctx.Err() == nil && page.IsTruncated != nil && !*page.IsTruncated &&
			len(page.Versions) == 0 && len(page.DeleteMarkers) == 0 && len(page.CommonPrefixes) == 0 {
			facts.ExactPrefixListing = "VERIFIED"
		}
	}
	if reader, ok := adapter.client.(s3VersionProtectionAPI); ok {
		disabled, err := bucketObjectLock(ctx, reader, bucket)
		if err == nil && ctx.Err() == nil {
			facts.ObjectLock = "ENABLED"
			if disabled {
				facts.ObjectLock = "DISABLED"
			}
		}
	}
	if reader, ok := adapter.client.(s3LifecycleReader); ok {
		facts.LifecycleExpiration = privateLifecycleExpiration(ctx, reader, bucket, privatePrefix)
	}
	facts.StorageReadChecksPass = facts.Versioning == "ENABLED" && facts.ObjectLock != preflightUnverified &&
		facts.ExactPrefixListing == "VERIFIED" && facts.LifecycleExpiration == "NO_OVERLAP"
	if !facts.StorageReadChecksPass {
		return facts, ErrDependency
	}
	return facts, nil
}

func privateLifecycleExpiration(ctx context.Context, reader s3LifecycleReader, bucket *string, privatePrefix string) string {
	config, err := reader.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: bucket}, purgeNoRetry)
	if ctx.Err() != nil {
		return preflightUnverified
	}
	if purgeProviderCode(err) == "NoSuchLifecycleConfiguration" {
		return "NO_OVERLAP"
	}
	if err != nil || config == nil || len(config.Rules) == 0 {
		return preflightUnverified
	}
	for _, rule := range config.Rules {
		switch rule.Status {
		case types.ExpirationStatusDisabled:
			continue
		case types.ExpirationStatusEnabled:
		default:
			return preflightUnverified
		}
		if rule.Expiration == nil && rule.NoncurrentVersionExpiration == nil {
			continue
		}
		prefix := rule.Prefix
		if rule.Filter != nil {
			if prefix != nil {
				return preflightUnverified
			}
			prefix = rule.Filter.Prefix
			if rule.Filter.And != nil {
				if prefix != nil {
					return preflightUnverified
				}
				prefix = rule.Filter.And.Prefix
			}
		}
		// Tags and sizes alone cannot establish that the owner namespace is
		// excluded. Only a disjoint key prefix proves exclusion.
		filter := aws.ToString(prefix)
		if strings.HasPrefix(privatePrefix, filter) || strings.HasPrefix(filter, privatePrefix) {
			return "OVERLAP"
		}
	}
	return "NO_OVERLAP"
}
