//go:build integration

package media_test

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"errors"
	"io"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

func TestPostgresUnusedDeliverySignatureErasureAgainstIsolatedMinIO(t *testing.T) {
	const databaseEnv = "PRIVATE_MEDIA_UNUSED_DELIVERY_SIGNATURE_MINIO_DATABASE_TEST_URL"
	dsn, endpoint := os.Getenv(databaseEnv), os.Getenv("MEDIA_VERSION_PURGE_TEST_ENDPOINT")
	if dsn == "" || endpoint == "" {
		t.Skip("requires a disposable PostgreSQL database and isolated loopback MinIO")
	}
	database, dbErr := url.Parse(dsn)
	storage, storageErr := url.Parse(endpoint)
	if dbErr != nil || storageErr != nil || database.Hostname() != "127.0.0.1" ||
		!regexp.MustCompile(`^/p4u_media_signature_s3_[a-f0-9]{32}$`).MatchString(database.Path) ||
		storage.Scheme != "http" || storage.Hostname() != "127.0.0.1" || storage.Port() == "" || storage.Port() == "9000" ||
		storage.User != nil || storage.Path != "" || storage.RawQuery != "" || storage.Fragment != "" {
		t.Fatal("delivery signature purge requires scratch PostgreSQL and a distinct loopback MinIO listener")
	}
	f := newExpiredErasureFixture(t, databaseEnv)
	f.enableUnusedSignatureErasure()
	asset := f.closedDeliverySignature(f.subject, "IN", false)
	neighbor := asset.ObjectKey + "-neighbor"
	client, bucket := newSignatureObjectLockScratchBucket(t, f.ctx, endpoint, asset.ObjectKey, neighbor)
	adapter, err := media.NewS3Adapter(client, bucket, time.Now)
	if err != nil || adapter.VersionPurgeReady(f.ctx) != nil {
		t.Fatalf("isolated versioned storage unavailable: %v", err)
	}
	put := func(key, payload string, hold types.ObjectLockLegalHoldStatus) string {
		t.Helper()
		checksum := md5.Sum([]byte(payload)) // Required request checksum for S3 Object Lock.
		out, err := client.PutObject(f.ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key),
			Body: strings.NewReader(payload), ContentType: aws.String("image/png"),
			ContentMD5: aws.String(base64.StdEncoding.EncodeToString(checksum[:])), ObjectLockLegalHoldStatus: hold})
		if err != nil || out == nil || aws.ToString(out.VersionId) == "" {
			t.Fatalf("scratch upload did not produce a version: %v", err)
		}
		return *out.VersionId
	}
	heldID := put(asset.ObjectKey, "synthetic held signature version", types.ObjectLockLegalHoldStatusOn)
	holdActive := true
	setHoldOff := func(ctx context.Context) error {
		_, err := client.PutObjectLegalHold(ctx, &s3.PutObjectLegalHoldInput{Bucket: aws.String(bucket),
			Key: aws.String(asset.ObjectKey), VersionId: aws.String(heldID),
			LegalHold: &types.ObjectLockLegalHold{Status: types.ObjectLockLegalHoldStatusOff}})
		return err
	}
	t.Cleanup(func() {
		if holdActive {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := setHoldOff(ctx); err != nil {
				t.Error("could not clear only the test-created legal hold")
			}
		}
	})
	latestID := put(asset.ObjectKey, "synthetic current signature version", types.ObjectLockLegalHoldStatusOff)
	const neighborPayload = "synthetic neighbor bytes"
	neighborID := put(neighbor, neighborPayload, types.ObjectLockLegalHoldStatusOff)
	marker, err := client.DeleteObject(f.ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(asset.ObjectKey)})
	if err != nil || marker == nil || !aws.ToBool(marker.DeleteMarker) || aws.ToString(marker.VersionId) == "" {
		t.Fatalf("scratch delete marker was not created: %v", err)
	}
	inventory := func() []media.ObjectVersionEntry {
		t.Helper()
		state, err := adapter.InventoryObjectVersions(f.ctx, asset)
		if err != nil || state.State != media.VersionInventoryComplete || state.BucketVersioning != types.BucketVersioningStatusEnabled {
			t.Fatalf("exact scratch inventory unavailable: %v", err)
		}
		return state.Entries
	}
	before := inventory()
	if len(before) != 3 {
		t.Fatal("target must have two data versions and a delete marker")
	}
	var newest time.Time
	expected := map[string]bool{heldID: false, latestID: false, *marker.VersionId: true}
	for _, entry := range before {
		marker, exists := expected[entry.VersionID]
		if !exists || marker != entry.DeleteMarker || entry.LastModified.IsZero() {
			t.Fatal("exact scratch version inventory does not match fixture")
		}
		if !entry.DeleteMarker && entry.LastModified.After(newest) {
			newest = entry.LastModified
		}
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		var databaseNow time.Time
		if err := f.root.QueryRow(f.ctx, `SELECT clock_timestamp()`).Scan(&databaseNow); err != nil {
			t.Fatal(err)
		}
		if newest.Before(databaseNow) && newest.Before(time.Now()) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("scratch clocks could not establish a safe zero-day cutoff")
		}
		time.Sleep(25 * time.Millisecond)
	}

	var calls int
	var providerCutoff time.Time
	var providerErr error
	worker, err := media.NewUnusedDeliverySignatureErasureWorker(f.repo, privateMediaPurgeFixture(func(ctx context.Context, authorized media.Asset, cutoff time.Time) error {
		if authorized.ID != asset.ID || authorized.TenantID != asset.TenantID || authorized.Country != "IN" ||
			authorized.OwnerID != f.subject || authorized.Purpose != media.PurposeDeliverySignature || authorized.ResourceID != asset.ResourceID ||
			authorized.ObjectKey != asset.ObjectKey || authorized.State != media.StateDeleted || authorized.Version != 4 {
			t.Error("worker did not pass the exact authorized signature tombstone")
			return media.ErrInvalidRequest
		}
		calls++
		providerCutoff = cutoff
		providerErr = adapter.PurgeObjectVersions(ctx, authorized, cutoff)
		return providerErr
	}), time.Second)
	if err != nil || worker.Ready(f.ctx) != nil {
		t.Fatalf("isolated signature worker unavailable: %v", err)
	}
	approve := func(previousRevision, days int) string {
		t.Helper()
		f.policy(previousRevision, days)
		change := f.apply(erasurepolicy.EraseUnusedDeliverySignatures, f.subject, f.erasePayload(previousRevision+1))
		f.signatureStatus(change.ID, "QUEUED")
		return change.ID
	}
	run := func(expectedCalls int) {
		t.Helper()
		if did, err := worker.RunOnce(f.ctx); !did || err != nil || calls != expectedCalls {
			t.Fatalf("signature worker did not reach the exact provider: claimed=%t calls=%d err=%v", did, calls, err)
		}
	}
	retained := func(change string) {
		t.Helper()
		f.signatureStatus(change, "BLOCKED")
		if !errors.Is(providerErr, media.ErrVersionPurgeBlocked) || !slices.Equal(inventory(), before) {
			t.Fatal("blocked worker changed existing exact data versions or the delete marker")
		}
	}
	first := approve(0, 1)
	run(1)
	if !providerCutoff.Before(newest) {
		t.Fatal("one-day retention did not reach the provider with the earlier cutoff")
	}
	retained(first)
	t.Log("one-day retention blocked the real provider and preserved both data versions and the delete marker")

	assertHold := func(want types.ObjectLockLegalHoldStatus) {
		t.Helper()
		hold, err := client.GetObjectLegalHold(f.ctx, &s3.GetObjectLegalHoldInput{Bucket: aws.String(bucket),
			Key: aws.String(asset.ObjectKey), VersionId: aws.String(heldID)})
		if err != nil || hold == nil || hold.LegalHold == nil || hold.LegalHold.Status != want {
			t.Fatalf("MinIO did not report the exact version's legal hold: %v", err)
		}
	}
	assertHold(types.ObjectLockLegalHoldStatusOn)
	second := approve(1, 0)
	run(2)
	if providerCutoff.Before(newest) {
		t.Fatal("legal hold gate did not clear the provider age cutoff")
	}
	retained(second)
	assertHold(types.ObjectLockLegalHoldStatusOn)
	t.Log("real MinIO legal hold blocked the age-eligible worker before any explicit version removal")

	if err := setHoldOff(f.ctx); err != nil {
		t.Fatalf("could not clear only the test-created legal hold: %v", err)
	}
	assertHold(types.ObjectLockLegalHoldStatusOff)
	holdActive = false
	third := approve(2, 0)
	run(3)
	if providerErr != nil || len(inventory()) != 0 {
		t.Fatal("worker did not verify complete exact-key version removal")
	}
	for _, change := range []string{first, second, third} {
		f.signatureStatus(change, "VERIFIED")
	}
	if did, err := worker.RunOnce(f.ctx); did || err != nil || calls != 3 {
		t.Fatalf("verified signature was claimed again: %t, %v", did, err)
	}
	listing, err := client.ListObjectVersions(f.ctx, &s3.ListObjectVersionsInput{Bucket: aws.String(bucket), Prefix: aws.String(asset.ObjectKey)})
	if err != nil || listing == nil || aws.ToBool(listing.IsTruncated) || len(listing.DeleteMarkers) != 0 || len(listing.Versions) != 1 ||
		aws.ToString(listing.Versions[0].Key) != neighbor || aws.ToString(listing.Versions[0].VersionId) != neighborID {
		t.Fatal("final provider listing did not preserve exactly the neighboring version")
	}
	get, err := client.GetObject(f.ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(neighbor), VersionId: aws.String(neighborID)})
	if err != nil || get == nil {
		t.Fatal("neighbor version was unavailable after purge")
	}
	body, err := io.ReadAll(io.LimitReader(get.Body, 1024))
	get.Body.Close()
	if err != nil || string(body) != neighborPayload {
		t.Fatal("neighbor payload changed")
	}
	t.Log("independent reapproval verified the exact signature's complete purge and preserved the neighboring version and bytes")
}

