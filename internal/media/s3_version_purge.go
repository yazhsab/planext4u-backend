package media

import (
	"context"
	"errors"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// ErrVersionPurgeBlocked indicates that age or provider protection did not
// permit an exact-version purge. Callers must retain the source job for review.
var ErrVersionPurgeBlocked = errors.New("media version purge blocked by age or provider protection")

const versionPurgeTimeout = 12 * time.Second

type s3VersionProtectionAPI interface {
	GetObjectLockConfiguration(context.Context, *s3.GetObjectLockConfigurationInput, ...func(*s3.Options)) (*s3.GetObjectLockConfigurationOutput, error)
	GetObjectRetention(context.Context, *s3.GetObjectRetentionInput, ...func(*s3.Options)) (*s3.GetObjectRetentionOutput, error)
	GetObjectLegalHold(context.Context, *s3.GetObjectLegalHoldInput, ...func(*s3.Options)) (*s3.GetObjectLegalHoldOutput, error)
}

// VersionPurgeReady checks the bucket prerequisites before the worker starts.
func (adapter *S3Adapter) VersionPurgeReady(ctx context.Context) error {
	versions, ok := adapter.client.(s3VersionInventoryAPI)
	protections, protected := adapter.client.(s3VersionProtectionAPI)
	if !ok || !protected {
		return ErrDependency
	}
	bucket := aws.String(adapter.bucket)
	versioning, err := versions.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: bucket}, purgeNoRetry)
	if err != nil || versioning == nil ||
		(versioning.Status != types.BucketVersioningStatusEnabled && versioning.Status != types.BucketVersioningStatusSuspended) {
		return ErrDependency
	}
	_, err = bucketObjectLock(ctx, protections, bucket)
	return err
}

// PurgeObjectVersions removes only explicit versions of one canonical stored
// key. The owner must first authorize this action and quiesce all writes to the
// key, including outstanding upload grants and processors. S3 cannot enforce
// that condition across a listing and subsequent deletion requests.
func (adapter *S3Adapter) PurgeObjectVersions(ctx context.Context, asset Asset, cutoff time.Time) error {
	if ctx == nil || adapter == nil || adapter.clock == nil || cutoff.IsZero() {
		return ErrInvalidRequest
	}
	// The owner derives cutoff from the database clock. Respect both clocks
	// so skew cannot widen the approved window or reject already-aged data.
	if observed := adapter.clock(); cutoff.After(observed) {
		cutoff = observed
	}
	ctx, cancel := context.WithTimeout(ctx, versionPurgeTimeout)
	defer cancel()
	inventory, err := adapter.completePurgeInventory(ctx, asset)
	if err != nil || len(inventory.Entries) == 0 {
		return err
	}

	data := make([]ObjectVersionEntry, 0, len(inventory.Entries))
	markers := make(map[string]bool)
	for _, entry := range inventory.Entries {
		if entry.DeleteMarker {
			markers[entry.VersionID] = true
			continue
		}
		if entry.LastModified.IsZero() || entry.LastModified.After(cutoff) {
			return ErrVersionPurgeBlocked
		}
		data = append(data, entry)
	}

	remaining := inventory
	if len(data) > 0 {
		if err = adapter.checkVersionProtection(ctx, asset.ObjectKey, data); err != nil {
			return err
		}
		// The listing returns newer data first. Keep the latest version until
		// older versions are gone to avoid revealing historical data on failure.
		for i := len(data) - 1; i >= 0; i-- {
			if err = adapter.deleteListedVersion(ctx, asset.ObjectKey, data[i]); err != nil {
				return err
			}
		}
		remaining, err = adapter.completePurgeInventory(ctx, asset)
		if err != nil || remaining.BucketVersioning != inventory.BucketVersioning {
			return ErrDependency
		}
	}
	for _, entry := range remaining.Entries {
		if !entry.DeleteMarker || !markers[entry.VersionID] {
			return ErrDependency
		}
	}
	if len(remaining.Entries) == 0 {
		return nil
	}
	for _, marker := range remaining.Entries {
		if err = adapter.deleteListedVersion(ctx, asset.ObjectKey, marker); err != nil {
			return err
		}
	}
	verified, err := adapter.completePurgeInventory(ctx, asset)
	if err != nil || verified.BucketVersioning != inventory.BucketVersioning || len(verified.Entries) != 0 {
		return ErrDependency
	}
	return nil
}

func (adapter *S3Adapter) completePurgeInventory(ctx context.Context, asset Asset) (ObjectVersionInventory, error) {
	inventory, err := adapter.InventoryObjectVersions(ctx, asset)
	if err != nil {
		return ObjectVersionInventory{}, err
	}
	if inventory.State != VersionInventoryComplete ||
		(inventory.BucketVersioning != types.BucketVersioningStatusEnabled && inventory.BucketVersioning != types.BucketVersioningStatusSuspended) {
		return ObjectVersionInventory{}, ErrDependency
	}
	return inventory, nil
}

