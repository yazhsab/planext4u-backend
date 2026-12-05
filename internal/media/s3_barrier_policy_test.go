package media

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
)

type barrierHTTPDoer func(*http.Request) (*http.Response, error)

func (do barrierHTTPDoer) Do(req *http.Request) (*http.Response, error) { return do(req) }

func TestS3BarrierRequiresExactProviderPolicy(t *testing.T) {
	cfg := S3PrivateBarrierConfig{Bucket: "isolated-barrier-bucket", TenantID: uuid.New(),
		UploadRoleARN: "arn:aws:iam::012345678901:role/isolated-upload",
		WorkerRoleARN: "arn:aws:iam::012345678901:role/isolated-worker", SealKey: []byte(strings.Repeat("x", 32))}
	policy, err := S3PrivateBarrierBucketPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	bad := cfg
	bad.WorkerRoleARN = cfg.UploadRoleARN
	if _, err := S3PrivateBarrierBucketPolicy(bad); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal("shared uploader and worker role was accepted")
	}
	livePolicy, replication, version := string(policy), false, "Enabled"
	requests := 0
	client := s3.New(s3.Options{Region: "ap-south-1", Retryer: aws.NopRetryer{},
		Credentials: credentials.NewStaticCredentialsProvider("synthetic", "test-only", ""),
		HTTPClient: barrierHTTPDoer(func(req *http.Request) (*http.Response, error) {
			requests++
			if req.Method != http.MethodGet || req.URL.Host != cfg.Bucket+".s3.ap-south-1.amazonaws.com" {
				t.Fatalf("provider check attempted a mutation or escaped the configured bucket: %s %s", req.Method, req.URL.Host)
			}
			code, body := http.StatusOK, ""
			query := req.URL.Query()
			switch {
			case query.Has("policy"):
				body = livePolicy
			case query.Has("replication"):
				if replication {
					body = "<ReplicationConfiguration/>"
				} else {
					code, body = http.StatusNotFound, "<Error><Code>ReplicationConfigurationNotFoundError</Code></Error>"
				}
			case query.Has("lifecycle"):
				code, body = http.StatusNotFound, "<Error><Code>NoSuchLifecycleConfiguration</Code></Error>"
			case query.Has("versioning"):
				body = "<VersioningConfiguration><Status>" + version + "</Status></VersioningConfiguration>"
			case query.Has("versions"):
				body = "<ListVersionsResult><IsTruncated>false</IsTruncated></ListVersionsResult>"
			case query.Has("object-lock"):
				body = "<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>"
			default:
				t.Fatal("unexpected probe")
			}
			return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		})})
	purger, err := NewS3PrivateBarrierPurger(t.Context(), client, cfg, time.Now)
	if err != nil || purger == nil {
		t.Fatalf("exact provider policy and isolated storage readiness were refused: %v", err)
	}
	asset := Asset{TenantID: cfg.TenantID.String(), OwnerID: uuid.NewString(), ID: uuid.NewString(),
		Country: "IN", Purpose: PurposeIdentityDocument, State: StateDeleted, Version: 2}
	asset.ObjectKey = objectKey(asset.TenantID, asset.OwnerID, asset.ID)
	before := requests
	foreign := asset
	foreign.ObjectKey += "-neighbor"
	if err := purger.PurgeObjectVersions(t.Context(), foreign, time.Now()); !errors.Is(err, ErrInvalidRequest) || requests != before {
		t.Fatal("uncanonical key reached the provider")
	}
	livePolicy = strings.Replace(livePolicy, "DenyAlternateWriters", "drifted", 1)
	if err := purger.PurgeObjectVersions(t.Context(), asset, time.Now()); !errors.Is(err, ErrPrivateUploadWriteFenceRequired) || requests != before+1 {
		t.Fatal("policy drift did not stop execution before any object access")
	}
	livePolicy, replication = string(policy), true
	if _, err := NewS3PrivateBarrierPurger(t.Context(), client, cfg, time.Now); !errors.Is(err, ErrPrivateUploadWriteFenceRequired) {
		t.Fatal("active or ambiguous replication did not block the fence")
	}
	replication, version = false, "Suspended"
	if _, err := NewS3PrivateBarrierPurger(t.Context(), client, cfg, time.Now); !errors.Is(err, ErrDependency) {
		t.Fatal("suspended versioning did not block the fence")
	}
}