func newSignatureObjectLockScratchBucket(t *testing.T, ctx context.Context, endpoint string, keys ...string) (*s3.Client, string) {
	t.Helper()
	credential := func(name string) string {
		raw, err := os.ReadFile(os.Getenv(name))
		if err != nil || strings.TrimSpace(string(raw)) == "" {
			t.Fatal("isolated MinIO credentials unavailable")
		}
		return strings.TrimSpace(string(raw))
	}
	client := s3.New(s3.Options{Region: "ap-south-1", BaseEndpoint: aws.String(endpoint), UsePathStyle: true, Retryer: aws.NopRetryer{},
		Credentials: credentials.NewStaticCredentialsProvider(credential("MEDIA_VERSION_PURGE_TEST_ACCESS_KEY_FILE"), credential("MEDIA_VERSION_PURGE_TEST_SECRET_KEY_FILE"), "")})
	bucket := "p4u-signature-scratch-" + uuid.NewString()
	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket), ObjectLockEnabledForBucket: aws.Bool(true)}); err != nil {
		t.Fatalf("could not create the unique Object Lock scratch bucket: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, key := range keys {
			versions, err := client.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String(bucket), Prefix: aws.String(key)})
			if err != nil || versions == nil || aws.ToBool(versions.IsTruncated) {
				t.Error("could not list only the test-created scratch versions")
				continue
			}
			remove := func(k, version *string) {
				if aws.ToString(k) == key && aws.ToString(version) != "" {
					if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: k, VersionId: version}); err != nil {
						t.Error("could not remove a test-created scratch version")
					}
				}
			}
			for _, version := range versions.Versions {
				remove(version.Key, version.VersionId)
			}
			for _, marker := range versions.DeleteMarkers {
				remove(marker.Key, marker.VersionId)
			}
		}
		if _, err := client.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String(bucket)}); err != nil {
			t.Error("could not remove the unique scratch bucket")
			return
		}
		t.Log("unique Object Lock scratch bucket and its fixture versions removed")
	})
	return client, bucket
}
