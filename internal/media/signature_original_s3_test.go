package media

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
)

type signatureOriginalWireFixture struct {
	t             *testing.T
	asset         Asset
	binding       SignatureOriginalBinding
	policy        string
	payload       string
	head          http.Header
	versioning    string
	region        string
	tags          string
	lifecycle     bool
	replication   bool
	redirect      bool
	requests      int
	reads         int
	lastVersion   string
	streamedBytes int
}

type countedSignatureBody struct {
	io.Reader
	bytes *int
}

func (body countedSignatureBody) Read(p []byte) (int, error) {
	n, err := body.Reader.Read(p)
	*body.bytes += n
	return n, err
}

func (body countedSignatureBody) Close() error { return nil }

func (fixture *signatureOriginalWireFixture) RoundTrip(request *http.Request) (*http.Response, error) {
	fixture.t.Helper()
	fixture.requests++
	wantHost := fixture.binding.Bucket + ".s3." + fixture.binding.Region + ".amazonaws.com"
	if request.URL.Scheme != "https" || request.URL.Host != wantHost || request.Header.Get("X-Amz-Expected-Bucket-Owner") != fixture.binding.AccountID ||
		!strings.Contains(request.Header.Get("Authorization"), "x-amz-expected-bucket-owner") {
		fixture.t.Fatal("unexpected storage authority or unsigned expected owner")
	}
	response := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Request: request, Body: http.NoBody}
	body := func(value string) { response.Body = io.NopCloser(strings.NewReader(value)) }
	missing := func(code string) {
		response.StatusCode = http.StatusNotFound
		body("<Error><Code>" + code + "</Code></Error>")
	}
	query := request.URL.Query()
	switch {
	case request.URL.Path == "/" && request.Method == http.MethodHead:
		response.Header.Set("X-Amz-Bucket-Region", fixture.region)
	case query.Has("tagging"):
		if fixture.tags == "" {
			missing("NoSuchTagSet")
		} else {
			body("<Tagging><TagSet>" + fixture.tags + "</TagSet></Tagging>")
		}
	case query.Has("versioning"):
		body("<VersioningConfiguration><Status>" + fixture.versioning + "</Status></VersioningConfiguration>")
	case query.Has("policy"):
		body(fixture.policy)
	case query.Has("lifecycle"):
		if fixture.lifecycle {
			body("<LifecycleConfiguration></LifecycleConfiguration>")
		} else {
			missing("NoSuchLifecycleConfiguration")
		}
	case query.Has("replication"):
		if fixture.replication {
			body("<ReplicationConfiguration></ReplicationConfiguration>")
		} else {
			missing("ReplicationConfigurationNotFoundError")
		}
	case request.URL.Path == "/"+fixture.asset.ObjectKey:
		if request.Header.Get("X-Amz-Checksum-Mode") != "ENABLED" {
			fixture.t.Fatal("missing authoritative provider checksum request")
		}
		response.Header = fixture.head.Clone()
		fixture.lastVersion = query.Get("versionId")
		if request.Method == http.MethodGet {
			fixture.reads++
			response.Body = countedSignatureBody{Reader: strings.NewReader(fixture.payload), bytes: &fixture.streamedBytes}
			if fixture.redirect {
				response.StatusCode = http.StatusTemporaryRedirect
				response.Header.Set("Location", "https://forbidden.invalid/redirected-signature")
				response.Body = http.NoBody
			}
		} else if request.Method != http.MethodHead || fixture.lastVersion != "" {
			fixture.t.Fatal("unexpected original object request")
		}
	default:
		fixture.t.Fatal("unexpected provider request")
	}
	return response, nil
}

