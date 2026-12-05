package media

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func TestS3ProxyDoesNotSignMutableCompressionHeader(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization := r.Header.Get("Authorization")
		if !strings.Contains(authorization, "AWS4-HMAC-SHA256") || strings.Contains(authorization, "accept-encoding") {
			t.Errorf("S3 request must be authenticated without signing proxy compression headers")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	client := s3.NewFromConfig(aws.Config{Region: "ap-south-1", Credentials: credentials.NewStaticCredentialsProvider("test-access", "test-secret", "")}, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(server.URL)
		o.UsePathStyle = true
		o.APIOptions = append(o.APIOptions, ProxyCompatibleS3)
	})
	if _, err := client.HeadBucket(context.Background(), &s3.HeadBucketInput{Bucket: aws.String("private-media")}); err != nil {
		t.Fatal(err)
	}
	adapter, err := NewS3Adapter(client, "private-media", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = adapter.PresignPut(context.Background(), objectKey("tenant", "owner", "asset"), ObjectMetadata{ContentType: "image/png", SizeBytes: 100, SHA256: strings.Repeat("a", 64)}, time.Now().Add(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.Present(context.Background(), objectKey("tenant", "owner", "asset"), "image/png", time.Now().Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
}
