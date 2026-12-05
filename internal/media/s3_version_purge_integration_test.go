//go:build integration

package media

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func TestPurgeObjectVersionsAgainstLocalMinIO(t *testing.T) {
	endpoint := os.Getenv("MEDIA_VERSION_PURGE_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("isolated local MinIO endpoint was not set")
	}
	if endpoint != "http://127.0.0.1:9000" {
		t.Fatal("version purge fixture requires the loopback-only MinIO endpoint")
	}
	credential := func(name string) string {
		raw, err := os.ReadFile(os.Getenv(name))
		if err != nil || strings.TrimSpace(string(raw)) == "" {
			t.Fatal("isolated MinIO credentials unavailable")
		}
		return strings.TrimSpace(string(raw))
	}
	client := s3.New(s3.Options{Region: "ap-south-1", BaseEndpoint: aws.String(endpoint), UsePathStyle: true, Retryer: aws.NopRetryer{},
		Credentials: credentials.NewStaticCredentialsProvider(credential("MEDIA_VERSION_PURGE_TEST_ACCESS_KEY_FILE"), credential("MEDIA_VERSION_PURGE_TEST_SECRET_KEY_FILE"), "")})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	asset := versionInventoryAsset()

	t.Run("disabled lock preserves neighboring versions", func(t *testing.T) {
		bucket := createPurgeScratchBucket(t, ctx, client, false, asset.ObjectKey, asset.ObjectKey+"-neighbor")
		putPurgeScratchVersion(t, ctx, client, bucket, asset.ObjectKey, "unversioned data", "", nil)
		if _, err := client.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String(bucket),
			VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled}}); err != nil {
			t.Fatalf("enable scratch versioning: %s", purgeProviderCode(err))
		}
		putPurgeScratchVersion(t, ctx, client, bucket, asset.ObjectKey, "versioned data", "", nil)
		neighbor := asset.ObjectKey + "-neighbor"
		neighborVersion := putPurgeScratchVersion(t, ctx, client, bucket, neighbor, "neighbor data", "", nil)
		createPurgeScratchMarker(t, ctx, client, bucket, asset.ObjectKey)
		adapter, err := NewS3Adapter(client, bucket, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		inventory, err := adapter.InventoryObjectVersions(ctx, asset)
		foundNull := false
		for _, entry := range inventory.Entries {
			foundNull = foundNull || entry.VersionID == "null" && !entry.DeleteMarker
		}
		if err != nil || len(inventory.Entries) != 3 || !foundNull {
			t.Fatal("expected two exact data versions including null and one delete marker")
		}
		if err := adapter.PurgeObjectVersions(ctx, asset, scratchPurgeCutoff(t, ctx, adapter, asset)); err != nil {
			logPurgeScratchProtection(t, ctx, adapter, client, bucket, asset)
			t.Fatalf("purge exact scratch versions: %v", err)
		}
		if _, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(neighbor), VersionId: aws.String(neighborVersion)}); err != nil {
			t.Fatal("neighbor was not preserved")
		}
		if err := adapter.PurgeObjectVersions(ctx, asset, time.Now()); err != nil {
			t.Fatalf("verified empty retry: %v", err)
		}
	})

	t.Run("enabled lock enforces retention and legal hold", func(t *testing.T) {
		held := asset
		held.ID += "-held"
		held.ObjectKey = objectKey(held.TenantID, held.OwnerID, held.ID)
		bucket := createPurgeScratchBucket(t, ctx, client, true, asset.ObjectKey, held.ObjectKey)
		retainUntil := time.Now().UTC().Add(8 * time.Second).Truncate(time.Second)
		t.Cleanup(func() { time.Sleep(max(0, time.Until(retainUntil.Add(200*time.Millisecond)))) })
		putPurgeScratchVersion(t, ctx, client, bucket, asset.ObjectKey, "governance retained data", "", &retainUntil)
		heldID := putPurgeScratchVersion(t, ctx, client, bucket, held.ObjectKey, "legally held data", types.ObjectLockLegalHoldStatusOn, nil)
		clearHold := func(ctx context.Context) error {
			_, err := client.PutObjectLegalHold(ctx, &s3.PutObjectLegalHoldInput{Bucket: aws.String(bucket), Key: aws.String(held.ObjectKey),
				VersionId: aws.String(heldID), LegalHold: &types.ObjectLockLegalHold{Status: types.ObjectLockLegalHoldStatusOff}})
			return err
		}
		holdCleared := false
		t.Cleanup(func() {
			if holdCleared {
				return
			}
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := clearHold(cleanup); err != nil {
				t.Errorf("clear own scratch legal hold: %s", purgeProviderCode(err))
			}
		})
		for _, item := range []Asset{asset, held} {
			createPurgeScratchMarker(t, ctx, client, bucket, item.ObjectKey)
		}
		adapter, err := NewS3Adapter(client, bucket, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range []Asset{asset, held} {
			if err := adapter.PurgeObjectVersions(ctx, item, scratchPurgeCutoff(t, ctx, adapter, item)); !errors.Is(err, ErrVersionPurgeBlocked) {
				t.Fatalf("protected data was not blocked: %v", err)
			}
			list, err := adapter.InventoryObjectVersions(ctx, item)
			if err != nil || len(list.Entries) != 2 || !list.Entries[1].DeleteMarker {
				t.Fatal("blocked purge did not preserve data and marker")
			}
		}
		if err := clearHold(ctx); err != nil {
			t.Fatalf("clear own scratch hold: %s", purgeProviderCode(err))
		}
		holdCleared = true
		if err := adapter.PurgeObjectVersions(ctx, held, time.Now()); err != nil {
			logPurgeScratchProtection(t, ctx, adapter, client, bucket, held)
			t.Fatalf("purge after clearing own scratch hold: %v", err)
		}
		time.Sleep(max(0, time.Until(retainUntil.Add(200*time.Millisecond))))
		if err := adapter.PurgeObjectVersions(ctx, asset, time.Now()); err != nil {
			t.Fatalf("purge after scratch governance retention elapsed: %v", err)
		}
	})
}

