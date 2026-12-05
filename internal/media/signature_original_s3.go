package media

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
)

const (
	signatureOriginalProvider      = "AWS_S3_VERSIONED"
	signatureOriginalGenerationTag = "planext4u:signature-storage-generation"
)

// SignatureOriginalBinding identifies an immutable storage generation. A bucket
// or provider change requires a new binding and leaves old bindings resolvable.
type SignatureOriginalBinding struct {
	GenerationID uuid.UUID
	TenantID     uuid.UUID
	Country      string
	Partition    string
	AccountID    string
	Region       string
	Bucket       string
	KeyPrefix    string
}

var (
	signatureS3Account = regexp.MustCompile(`^[0-9]{12}$`)
	signatureS3Region  = regexp.MustCompile(`^(af|ap|ca|eu|il|me|mx|sa|us)-[a-z]+-[1-9][0-9]*$`)
	signatureS3China   = regexp.MustCompile(`^cn-[a-z]+-[1-9][0-9]*$`)
	signatureS3Gov     = regexp.MustCompile(`^us-gov-[a-z]+-[1-9][0-9]*$`)
)

// Fingerprint is the persisted lower-hex SHA-256 of the canonical descriptor.
func (binding SignatureOriginalBinding) Fingerprint() (string, error) {
	regionMatches := binding.Partition == "aws" && signatureS3Region.MatchString(binding.Region) ||
		binding.Partition == "aws-cn" && signatureS3China.MatchString(binding.Region) ||
		binding.Partition == "aws-us-gov" && signatureS3Gov.MatchString(binding.Region)
	if binding.GenerationID == uuid.Nil || binding.TenantID == uuid.Nil || (binding.Country != "IN" && binding.Country != "NG") ||
		!regionMatches || !signatureS3Account.MatchString(binding.AccountID) || !validBucket(binding.Bucket) ||
		strings.Contains(binding.Bucket, ".") || strings.HasSuffix(binding.Bucket, "-s3alias") || strings.HasSuffix(binding.Bucket, "--x-s3") ||
		strings.HasSuffix(binding.Bucket, "--ol-s3") || strings.HasSuffix(binding.Bucket, "--table-s3") ||
		binding.KeyPrefix != "tenants/"+binding.TenantID.String()+"/owners/" {
		return "", ErrInvalidRequest
	}
	canonical := strings.Join([]string{"P4U_SIGNATURE_ORIGINAL_V1", signatureOriginalProvider, binding.GenerationID.String(), binding.TenantID.String(),
		binding.Country, binding.Partition, binding.AccountID, binding.Region, binding.Bucket, binding.KeyPrefix}, "\n")
	digest := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(digest[:]), nil
}

type S3SignatureOriginalConfig struct {
	Binding               SignatureOriginalBinding
	UploadRoleARN         string
	WorkerRoleARN         string
	RecoveryRoleARN       string
	RecoveryWritersFenced bool
}

type SignatureOriginalVersion struct {
	VersionID string
	Metadata  ObjectMetadata
}

// S3SignatureOriginalStorage issues create-only grants and consumes only
// authenticated immutable original versions in its bound AWS namespace.
type S3SignatureOriginalStorage struct {
	binding               SignatureOriginalBinding
	policy                []byte
	client                *s3.Client
	presigner             *s3.PresignClient
	clock                 func() time.Time
	recoveryWritersFenced bool
}

func NewS3SignatureOriginalStorage(ctx context.Context, client *s3.Client, cfg S3SignatureOriginalConfig, clock func() time.Time) (*S3SignatureOriginalStorage, error) {
	if ctx == nil || client == nil || clock == nil {
		return nil, ErrInvalidRequest
	}
	binding := cfg.Binding
	policy, err := signatureOriginalBucketPolicy(cfg)
	if err != nil {
		return nil, err
	}
	bound, err := boundSignatureOriginalClient(client, binding)
	if err != nil {
		return nil, err
	}
	store := &S3SignatureOriginalStorage{binding: binding, policy: policy, client: bound, presigner: s3.NewPresignClient(bound), clock: clock,
		recoveryWritersFenced: cfg.RecoveryWritersFenced}
	if err := store.Ready(ctx); err != nil {
		return nil, err
	}
	return store, nil
}

// SignatureOriginalRecoveryPolicyFingerprint identifies the exact managed
// deny policy used by the recovery broker. An ordinary policy is not valid
// writer-fence evidence.
func SignatureOriginalRecoveryPolicyFingerprint(cfg S3SignatureOriginalConfig) (string, error) {
	if !cfg.RecoveryWritersFenced {
		return "", ErrInvalidRequest
	}
	policy, err := signatureOriginalBucketPolicy(cfg)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(policy)
	return hex.EncodeToString(digest[:]), nil
}

