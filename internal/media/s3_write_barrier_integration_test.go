//go:build integration

package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
)

func barrierScratchClient(t *testing.T) *s3.Client {
	t.Helper()
	endpoint := os.Getenv("MEDIA_S3_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("isolated loopback MinIO fixture was not set")
	}
	uri, err := url.Parse(endpoint)
	if err != nil || uri.Scheme != "http" || uri.Hostname() != "127.0.0.1" || uri.Port() == "" || uri.Port() == "9000" ||
		uri.User != nil || uri.Path != "" || uri.RawQuery != "" || uri.Fragment != "" {
		t.Fatal("barrier fixture requires a separate disposable loopback MinIO listener")
	}
	return s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(endpoint), UsePathStyle: true,
		Retryer: aws.NopRetryer{}, Credentials: credentials.NewStaticCredentialsProvider(
			os.Getenv("MEDIA_S3_TEST_ACCESS_KEY"), os.Getenv("MEDIA_S3_TEST_SECRET_KEY"), "")})
}

func TestS3ConditionalBarrierAgainstMinIO(t *testing.T) {
	client := barrierScratchClient(t)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	asset := Asset{ID: uuid.NewString(), TenantID: uuid.NewString(), OwnerID: uuid.NewString(), Country: "IN"}
	key := objectKey(asset.TenantID, asset.OwnerID, asset.ID)
	asset.ObjectKey, asset.Purpose, asset.State, asset.Version = key, PurposeIdentityDocument, StateDeleted, 2
	neighbor := key + "-neighbor"
	bucket := createPurgeScratchBucket(t, ctx, client, false, key, neighbor)
	if _, err := client.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String(bucket),
		VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled}}); err != nil {
		t.Fatalf("enable isolated versioning: %s", purgeProviderCode(err))
	}
	putPurgeScratchVersion(t, ctx, client, bucket, key, "old synthetic bytes", "", nil)
	createPurgeScratchMarker(t, ctx, client, bucket, key)
	putPurgeScratchVersion(t, ctx, client, bucket, neighbor, "neighbor synthetic bytes", "", nil)
	adapter, err := NewS3Adapter(client, bucket, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	purger := &S3PrivateBarrierPurger{store: adapter, tenant: uuid.MustParse(asset.TenantID), seal: []byte(strings.Repeat("s", 32))}
	seal := purger.sealFor(key)
	payload := strings.Repeat("late synthetic payload", 1<<16)
	checksum := sha256.Sum256([]byte(payload))
	signed, headers, err := adapter.PresignPut(ctx, key, ObjectMetadata{
		ContentType: "image/png", SizeBytes: int64(len(payload)), SHA256: hex.EncodeToString(checksum[:]),
	}, time.Now().Add(3*time.Minute))
	if err != nil {
		t.Fatal("presign scratch late writer")
	}
	transport := &http.Transport{ExpectContinueTimeout: 3 * time.Second}
	defer transport.CloseIdleConnections()
	httpClient := &http.Client{Transport: transport}
	makePut := func(ctx context.Context, body io.Reader) *http.Request {
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, signed, body)
		if err != nil {
			t.Fatal("build scratch upload")
		}
		req.ContentLength = int64(len(payload))
		for name, value := range headers {
			req.Header.Set(name, value)
		}
		return req
	}
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	admitted, sent, finish := make(chan struct{}, 1), make(chan struct{}), make(chan struct{})
	go func() {
		if _, err := io.WriteString(writer, payload[:16<<10]); err == nil {
			close(sent)
			select {
			case <-finish:
				_, _ = io.WriteString(writer, payload[16<<10:])
			case <-ctx.Done():
			}
		}
		writer.Close()
	}()
	requestCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		Got100Continue: func() { admitted <- struct{}{} },
	})
	inflight := makePut(requestCtx, reader)
	inflight.Header.Set("Expect", "100-continue")
	completed := make(chan int, 1)
	go func() {
		resp, err := httpClient.Do(inflight)
		if err != nil {
			completed <- 0
			return
		}
		resp.Body.Close()
		completed <- resp.StatusCode
	}()
	for _, observed := range []<-chan struct{}{admitted, sent} {
		select {
		case <-observed:
		case <-ctx.Done():
			t.Fatal("provider did not admit and receive the first part of the late PUT")
		}
	}
	putBarrier := func(ctx context.Context, etag string) (*s3.PutObjectOutput, error) {
		request := &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: strings.NewReader(""),
			ContentLength: aws.Int64(0), ContentType: aws.String(barrierContentType), Metadata: map[string]string{barrierMetadataKey: seal}}
		if etag == "" {
			request.IfNoneMatch = aws.String("*")
		} else {
			request.IfMatch = aws.String(etag)
		}
		return client.PutObject(ctx, request)
	}
	barrierCtx, barrierCancel := context.WithTimeout(ctx, 500*time.Millisecond)
	barrier, err := putBarrier(barrierCtx, "")
	barrierCancel()
	close(finish)
	var lateStatus int
	select {
	case lateStatus = <-completed:
	case <-ctx.Done():
		t.Fatal("late writer did not finish")
	}
	wantVersions := 3
	switch {
	case err == nil && (lateStatus == http.StatusPreconditionFailed || lateStatus == http.StatusConflict):
		t.Log("barrier won the conditional race and the admitted late PUT was rejected")
	case errors.Is(err, context.DeadlineExceeded) && lateStatus == http.StatusOK:
		// This MinIO release serializes conditional PUTs on one key. A
		// timed-out attempt must leave provider data untouched. A later
		// attempt has to consider the newly committed version's retention.
		current, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		if err != nil || current == nil || aws.ToInt64(current.ContentLength) != int64(len(payload)) || aws.ToString(current.ETag) == "" {
			t.Fatal("late writer did not remain current after the barrier attempt timed out")
		}
		if _, err := putBarrier(ctx, ""); purgeProviderCode(err) != "PreconditionFailed" {
			t.Fatal("stale create-if-absent barrier did not fail closed")
		}
		barrier, err = putBarrier(ctx, aws.ToString(current.ETag))
		if err != nil {
			t.Fatalf("conditional replace of the settled disposable writer failed: %s", purgeProviderCode(err))
		}
		wantVersions++
		t.Log("MinIO serialized the admitted late PUT, blocked the stale create-only attempt, and accepted a fresh conditional replacement after settlement")
	default:
		t.Fatalf("unexpected conditional race result: barrier error=%s late PUT HTTP %d", purgeProviderCode(err), lateStatus)
	}
	if barrier == nil || !validInventoryToken(aws.ToString(barrier.VersionId)) {
		t.Fatal("provider did not install a numbered barrier version")
	}
	page, err := client.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String(bucket), Prefix: aws.String(key)})
	if err != nil || page == nil || aws.ToBool(page.IsTruncated) || len(page.Versions) != wantVersions || len(page.DeleteMarkers) != 1 {
		t.Fatal("unexpected isolated version inventory")
	}
	if err := purger.purgeFencedVersions(ctx, asset, time.Now().Add(-time.Hour)); !errors.Is(err, ErrVersionPurgeBlocked) {
		t.Fatal("barrier-aware purge accepted data newer than the approved cutoff")
	}
	cutoff := scratchPurgeCutoff(t, ctx, adapter, asset)
	if err := purger.purgeFencedVersions(ctx, asset, cutoff); err != nil {
		t.Fatalf("barrier-aware purge failed: %v", err)
	}
	if err := purger.purgeFencedVersions(ctx, asset, cutoff); err != nil {
		t.Fatalf("barrier-aware replay failed: %v", err)
	}
	head, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil || head == nil || aws.ToString(head.VersionId) != aws.ToString(barrier.VersionId) ||
		!validBarrier(head, seal) {
		t.Fatal("deleting historical versions displaced the current empty barrier")
	}
	retry, err := httpClient.Do(makePut(ctx, strings.NewReader(payload)))
	if err != nil || retry == nil {
		t.Fatal("retry could not reach isolated provider")
	}
	retry.Body.Close()
	if retry.StatusCode != http.StatusPreconditionFailed && retry.StatusCode != http.StatusConflict {
		t.Fatalf("presigned retry resurrected the exact key: HTTP %d", retry.StatusCode)
	}
	page, err = client.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String(bucket), Prefix: aws.String(key)})
	if err != nil || page == nil || len(page.Versions) != 2 || len(page.DeleteMarkers) != 0 {
		t.Fatal("isolated provider listing did not preserve exactly the barrier and neighbor")
	}
	t.Log("real MinIO admitted a presigned upload with HTTP 100 Continue and kept the current barrier across exact historical version deletion; subsequent presigned retry was rejected")
}

