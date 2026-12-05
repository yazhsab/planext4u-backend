package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"io"
	"sync"
	"testing"
	"time"
)

type processingS3Fixture struct {
	mu             sync.Mutex
	payload        []byte
	metadata       map[string]string
	contentType    string
	writes         int
	conditional    bool
	lengthOverride *int64
}

func (*processingS3Fixture) HeadBucket(context.Context, *s3.HeadBucketInput, ...func(*s3.Options)) (*s3.HeadBucketOutput, error) {
	return &s3.HeadBucketOutput{}, nil
}
func (*processingS3Fixture) DeleteObject(context.Context, *s3.DeleteObjectInput, ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	return &s3.DeleteObjectOutput{}, nil
}
func (s *processingS3Fixture) HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &s3.HeadObjectOutput{ContentType: aws.String(s.contentType), ContentLength: aws.Int64(int64(len(s.payload))), Metadata: s.metadata}, nil
}
func (s *processingS3Fixture) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	size := aws.Int64(int64(len(s.payload)))
	if s.lengthOverride != nil {
		size = s.lengthOverride
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(append([]byte{}, s.payload...))), ContentLength: size, Metadata: s.metadata}, nil
}
func (s *processingS3Fixture) PutObject(_ context.Context, input *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conditional = aws.ToString(input.IfNoneMatch) == "*"
	if s.payload != nil {
		return nil, &smithy.GenericAPIError{Code: "PreconditionFailed"}
	}
	value, err := io.ReadAll(input.Body)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(value)
	if aws.ToString(input.ChecksumSHA256) != base64.StdEncoding.EncodeToString(digest[:]) {
		return nil, ErrInvalidRequest
	}
	s.payload, s.metadata, s.contentType = value, input.Metadata, aws.ToString(input.ContentType)
	s.writes++
	return &s3.PutObjectOutput{}, nil
}
func TestS3ProcessedOutputIsConditionalImmutableAndRetryable(t *testing.T) {
	client := &processingS3Fixture{}
	adapter := &S3Adapter{client: client, bucket: "private-images", clock: time.Now}
	payload := []byte("actual processed content")
	digest := sha256.Sum256(payload)
	key := "tenants/tenant/owners/owner/assets/asset/visual-v1/" + hex.EncodeToString(digest[:])
	var group sync.WaitGroup
	failures := make(chan error, 8)
	for range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			if err := adapter.ReplaceProcessed(context.Background(), key, "image/png", payload); err != nil {
				failures <- err
			}
		}()
	}
	group.Wait()
	close(failures)
	for err := range failures {
		t.Fatal(err)
	}
	if client.writes != 1 || !client.conditional {
		t.Fatalf("output overwrites=%d conditional=%v", client.writes, client.conditional)
	}
	if err := adapter.ReplaceProcessed(context.Background(), "tenants/tenant/owners/owner/assets/asset", "image/png", payload); err == nil {
		t.Fatal("mutable upload path was overwritten")
	}
	client.contentType = "image/jpeg"
	if err := adapter.ReplaceProcessed(context.Background(), key, "image/png", payload); err == nil {
		t.Fatal("mismatched existing object accepted")
	}
}
func TestS3ProcessingReadsBoundActualBodyAndVerifyHash(t *testing.T) {
	client := &processingS3Fixture{payload: []byte("0123456789"), lengthOverride: aws.Int64(1)}
	adapter := &S3Adapter{client: client, bucket: "private-images", clock: time.Now}
	if _, err := adapter.ReadForProcessing(context.Background(), "tenants/tenant/owners/owner/assets/asset", 5); err == nil {
		t.Fatal("false content-length bypassed byte bound")
	}
	client.lengthOverride = nil
	client.metadata = map[string]string{"sha256": "incorrect"}
	if _, err := adapter.ReadForProcessing(context.Background(), "tenants/tenant/owners/owner/assets/asset", 20); err == nil {
		t.Fatal("actual body hash mismatch accepted")
	}
	digest := sha256.Sum256(client.payload)
	client.metadata["sha256"] = hex.EncodeToString(digest[:])
	if payload, err := adapter.ReadForProcessing(context.Background(), "tenants/tenant/owners/owner/assets/asset", 20); err != nil || !bytes.Equal(payload, client.payload) {
		t.Fatalf("actual read %v", err)
	}
}

func TestS3PrivateProcessorSourceCopyUsesImmutableChecksumBoundKey(t *testing.T) {
	for _, contentType := range []string{"image/jpeg", "image/png", "audio/mp4", "audio/aac", "audio/m4a", "audio/x-m4a"} {
		t.Run(contentType, func(t *testing.T) {
			client := &processingS3Fixture{}
			adapter := &S3Adapter{client: client, bucket: "private-media", clock: time.Now}
			payload := []byte("scanned source for external protected processor")
			digest := sha256.Sum256(payload)
			key := "tenants/tenant/owners/owner/assets/asset/" + PrivateProcessingVersion + "/" + hex.EncodeToString(digest[:])
			if err := adapter.ReplaceProcessed(context.Background(), key, contentType, payload); err != nil {
				t.Fatalf("server-only source seal unavailable: %v", err)
			}
			if err := adapter.ReplaceProcessed(context.Background(), key, contentType, payload); err != nil || client.writes != 1 || !client.conditional {
				t.Fatalf("source seal retry overwrote output: writes=%d conditional=%v err=%v", client.writes, client.conditional, err)
			}
			if err := adapter.ReplaceProcessed(context.Background(), key, contentType, []byte("replacement")); !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("private source key accepted a different payload checksum: %v", err)
			}
			if err := adapter.ReplaceProcessed(context.Background(), key, "application/pdf", payload); !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("private source key accepted an unsupported purpose type: %v", err)
			}
		})
	}
}