func signatureOriginalBucketPolicy(cfg S3SignatureOriginalConfig) ([]byte, error) {
	binding := cfg.Binding
	if _, err := binding.Fingerprint(); err != nil {
		return nil, err
	}
	rolePrefix := "arn:" + binding.Partition + ":iam::" + binding.AccountID + ":role/"
	if !strings.HasPrefix(cfg.UploadRoleARN, rolePrefix) || !strings.HasPrefix(cfg.WorkerRoleARN, rolePrefix) {
		return nil, ErrInvalidRequest
	}
	return S3PrivateBarrierBucketPolicy(S3PrivateBarrierConfig{
		Bucket: binding.Bucket, TenantID: binding.TenantID, UploadRoleARN: cfg.UploadRoleARN, WorkerRoleARN: cfg.WorkerRoleARN,
		RecoveryRoleARN: cfg.RecoveryRoleARN, RecoveryWritersFenced: cfg.RecoveryWritersFenced,
	})
}

// A mutation session has no bucket inspection permission. Bind its transport
// identically to the reader, which separately checks current bucket policy.
func boundSignatureOriginalClient(client *s3.Client, binding SignatureOriginalBinding) (*s3.Client, error) {
	return boundPrivateMediaS3Client(client, binding.Region)
}

func boundPrivateMediaS3Client(client *s3.Client, region string) (*s3.Client, error) {
	options := client.Options()
	if options.Region != region || options.BaseEndpoint != nil || options.EndpointResolver != nil ||
		reflect.TypeOf(options.EndpointResolverV2) != reflect.TypeOf(s3.NewDefaultEndpointResolverV2()) ||
		options.UsePathStyle || options.UseAccelerate || options.UseDualstack || options.UseARNRegion || options.EndpointOptions.DisableHTTPS ||
		options.EndpointOptions.UseDualStackEndpoint == aws.DualStackEndpointStateEnabled || options.EndpointOptions.UseFIPSEndpoint == aws.FIPSEndpointStateEnabled {
		return nil, ErrPrivateUploadWriteFenceRequired
	}
	var httpClient http.Client
	switch base := options.HTTPClient.(type) {
	case *awshttp.BuildableClient:
		httpClient = http.Client{Transport: base.GetTransport(), Timeout: base.GetTimeout()}
	case *http.Client:
		httpClient = *base
	default:
		return nil, ErrPrivateUploadWriteFenceRequired
	}
	// AWS's default client can follow 307/308 redirects. Keep signed requests
	// and temporary credentials inside the exact configured regional endpoint.
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	options.HTTPClient = &httpClient
	options.Retryer = aws.NopRetryer{}
	return s3.New(options), nil
}

func (store *S3SignatureOriginalStorage) Binding() SignatureOriginalBinding { return store.binding }

// Ready verifies current read-only provider configuration on the dedicated
// bucket. The exact deny policy grants no permissions by itself.
func (store *S3SignatureOriginalStorage) Ready(ctx context.Context) error {
	if store == nil || ctx == nil {
		return ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	bucket, owner := aws.String(store.binding.Bucket), aws.String(store.binding.AccountID)
	head, err := store.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: bucket, ExpectedBucketOwner: owner})
	if err != nil || head == nil || aws.ToString(head.BucketRegion) != store.binding.Region {
		return ErrPrivateUploadWriteFenceRequired
	}
	tags, err := store.client.GetBucketTagging(ctx, &s3.GetBucketTaggingInput{Bucket: bucket, ExpectedBucketOwner: owner})
	if err != nil || tags == nil {
		return ErrPrivateUploadWriteFenceRequired
	}
	generationFound := false
	for _, tag := range tags.TagSet {
		if aws.ToString(tag.Key) != signatureOriginalGenerationTag {
			continue
		}
		if generationFound || aws.ToString(tag.Value) != store.binding.GenerationID.String() {
			return ErrPrivateUploadWriteFenceRequired
		}
		generationFound = true
	}
	if !generationFound {
		return ErrPrivateUploadWriteFenceRequired
	}
	versioning, err := store.client.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: bucket, ExpectedBucketOwner: owner})
	if err != nil || versioning == nil || versioning.Status != types.BucketVersioningStatusEnabled {
		return ErrPrivateUploadWriteFenceRequired
	}
	policy, err := store.client.GetBucketPolicy(ctx, &s3.GetBucketPolicyInput{Bucket: bucket, ExpectedBucketOwner: owner})
	if err != nil || policy == nil || !sameBarrierPolicy(aws.ToString(policy.Policy), store.policy) {
		return ErrPrivateUploadWriteFenceRequired
	}
	if _, err := store.client.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: bucket, ExpectedBucketOwner: owner}); purgeProviderCode(err) != "NoSuchLifecycleConfiguration" {
		return ErrPrivateUploadWriteFenceRequired
	}
	if _, err := store.client.GetBucketReplication(ctx, &s3.GetBucketReplicationInput{Bucket: bucket, ExpectedBucketOwner: owner}); purgeProviderCode(err) != "ReplicationConfigurationNotFoundError" || ctx.Err() != nil {
		return ErrPrivateUploadWriteFenceRequired
	}
	return nil
}