func signatureOriginalFixture(t *testing.T) (*signatureOriginalWireFixture, S3SignatureOriginalConfig, *s3.Client) {
	t.Helper()
	binding := SignatureOriginalBinding{GenerationID: uuid.New(), TenantID: uuid.New(), Country: "IN", Partition: "aws", AccountID: "123456789012",
		Region: "ap-south-1", Bucket: "p4u-synthetic-signatures"}
	binding.KeyPrefix = "tenants/" + binding.TenantID.String() + "/owners/"
	config := S3SignatureOriginalConfig{Binding: binding, UploadRoleARN: "arn:aws:iam::123456789012:role/signature-upload", WorkerRoleARN: "arn:aws:iam::123456789012:role/signature-erasure"}
	policy, err := S3PrivateBarrierBucketPolicy(S3PrivateBarrierConfig{TenantID: binding.TenantID, Bucket: binding.Bucket, UploadRoleARN: config.UploadRoleARN, WorkerRoleARN: config.WorkerRoleARN})
	if err != nil {
		t.Fatal(err)
	}
	payload := "synthetic immutable signature bytes"
	digest := sha256.Sum256([]byte(payload))
	asset := Asset{ID: uuid.NewString(), OwnerID: uuid.NewString(), ResourceID: uuid.NewString(), TenantID: binding.TenantID.String(), Country: binding.Country,
		Purpose: PurposeDeliverySignature, ContentType: "image/png", SizeBytes: int64(len(payload)), SHA256: hex.EncodeToString(digest[:]), UploadExpiresAt: time.Now().Add(5 * time.Minute)}
	asset.ObjectKey = objectKey(asset.TenantID, asset.OwnerID, asset.ID)
	head := make(http.Header)
	head.Set("Content-Type", asset.ContentType)
	head.Set("Content-Length", strconv.FormatInt(asset.SizeBytes, 10))
	head.Set("X-Amz-Version-Id", "exact-version+1/=opaque")
	head.Set("X-Amz-Checksum-Sha256", base64.StdEncoding.EncodeToString(digest[:]))
	head.Set("X-Amz-Checksum-Type", "FULL_OBJECT")
	fixture := &signatureOriginalWireFixture{t: t, asset: asset, binding: binding, policy: string(policy), payload: payload,
		head: head, versioning: "Enabled", region: binding.Region,
		tags: "<Tag><Key>unrelated-tag</Key><Value>unrelated-value</Value></Tag><Tag><Key>" + signatureOriginalGenerationTag +
			"</Key><Value>" + binding.GenerationID.String() + "</Value></Tag>"}
	client := s3.New(s3.Options{Region: binding.Region, HTTPClient: &http.Client{Transport: fixture},
		Credentials: credentials.NewStaticCredentialsProvider("SYNTHETIC", "offline-test-signing-key", "")})
	return fixture, config, client
}

func TestS3SignatureOriginalDescriptorCanonicalFingerprint(t *testing.T) {
	binding := SignatureOriginalBinding{
		GenerationID: uuid.MustParse("11111111-1111-4111-8111-111111111111"),
		TenantID:     uuid.MustParse("22222222-2222-4222-8222-222222222222"),
		Country:      "IN", Partition: "aws", AccountID: "123456789012", Region: "ap-south-1", Bucket: "p4u-synthetic-signatures",
		KeyPrefix: "tenants/22222222-2222-4222-8222-222222222222/owners/",
	}
	const want = "7b13b678ff6425b696f6b2801d4ec5aca514a3906c6f8615c75df439bb382e84"
	if digest, err := binding.Fingerprint(); err != nil || digest != want {
		t.Fatal("canonical storage fingerprint changed", err)
	}
	for _, mutate := range []func(*SignatureOriginalBinding){
		func(b *SignatureOriginalBinding) { b.Country = "NG" }, func(b *SignatureOriginalBinding) { b.Partition, b.Region = "aws-cn", "cn-north-1" },
		func(b *SignatureOriginalBinding) { b.AccountID = "123456789013" }, func(b *SignatureOriginalBinding) { b.Region = "ap-south-2" },
		func(b *SignatureOriginalBinding) { b.Bucket += "-other" },
	} {
		changed := binding
		mutate(&changed)
		if digest, err := changed.Fingerprint(); err != nil || digest == want {
			t.Fatal("distinct valid storage scope did not change fingerprint", err)
		}
	}
}