func scratchPurgeCutoff(t *testing.T, ctx context.Context, adapter *S3Adapter, asset Asset) time.Time {
	t.Helper()
	list, err := adapter.InventoryObjectVersions(ctx, asset)
	if err != nil || list.State != VersionInventoryComplete {
		t.Fatalf("read scratch version age: %v", err)
	}
	var newest time.Time
	for _, item := range list.Entries {
		if !item.DeleteMarker && item.LastModified.After(newest) {
			newest = item.LastModified
		}
	}
	// The local container can be slightly ahead of the Go test process.
	// Wait for the actual provider timestamp to pass without changing the
	// cutoff validation or faking the clock used to check provider locks.
	delay := time.Until(newest)
	if delay > 4*time.Second {
		t.Fatalf("MinIO fixture clock is ahead by %s", delay.Round(time.Millisecond))
	}
	time.Sleep(max(0, delay+100*time.Millisecond))
	return time.Now()
}

func logPurgeScratchProtection(t *testing.T, ctx context.Context, adapter *S3Adapter, client *s3.Client, bucket string, asset Asset) {
	t.Helper()
	lock, err := client.GetObjectLockConfiguration(ctx, &s3.GetObjectLockConfigurationInput{Bucket: aws.String(bucket)})
	t.Logf("scratch bucket lock response present=%t, code=%s", lock != nil, purgeProviderCode(err))
	list, err := adapter.InventoryObjectVersions(ctx, asset)
	if err != nil {
		t.Log("scratch listing unavailable")
		return
	}
	for _, entry := range list.Entries {
		if entry.DeleteMarker {
			continue
		}
		b, k, v := aws.String(bucket), aws.String(asset.ObjectKey), aws.String(entry.VersionID)
		head, headErr := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: b, Key: k, VersionId: v})
		ret, retErr := client.GetObjectRetention(ctx, &s3.GetObjectRetentionInput{Bucket: b, Key: k, VersionId: v})
		hold, holdErr := client.GetObjectLegalHold(ctx, &s3.GetObjectLegalHoldInput{Bucket: b, Key: k, VersionId: v})
		t.Logf("data last-modified known=%t, age=%s, null=%t, head-code=%s, head-version-present=%t, head-echo=%t, ret-code=%s, retention-present=%t, hold-code=%s, hold-off=%t",
			!entry.LastModified.IsZero(), time.Since(entry.LastModified).Round(time.Millisecond), entry.VersionID == "null", purgeProviderCode(headErr),
			head != nil && head.VersionId != nil, head != nil && aws.ToString(head.VersionId) == entry.VersionID, purgeProviderCode(retErr), ret != nil && ret.Retention != nil,
			purgeProviderCode(holdErr), hold != nil && hold.LegalHold != nil && hold.LegalHold.Status == types.ObjectLockLegalHoldStatusOff)
	}
}