func (store *S3SignatureOriginalStorage) PresignOriginal(ctx context.Context, asset Asset, expiresAt time.Time) (string, map[string]string, error) {
	if ctx == nil || !store.accepts(asset) || !expiresAt.Equal(asset.UploadExpiresAt) {
		return "", nil, ErrInvalidRequest
	}
	if store.recoveryWritersFenced {
		return "", nil, ErrPrivateUploadWriteFenceRequired
	}
	expires := expiresAt.Sub(store.clock())
	if expires < time.Second || expires > 30*time.Minute {
		return "", nil, ErrInvalidRequest
	}
	if err := store.Ready(ctx); err != nil {
		return "", nil, ErrDependency
	}
	expires = expiresAt.Sub(store.clock())
	if expires < time.Second || expires > 30*time.Minute {
		return "", nil, ErrInvalidRequest
	}
	checksumBytes, _ := hex.DecodeString(asset.SHA256) // accepts checked the canonical digest.
	checksum := base64.StdEncoding.EncodeToString(checksumBytes)
	request, err := store.presigner.PresignPutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(store.binding.Bucket), Key: aws.String(asset.ObjectKey), ExpectedBucketOwner: aws.String(store.binding.AccountID),
		ContentType: aws.String(asset.ContentType), ContentLength: aws.Int64(asset.SizeBytes), IfNoneMatch: aws.String("*"),
		ChecksumSHA256: aws.String(checksum),
		Metadata:       map[string]string{"sha256": asset.SHA256},
	}, func(options *s3.PresignOptions) { options.Expires = expires })
	if err != nil || request == nil || request.Method != http.MethodPut {
		return "", nil, ErrDependency
	}
	signedURL, err := url.Parse(request.URL)
	if err != nil || !store.matchesPresignedURL(signedURL, asset.ObjectKey) {
		return "", nil, ErrDependency
	}
	query := signedURL.Query()
	issued, issueErr := time.Parse("20060102T150405Z", query.Get("X-Amz-Date"))
	seconds, expiryErr := strconv.ParseInt(query.Get("X-Amz-Expires"), 10, 32)
	if query.Get("x-amz-expected-bucket-owner") != store.binding.AccountID || issueErr != nil || expiryErr != nil ||
		seconds <= 0 || seconds > 1800 || issued.Add(time.Duration(seconds)*time.Second).After(expiresAt) {
		return "", nil, ErrDependency
	}
	headers := map[string]string{
		"content-type": asset.ContentType, "if-none-match": "*",
		"x-amz-checksum-sha256": checksum, "x-amz-meta-sha256": asset.SHA256,
	}
	if request.SignedHeader.Get("Content-Length") != strconv.FormatInt(asset.SizeBytes, 10) ||
		request.SignedHeader.Get("Host") != signedURL.Host || len(request.SignedHeader) != len(headers)+2 {
		return "", nil, ErrDependency
	}
	for name, value := range headers {
		if request.SignedHeader.Get(name) != value {
			return "", nil, ErrDependency
		}
	}
	return request.URL, headers, nil
}

func (store *S3SignatureOriginalStorage) InspectOriginal(ctx context.Context, asset Asset) (SignatureOriginalVersion, error) {
	if ctx == nil || !store.accepts(asset) {
		return SignatureOriginalVersion{}, ErrInvalidRequest
	}
	if err := store.Ready(ctx); err != nil {
		return SignatureOriginalVersion{}, ErrDependency
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	head, err := store.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(store.binding.Bucket), Key: aws.String(asset.ObjectKey), ExpectedBucketOwner: aws.String(store.binding.AccountID),
		ChecksumMode: types.ChecksumModeEnabled,
	})
	if err != nil || head == nil {
		return SignatureOriginalVersion{}, ErrDependency
	}
	return signatureOriginalProof(asset, head.VersionId, head.ContentType, head.ContentLength, head.ChecksumSHA256, head.ChecksumType,
		head.DeleteMarker, head.ContentEncoding, head.WebsiteRedirectLocation)
}