func (adapter *S3Adapter) checkVersionProtection(ctx context.Context, key string, versions []ObjectVersionEntry) error {
	client, ok := adapter.client.(s3VersionProtectionAPI)
	if !ok {
		return ErrVersionPurgeBlocked
	}
	bucket := aws.String(adapter.bucket)
	lockDisabled, err := bucketObjectLock(ctx, client, bucket)
	if err != nil {
		return err
	}
	for _, version := range versions {
		if ctx.Err() != nil {
			return ErrDependency
		}
		versionID := aws.String(version.VersionID)
		if lockDisabled {
			// Bucket configuration is positive evidence that Object Lock cannot
			// apply. HEAD still verifies the exact version and rejects conflicts.
			head, err := adapter.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: bucket, Key: aws.String(key), VersionId: versionID}, purgeNoRetry)
			if err != nil || head == nil || aws.ToBool(head.DeleteMarker) ||
				(head.VersionId == nil && version.VersionID != "null") || (head.VersionId != nil && *head.VersionId != version.VersionID) ||
				head.ObjectLockMode != "" || head.ObjectLockRetainUntilDate != nil ||
				(head.ObjectLockLegalHoldStatus != "" && head.ObjectLockLegalHoldStatus != types.ObjectLockLegalHoldStatusOff) {
				return ErrVersionPurgeBlocked
			}
			continue
		}
		retention, err := client.GetObjectRetention(ctx, &s3.GetObjectRetentionInput{Bucket: bucket, Key: aws.String(key), VersionId: versionID}, purgeNoRetry)
		if !purgeRetentionElapsed(retention, err, adapter.clock()) {
			return ErrVersionPurgeBlocked
		}
		hold, err := client.GetObjectLegalHold(ctx, &s3.GetObjectLegalHoldInput{Bucket: bucket, Key: aws.String(key), VersionId: versionID}, purgeNoRetry)
		if purgeProviderCode(err) != "NoSuchObjectLockConfiguration" &&
			(err != nil || hold == nil || hold.LegalHold == nil || hold.LegalHold.Status != types.ObjectLockLegalHoldStatusOff) {
			return ErrVersionPurgeBlocked
		}
	}
	return nil
}

func bucketObjectLock(ctx context.Context, client s3VersionProtectionAPI, bucket *string) (disabled bool, err error) {
	config, err := client.GetObjectLockConfiguration(ctx, &s3.GetObjectLockConfigurationInput{Bucket: bucket}, purgeNoRetry)
	if purgeProviderCode(err) == "ObjectLockConfigurationNotFoundError" {
		return true, nil
	}
	if err != nil || config == nil || config.ObjectLockConfiguration == nil || config.ObjectLockConfiguration.ObjectLockEnabled != types.ObjectLockEnabledEnabled {
		return false, ErrVersionPurgeBlocked
	}
	return false, nil
}

func purgeRetentionElapsed(result *s3.GetObjectRetentionOutput, err error, now time.Time) bool {
	if purgeProviderCode(err) == "NoSuchObjectLockConfiguration" {
		return true
	}
	if err != nil || result == nil || result.Retention == nil {
		return false
	}
	retention := result.Retention
	return (retention.Mode == types.ObjectLockRetentionModeGovernance || retention.Mode == types.ObjectLockRetentionModeCompliance) &&
		retention.RetainUntilDate != nil && !retention.RetainUntilDate.IsZero() && retention.RetainUntilDate.Before(now)
}

func (adapter *S3Adapter) deleteListedVersion(ctx context.Context, key string, version ObjectVersionEntry) error {
	if ctx.Err() != nil || !validInventoryToken(version.VersionID) {
		return ErrDependency
	}
	result, err := adapter.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(adapter.bucket), Key: aws.String(key), VersionId: aws.String(version.VersionID),
	}, purgeNoRetry)
	var response *smithyhttp.ResponseError
	if purgeProviderCode(err) == "AccessDenied" || errors.As(err, &response) && response.HTTPStatusCode() == 403 {
		return ErrVersionPurgeBlocked
	}
	if err != nil || result == nil ||
		(result.VersionId != nil && *result.VersionId != version.VersionID) ||
		(result.DeleteMarker != nil && *result.DeleteMarker != version.DeleteMarker) {
		return ErrDependency
	}
	return nil
}

func purgeProviderCode(err error) string {
	var provider smithy.APIError
	if errors.As(err, &provider) {
		return provider.ErrorCode()
	}
	return ""
}

func purgeNoRetry(options *s3.Options) { options.Retryer = aws.NopRetryer{} }