func TestS3SignatureOriginalBindsUploadAndAuthenticVersion(t *testing.T) {
	fixture, config, client := signatureOriginalFixture(t)
	store, err := NewS3SignatureOriginalStorage(t.Context(), client, config, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint, err := store.Binding().Fingerprint()
	if err != nil || len(fingerprint) != 64 {
		t.Fatal("invalid canonical storage fingerprint", err)
	}
	other := config.Binding
	other.GenerationID = uuid.New()
	if newDigest, err := other.Fingerprint(); err != nil || fingerprint == newDigest {
		t.Fatal("generation did not change the provider fingerprint", err)
	}
	other.KeyPrefix = other.KeyPrefix + "unreviewed/"
	if _, err := other.Fingerprint(); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal("noncanonical provider prefix admitted", err)
	}
	before := fixture.requests
	if _, _, err := store.PresignOriginal(t.Context(), fixture.asset, fixture.asset.UploadExpiresAt.Add(time.Second)); !errors.Is(err, ErrInvalidRequest) || fixture.requests != before {
		t.Fatal("grant beyond the persisted deadline reached the provider", err)
	}
	link, headers, err := store.PresignOriginal(t.Context(), fixture.asset, fixture.asset.UploadExpiresAt)
	wantHeaders := map[string]string{
		"content-type": fixture.asset.ContentType, "if-none-match": "*",
		"x-amz-checksum-sha256": fixture.head.Get("X-Amz-Checksum-Sha256"), "x-amz-meta-sha256": fixture.asset.SHA256,
	}
	if err != nil || !maps.Equal(headers, wantHeaders) {
		t.Fatal("missing create-only exact-checksum grant", err)
	}
	signed, _ := url.Parse(link)
	if signed.Query().Get("x-amz-expected-bucket-owner") != config.Binding.AccountID ||
		signed.Query().Get("X-Amz-SignedHeaders") != "content-length;content-type;host;if-none-match;x-amz-checksum-sha256;x-amz-meta-sha256" {
		t.Fatal("create-only proof was not included in the signed grant")
	}
	version, err := store.InspectOriginal(t.Context(), fixture.asset)
	if err != nil || version.VersionID != fixture.head.Get("X-Amz-Version-Id") || version.Metadata.SHA256 != fixture.asset.SHA256 {
		t.Fatal("unexpected provider proof", err)
	}
	bytes, err := store.ReadOriginal(t.Context(), fixture.asset, version)
	if err != nil || string(bytes) != fixture.payload || fixture.lastVersion != version.VersionID {
		t.Fatal("scanner did not receive the exact authenticated original", err)
	}
	fixture.redirect = true
	if payload, err := store.ReadOriginal(t.Context(), fixture.asset, version); !errors.Is(err, ErrDependency) || payload != nil || fixture.reads != 2 {
		t.Fatal("signed provider redirect was followed or accepted", err)
	}
	fixture.redirect = false
	fixture.payload += strings.Repeat("x", 1024)
	fixture.streamedBytes = 0
	if payload, err := store.ReadOriginal(t.Context(), fixture.asset, version); err == nil || payload != nil || fixture.streamedBytes > int(fixture.asset.SizeBytes)+1 {
		t.Fatal("scanner received an oversized or unauthenticated original", err)
	}
}