func createPurgeScratchBucket(t *testing.T, ctx context.Context, client *s3.Client, lock bool, ownKeys ...string) string {
	t.Helper()
	id, err := secureID()
	if err != nil {
		t.Fatal(err)
	}
	bucket := "p4u-version-purge-" + id
	request := &s3.CreateBucketInput{Bucket: aws.String(bucket)}
	if lock {
		request.ObjectLockEnabledForBucket = aws.Bool(true)
	}
	if _, err := client.CreateBucket(ctx, request); err != nil {
		t.Fatalf("create unique scratch bucket: %s", purgeProviderCode(err))
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		for _, key := range ownKeys {
			page, err := client.ListObjectVersions(cleanup, &s3.ListObjectVersionsInput{Bucket: aws.String(bucket), Prefix: aws.String(key)})
			if err != nil || page == nil || aws.ToBool(page.IsTruncated) {
				t.Errorf("list own scratch versions for cleanup: %s", purgeProviderCode(err))
				continue
			}
			remove := func(k, v *string) {
				if aws.ToString(k) == key && validInventoryToken(aws.ToString(v)) {
					if _, err := client.DeleteObject(cleanup, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: k, VersionId: v}); err != nil {
						t.Errorf("remove own scratch version: %s", purgeProviderCode(err))
					}
				}
			}
			for _, version := range page.Versions {
				remove(version.Key, version.VersionId)
			}
			for _, marker := range page.DeleteMarkers {
				remove(marker.Key, marker.VersionId)
			}
		}
		if _, err := client.DeleteBucket(cleanup, &s3.DeleteBucketInput{Bucket: aws.String(bucket)}); err != nil {
			t.Errorf("remove unique scratch bucket: %s", purgeProviderCode(err))
		}
	})
	return bucket
}

func putPurgeScratchVersion(t *testing.T, ctx context.Context, client *s3.Client, bucket, key, payload string, hold types.ObjectLockLegalHoldStatus, retain *time.Time) string {
	t.Helper()
	checksum := md5.Sum([]byte(payload)) // S3 Object Lock upload checksum.
	request := &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: strings.NewReader(payload),
		ContentMD5: aws.String(base64.StdEncoding.EncodeToString(checksum[:])), ObjectLockLegalHoldStatus: hold}
	if retain != nil {
		request.ObjectLockMode, request.ObjectLockRetainUntilDate = types.ObjectLockModeGovernance, retain
	}
	version, err := client.PutObject(ctx, request)
	if err != nil {
		t.Fatalf("write synthetic scratch object: %s", purgeProviderCode(err))
	}
	return aws.ToString(version.VersionId)
}

func createPurgeScratchMarker(t *testing.T, ctx context.Context, client *s3.Client, bucket, key string) {
	t.Helper()
	marker, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil || !aws.ToBool(marker.DeleteMarker) || !validInventoryToken(aws.ToString(marker.VersionId)) {
		t.Fatalf("create own scratch delete marker: %s", purgeProviderCode(err))
	}
}