func (store *S3SignatureOriginalStorage) ReadOriginal(ctx context.Context, asset Asset, version SignatureOriginalVersion) ([]byte, error) {
	if ctx == nil || !store.accepts(asset) || !validSignatureOriginalVersionID(version.VersionID) || !metadataMatches(asset, version.Metadata) {
		return nil, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	object, err := store.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(store.binding.Bucket), Key: aws.String(asset.ObjectKey), ExpectedBucketOwner: aws.String(store.binding.AccountID),
		VersionId: aws.String(version.VersionID), ChecksumMode: types.ChecksumModeEnabled,
	})
	if err != nil || object == nil || object.Body == nil {
		return nil, ErrDependency
	}
	defer object.Body.Close()
	if aws.ToString(object.VersionId) != version.VersionID || object.ContentRange != nil {
		return nil, ErrDependency
	}
	if _, err := signatureOriginalProof(asset, object.VersionId, object.ContentType, object.ContentLength, object.ChecksumSHA256, object.ChecksumType,
		object.DeleteMarker, object.ContentEncoding, object.WebsiteRedirectLocation); err != nil {
		return nil, err
	}
	payload, err := io.ReadAll(io.LimitReader(object.Body, asset.SizeBytes+1))
	if err != nil {
		return nil, ErrDependency
	}
	digest := sha256.Sum256(payload)
	if int64(len(payload)) != asset.SizeBytes || hex.EncodeToString(digest[:]) != asset.SHA256 {
		return nil, ErrInvalidRequest
	}
	return payload, nil
}

func (store *S3SignatureOriginalStorage) accepts(asset Asset) bool {
	return store != nil && asset.TenantID == store.binding.TenantID.String() && asset.Country == store.binding.Country &&
		asset.Purpose == PurposeDeliverySignature && canonicalSignatureUUID(asset.OwnerID) && canonicalSignatureUUID(asset.ID) && canonicalSignatureUUID(asset.ResourceID) &&
		asset.ObjectKey == objectKey(asset.TenantID, asset.OwnerID, asset.ID) &&
		validMetadata(ObjectMetadata{ContentType: asset.ContentType, SizeBytes: asset.SizeBytes, SHA256: asset.SHA256}, PurposeDeliverySignature) &&
		asset.SHA256 == strings.ToLower(asset.SHA256)
}

func (store *S3SignatureOriginalStorage) matchesPresignedURL(value *url.URL, key string) bool {
	domain := ".amazonaws.com"
	if store.binding.Partition == "aws-cn" {
		domain += ".cn"
	}
	host := store.binding.Bucket + ".s3." + store.binding.Region + domain
	return value.Scheme == "https" && value.Host == host && value.Path == "/"+key && value.User == nil && value.Fragment == ""
}

func signatureOriginalProof(asset Asset, version, contentType *string, size *int64, checksum *string, checksumType types.ChecksumType,
	deleteMarker *bool, contentEncoding, redirect *string) (SignatureOriginalVersion, error) {
	id := aws.ToString(version)
	if !validSignatureOriginalVersionID(id) || aws.ToBool(deleteMarker) || checksumType != types.ChecksumTypeFullObject ||
		contentType == nil || size == nil || aws.ToString(contentEncoding) != "" || aws.ToString(redirect) != "" {
		return SignatureOriginalVersion{}, ErrDependency
	}
	encoded := aws.ToString(checksum)
	digest, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(digest) != sha256.Size || base64.StdEncoding.EncodeToString(digest) != encoded {
		return SignatureOriginalVersion{}, ErrDependency
	}
	metadata := ObjectMetadata{ContentType: *contentType, SizeBytes: *size, SHA256: hex.EncodeToString(digest)}
	if !metadataMatches(asset, metadata) {
		return SignatureOriginalVersion{}, ErrInvalidRequest
	}
	return SignatureOriginalVersion{VersionID: id, Metadata: metadata}, nil
}

func canonicalSignatureUUID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

func validSignatureOriginalVersionID(value string) bool {
	return len(value) > 0 && len(value) <= 1024 && !strings.EqualFold(value, "null") &&
		strings.IndexFunc(value, func(r rune) bool { return r < '!' || r > '~' }) < 0
}