func TestS3SignatureOriginalRejectsUnverifiedOrMismatchedProof(t *testing.T) {
	fixture, config, client := signatureOriginalFixture(t)
	store, err := NewS3SignatureOriginalStorage(t.Context(), client, config, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	base := fixture.head.Clone()
	for _, row := range []struct {
		name, header, value string
		want                error
	}{
		{"null", "X-Amz-Version-Id", "null", ErrDependency},
		{"missing-version", "X-Amz-Version-Id", "", ErrDependency},
		{"metadata-fallback", "X-Amz-Checksum-Sha256", "", ErrDependency},
		{"composite", "X-Amz-Checksum-Type", "COMPOSITE", ErrDependency},
		{"missing-type", "X-Amz-Checksum-Type", "", ErrDependency},
		{"delete-marker", "X-Amz-Delete-Marker", "true", ErrDependency},
		{"wrong-mime", "Content-Type", "text/plain", ErrInvalidRequest},
		{"wrong-size", "Content-Length", "100", ErrInvalidRequest},
		{"wrong-checksum", "X-Amz-Checksum-Sha256", base64.StdEncoding.EncodeToString(make([]byte, sha256.Size)), ErrInvalidRequest},
	} {
		t.Run(row.name, func(t *testing.T) {
			fixture.head = base.Clone()
			fixture.head.Set("X-Amz-Meta-Sha256", fixture.asset.SHA256)
			if row.value == "" {
				fixture.head.Del(row.header)
			} else {
				fixture.head.Set(row.header, row.value)
			}
			if version, err := store.InspectOriginal(t.Context(), fixture.asset); !errors.Is(err, row.want) || version.VersionID != "" {
				t.Fatal("unverified or mismatching object accepted", err)
			}
		})
	}
	fixture.head = base.Clone()
	version, err := store.InspectOriginal(t.Context(), fixture.asset)
	if err != nil {
		t.Fatal(err)
	}
	fixture.head.Set("X-Amz-Version-Id", "newer-object-version")
	if payload, err := store.ReadOriginal(t.Context(), fixture.asset, version); !errors.Is(err, ErrDependency) || payload != nil {
		t.Fatal("newer object substituted for the pinned version", err)
	}
	for _, mutate := range []func(*Asset){
		func(a *Asset) { a.Country = "NG" }, func(a *Asset) { a.ResourceID = "external-task" },
		func(a *Asset) { a.ObjectKey += "/nested" }, func(a *Asset) { a.Purpose = PurposeDeliveryPhoto },
	} {
		asset, calls := fixture.asset, fixture.requests
		mutate(&asset)
		if _, err := store.InspectOriginal(t.Context(), asset); !errors.Is(err, ErrInvalidRequest) || fixture.requests != calls {
			t.Fatal("out-of-scope object request reached provider", err)
		}
	}
}

func TestS3SignatureOriginalRejectsUnfencedProvider(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		mutate func(*signatureOriginalWireFixture, *S3SignatureOriginalConfig, **s3.Client)
		want   error
	}{
		{"alternate-endpoint", func(_ *signatureOriginalWireFixture, _ *S3SignatureOriginalConfig, client **s3.Client) {
			options := (*client).Options()
			options.BaseEndpoint = aws.String("https://local-s3.invalid")
			*client = s3.New(options)
		}, ErrPrivateUploadWriteFenceRequired},
		{"foreign-writer-account", func(_ *signatureOriginalWireFixture, config *S3SignatureOriginalConfig, _ **s3.Client) {
			config.WorkerRoleARN = "arn:aws:iam::123456789013:role/signature-erasure"
		}, ErrInvalidRequest},
		{"wrong-bucket-region", func(f *signatureOriginalWireFixture, _ *S3SignatureOriginalConfig, _ **s3.Client) {
			f.region = "us-west-2"
		}, ErrPrivateUploadWriteFenceRequired},
		{"no-bucket-tags", func(f *signatureOriginalWireFixture, _ *S3SignatureOriginalConfig, _ **s3.Client) { f.tags = "" }, ErrPrivateUploadWriteFenceRequired},
		{"missing-generation-tag", func(f *signatureOriginalWireFixture, _ *S3SignatureOriginalConfig, _ **s3.Client) {
			f.tags = strings.Replace(f.tags, signatureOriginalGenerationTag, "different-tag", 1)
		}, ErrPrivateUploadWriteFenceRequired},
		{"wrong-storage-generation", func(f *signatureOriginalWireFixture, _ *S3SignatureOriginalConfig, _ **s3.Client) {
			f.tags = strings.Replace(f.tags, f.binding.GenerationID.String(), uuid.NewString(), 1)
		}, ErrPrivateUploadWriteFenceRequired},
		{"duplicate-storage-generation", func(f *signatureOriginalWireFixture, _ *S3SignatureOriginalConfig, _ **s3.Client) {
			f.tags += f.tags
		}, ErrPrivateUploadWriteFenceRequired},
		{"suspended", func(f *signatureOriginalWireFixture, _ *S3SignatureOriginalConfig, _ **s3.Client) {
			f.versioning = "Suspended"
		}, ErrPrivateUploadWriteFenceRequired},
		{"policy-drift", func(f *signatureOriginalWireFixture, _ *S3SignatureOriginalConfig, _ **s3.Client) {
			f.policy = strings.Replace(f.policy, "RequireCreateOnlyUpload", "OtherPolicy", 1)
		}, ErrPrivateUploadWriteFenceRequired},
		{"lifecycle", func(f *signatureOriginalWireFixture, _ *S3SignatureOriginalConfig, _ **s3.Client) { f.lifecycle = true }, ErrPrivateUploadWriteFenceRequired},
		{"replication", func(f *signatureOriginalWireFixture, _ *S3SignatureOriginalConfig, _ **s3.Client) {
			f.replication = true
		}, ErrPrivateUploadWriteFenceRequired},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fixture, config, client := signatureOriginalFixture(t)
			scenario.mutate(fixture, &config, &client)
			if store, err := NewS3SignatureOriginalStorage(context.Background(), client, config, time.Now); !errors.Is(err, scenario.want) || store != nil {
				t.Fatal("unfenced provider admitted", err)
			}
		})
	}
}
