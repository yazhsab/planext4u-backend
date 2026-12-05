//go:build integration

package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
)

func TestS3AdapterPresignInspectAndDeleteAgainstObjectStore(t *testing.T) {
	endpoint := os.Getenv("MEDIA_S3_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("MEDIA_S3_TEST_ENDPOINT is not set")
	}
	accessKey, secretKey := os.Getenv("MEDIA_S3_TEST_ACCESS_KEY"), os.Getenv("MEDIA_S3_TEST_SECRET_KEY")
	bucket := os.Getenv("MEDIA_S3_TEST_BUCKET")
	if accessKey == "" || secretKey == "" || bucket == "" {
		t.Fatal("object-store integration credentials are incomplete")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	configuration, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithRegion("ap-south-1"),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(accessKey, secretKey, "")),
	)
	if err != nil {
		t.Fatal(err)
	}
	client := s3.NewFromConfig(configuration, func(options *s3.Options) {
		options.BaseEndpoint, options.UsePathStyle = aws.String(endpoint), true
	})
	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		var apiError smithy.APIError
		if !errors.As(err, &apiError) || (apiError.ErrorCode() != "BucketAlreadyOwnedByYou" && apiError.ErrorCode() != "BucketAlreadyExists") {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	adapter, err := NewS3Adapter(client, bucket, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if err := adapter.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	body := bytes.Repeat([]byte("p4u-media"), 512)
	digest := sha256.Sum256(body)
	metadata := ObjectMetadata{ContentType: "image/jpeg", SizeBytes: int64(len(body)), SHA256: hex.EncodeToString(digest[:])}
	assetID, err := secureID()
	if err != nil {
		t.Fatal(err)
	}
	key := objectKey("d1f47ba2-1ad1-46bf-aa23-2969a9ea656f", "owner", assetID)
	uploadURL, headers, err := adapter.PresignPut(ctx, key, metadata, now.Add(10*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		t.Fatalf("upload status=%d", response.StatusCode)
	}
	overwrite, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range headers {
		overwrite.Header.Set(name, value)
	}
	overwritten, err := http.DefaultClient.Do(overwrite)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, overwritten.Body)
	_ = overwritten.Body.Close()
	if overwritten.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("signed upload overwrote an existing object: status=%d", overwritten.StatusCode)
	}

	actual, err := adapter.Inspect(ctx, key)
	if err != nil || actual != metadata {
		t.Fatalf("metadata=%#v err=%v", actual, err)
	}
	read, err := adapter.ReadForProcessing(ctx, key, int64(len(body)))
	if err != nil || !bytes.Equal(read, body) {
		t.Fatalf("bounded processing GET %v", err)
	}
	if _, err = adapter.ReadForProcessing(ctx, key, int64(len(body)-1)); err == nil {
		t.Fatal("processing GET exceeded its actual byte bound")
	}
	processed := []byte("synthetic sanitized bytes owned by the media processor")
	processedDigest := sha256.Sum256(processed)
	processedKey := key + "/" + VisualProcessingVersion + "/" + hex.EncodeToString(processedDigest[:])
	defer func() { _ = adapter.Delete(context.Background(), processedKey) }()
	for range 2 {
		if err = adapter.ReplaceProcessed(ctx, processedKey, "image/png", processed); err != nil {
			t.Fatalf("immutable processing PUT/replay %v", err)
		}
	}
	if err = adapter.ReplaceProcessed(ctx, processedKey, "image/png", []byte("different bytes")); err == nil {
		t.Fatal("different processing bytes overwrote the same key")
	}
	if stored, err := adapter.ReadForProcessing(ctx, processedKey, int64(len(processed))); err != nil || !bytes.Equal(stored, processed) {
		t.Fatalf("processed object changed %v", err)
	}
	if original, err := adapter.ReadForProcessing(ctx, key, int64(len(body))); err != nil || !bytes.Equal(original, body) {
		t.Fatalf("processing overwrote original upload %v", err)
	}
	// External blur/audio processors receive a separately sealed source, never
	// the signed upload path. Exercise actual conditional S3 PUT/GET for every
	// accepted private source type; a memory-only worker fixture cannot detect a
	// visual-only guard accidentally blocking these production copies.
	privateKeys := []string{}
	for _, contentType := range []string{"image/jpeg", "image/png", "audio/mp4", "audio/aac", "audio/m4a", "audio/x-m4a"} {
		privateSource := []byte("synthetic scanned private processor source: " + contentType)
		privateDigest := sha256.Sum256(privateSource)
		privateKey := key + "/" + PrivateProcessingVersion + "/" + hex.EncodeToString(privateDigest[:])
		privateKeys = append(privateKeys, privateKey)
		defer func() { _ = adapter.Delete(context.Background(), privateKey) }()
		for range 2 {
			if err = adapter.ReplaceProcessed(ctx, privateKey, contentType, privateSource); err != nil {
				t.Fatalf("private-v1 source copy/replay %s: %v", contentType, err)
			}
		}
		if stored, err := adapter.ReadForProcessing(ctx, privateKey, int64(len(privateSource))); err != nil || !bytes.Equal(stored, privateSource) {
			t.Fatalf("private-v1 source changed %s: %v", contentType, err)
		}
		if err = adapter.ReplaceProcessed(ctx, privateKey, contentType, []byte("different source")); err == nil {
			t.Fatalf("private-v1 copy accepted another source checksum %s", contentType)
		}
		if err = adapter.ReplaceProcessed(ctx, privateKey, "application/pdf", privateSource); err == nil {
			t.Fatal("private-v1 copy accepted a non-private processor type")
		}
	}
	// Exercise a real precondition failure against a conflicting existing key,
	// rather than only rejecting a client hash mismatch before the S3 request.
	expected := []byte("expected future sanitized object")
	expectedDigest := sha256.Sum256(expected)
	conflictKey := key + "/" + VisualProcessingVersion + "/" + hex.EncodeToString(expectedDigest[:])
	conflicting := []byte("already existing conflicting object")
	conflictingDigest := sha256.Sum256(conflicting)
	if _, err = client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(conflictKey), Body: bytes.NewReader(conflicting), ContentType: aws.String("image/png"), Metadata: map[string]string{"sha256": hex.EncodeToString(conflictingDigest[:])}}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = adapter.Delete(context.Background(), conflictKey) }()
	if err = adapter.ReplaceProcessed(ctx, conflictKey, "image/png", expected); err == nil {
		t.Fatal("real conditional PUT accepted a conflicting existing object")
	}
	if stored, err := adapter.ReadForProcessing(ctx, conflictKey, int64(len(conflicting))); err != nil || !bytes.Equal(stored, conflicting) {
		t.Fatalf("conflicting object was overwritten %v", err)
	}
	neighborKey := key + "-neighbor/visual-v1/" + hex.EncodeToString(digest[:])
	if _, err = client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(neighborKey), Body: bytes.NewReader(body), ContentType: aws.String("image/jpeg"), Metadata: map[string]string{"sha256": metadata.SHA256}}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = adapter.Delete(context.Background(), neighborKey) }()
	if err := adapter.DeleteAssetObjects(ctx, "d1f47ba2-1ad1-46bf-aa23-2969a9ea656f", "owner", assetID); err != nil {
		t.Fatal(err)
	}
	for _, removedKey := range append(privateKeys, key, processedKey, conflictKey) {
		if _, err = adapter.Inspect(ctx, removedKey); err == nil {
			t.Fatalf("current private object survived cleanup: %s", removedKey)
		}
	}
	if stored, err := adapter.ReadForProcessing(ctx, neighborKey, int64(len(body))); err != nil || !bytes.Equal(stored, body) {
		t.Fatalf("cleanup escaped exact asset namespace: %v", err)
	}
	if err = adapter.DeleteAssetObjects(ctx, "d1f47ba2-1ad1-46bf-aa23-2969a9ea656f", "owner/other", assetID); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("cleanup accepted an unscoped owner: %v", err)
	}
}