func TestS3BarrierPolicyBoundaryAgainstMinIO(t *testing.T) {
	client := barrierScratchClient(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	tenant, owner, id := uuid.New(), uuid.NewString(), uuid.NewString()
	key := objectKey(tenant.String(), owner, id)
	asset := Asset{ID: id, TenantID: tenant.String(), OwnerID: owner, Country: "IN",
		ObjectKey: key, Purpose: PurposeIdentityDocument, State: StateDeleted, Version: 2}
	bucket := createPurgeScratchBucket(t, ctx, client, true, key)
	cfg := S3PrivateBarrierConfig{Bucket: bucket, TenantID: tenant, UploadRoleARN: "arn:aws:iam::012345678901:role/p4u-fixture-upload",
		WorkerRoleARN: "arn:aws:iam::012345678901:role/p4u-fixture-worker", SealKey: []byte(strings.Repeat("t", 32))}
	if _, err := NewS3PrivateBarrierPurger(ctx, client, cfg, time.Now); !errors.Is(err, ErrPrivateUploadWriteFenceRequired) {
		t.Fatal("versioned locked bucket without the exact write policy enabled the barrier path")
	}
	policy, err := S3PrivateBarrierBucketPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = client.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: aws.String(bucket), Policy: aws.String(string(policy))}); err == nil {
		// Remove only our isolated bucket policy before fixture cleanup.
		if _, err := client.DeleteBucketPolicy(ctx, &s3.DeleteBucketPolicyInput{Bucket: aws.String(bucket)}); err != nil {
			t.Fatal("remove isolated write barrier policy")
		}
		t.Fatal("MinIO accepted the AWS policy; provider-specific enforcement needs a new acceptance test")
	}
	if purgeProviderCode(err) != "MalformedPolicy" {
		t.Fatalf("MinIO policy incompatibility was not confirmed: %s", purgeProviderCode(err))
	}
	t.Logf("pinned MinIO rejected the AWS bucket policy: %s", purgeProviderCode(err))

	// Test the isolated storage mechanics directly. The public constructor
	// still denies activation without the provider-enforced AWS policy.
	store, err := NewS3Adapter(client, bucket, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	purger := &S3PrivateBarrierPurger{store: store, tenant: tenant, seal: cfg.SealKey}
	holdID := putPurgeScratchVersion(t, ctx, client, bucket, key, "synthetic legally held version", types.ObjectLockLegalHoldStatusOn, nil)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := client.PutObjectLegalHold(cleanup, &s3.PutObjectLegalHoldInput{Bucket: aws.String(bucket), Key: aws.String(key),
			VersionId: aws.String(holdID), LegalHold: &types.ObjectLockLegalHold{Status: types.ObjectLockLegalHoldStatusOff}})
		if err != nil && purgeProviderCode(err) != "NoSuchVersion" && purgeProviderCode(err) != "NoSuchKey" {
			t.Error("clear isolated fixture hold")
		}
	})
	cutoff := scratchPurgeCutoff(t, ctx, store, asset)
	if err := purger.purgeFencedVersions(ctx, asset, cutoff); !errors.Is(err, ErrVersionPurgeBlocked) {
		t.Fatal("an authoritative hold did not prevent initial barrier placement")
	}
	head, err := purger.current(ctx, key)
	if err != nil || head == nil || aws.ToString(head.VersionId) != holdID {
		t.Fatal("blocked attempt changed the held current object")
	}
	if _, err := client.PutObjectLegalHold(ctx, &s3.PutObjectLegalHoldInput{Bucket: aws.String(bucket), Key: aws.String(key),
		VersionId: aws.String(holdID), LegalHold: &types.ObjectLockLegalHold{Status: types.ObjectLockLegalHoldStatusOff}}); err != nil {
		t.Fatal("clear isolated fixture hold before authorized mechanics test")
	}
	// Lose the acknowledgement only after the real provider has installed
	// the barrier. No payload deletion may occur until a fresh retry proves it.
	options := client.Options()
	options.HTTPClient = barrierHTTPDoer(func(req *http.Request) (*http.Response, error) {
		response, err := http.DefaultClient.Do(req)
		if err == nil && req.Method == http.MethodPut && req.Header.Get("X-Amz-Meta-"+barrierMetadataKey) != "" && response.StatusCode == http.StatusOK {
			response.Body.Close()
			return nil, errors.New("synthetic lost barrier acknowledgement")
		}
		return response, err
	})
	lostAckStore, err := NewS3Adapter(s3.New(options), bucket, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	lostAckPurger := &S3PrivateBarrierPurger{store: lostAckStore, tenant: tenant, seal: cfg.SealKey}
	if err := lostAckPurger.purgeFencedVersions(ctx, asset, cutoff); !errors.Is(err, ErrDependency) {
		t.Fatal("unacknowledged barrier write was reported as verified")
	}
	head, err = purger.current(ctx, key)
	if err != nil || !validBarrier(head, purger.sealFor(key)) {
		t.Fatal("real provider did not persist the unacknowledged barrier")
	}
	barrierID := aws.ToString(head.VersionId)
	if _, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), VersionId: aws.String(holdID)}); err != nil {
		t.Fatal("payload was removed before a known current barrier")
	}
	if err := purger.purgeFencedVersions(ctx, asset, cutoff); err != nil {
		t.Fatalf("conditional protected-bucket barrier and purge failed: %v", err)
	}
	head, err = purger.current(ctx, key)
	if err != nil || !validBarrier(head, purger.sealFor(key)) || aws.ToString(head.VersionId) != barrierID {
		t.Fatal("production barrier write did not preserve the empty verified current object")
	}
	t.Log("legal hold prevented placement, lost barrier acknowledgement left the payload intact, and retry purged it while preserving the same verified barrier")
}
