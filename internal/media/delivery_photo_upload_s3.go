package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

const (
	photoUploadRoleSession  = "planext4u-delivery-photo-upload"
	photoProcessRoleSession = "planext4u-delivery-photo-process"
	photoSourceMetadata     = "photo-source-sha256"
	photoProcessingMetadata = "photo-processing-version"
)

type DeliveryPhotoVersion struct {
	VersionID string
	Metadata  ObjectMetadata
}

// DeliveryPhotoStorage retains both immutable objects. Processing never replaces
// the uploaded original or deletes a work object through the legacy bucket.
type DeliveryPhotoStorage interface {
	Binding() DeliveryPhotoStorageBinding
	PresignPhoto(context.Context, Asset) (string, map[string]string, error)
	InspectPhotoOriginal(context.Context, Asset) (DeliveryPhotoVersion, error)
	ReadPhotoOriginal(context.Context, Asset, DeliveryPhotoVersion) ([]byte, error)
	InspectPhotoProcessed(context.Context, Asset) (DeliveryPhotoVersion, bool, error)
	ReadPhotoProcessed(context.Context, Asset, DeliveryPhotoVersion) ([]byte, error)
	PublishPhotoProcessed(context.Context, Asset, string, []byte) (DeliveryPhotoVersion, error)
}

type S3DeliveryPhotoStorage struct {
	upload, process *deliveryPhotoProvider
}

func NewS3DeliveryPhotoStorage(ctx context.Context, base aws.Config, binding DeliveryPhotoStorageBinding, clock func() time.Time) (*S3DeliveryPhotoStorage, error) {
	upload, err := newDeliveryPhotoProvider(ctx, base, binding, binding.UploadRoleARN, photoUploadRoleSession, clock)
	if err != nil {
		return nil, err
	}
	process, err := newDeliveryPhotoProvider(ctx, base, binding, binding.ProcessorRoleARN, photoProcessRoleSession, clock)
	if err != nil {
		return nil, err
	}
	return &S3DeliveryPhotoStorage{upload: upload, process: process}, nil
}

func (s *S3DeliveryPhotoStorage) Binding() DeliveryPhotoStorageBinding { return s.upload.binding }

func (s *S3DeliveryPhotoStorage) Ready(ctx context.Context) error {
	if s == nil || s.upload == nil || s.process == nil {
		return ErrInvalidRequest
	}
	if err := s.upload.ready(ctx); err != nil {
		return err
	}
	return s.process.ready(ctx)
}

func (s *S3DeliveryPhotoStorage) accepts(a Asset) bool {
	return s != nil && s.upload != nil && a.Purpose == PurposeDeliveryPhoto && a.Country == "IN" && a.TenantID == s.upload.binding.TenantID.String() &&
		canonicalSignatureUUID(a.ID) && canonicalSignatureUUID(a.OwnerID) && canonicalSignatureUUID(a.ResourceID) &&
		a.ObjectKey == objectKey(a.TenantID, a.OwnerID, a.ID) && validMetadata(ObjectMetadata{ContentType: a.ContentType, SizeBytes: a.SizeBytes, SHA256: a.SHA256}, PurposeDeliveryPhoto) && validSignaturePurgeDigest(a.SHA256)
}

func (s *S3DeliveryPhotoStorage) PresignPhoto(ctx context.Context, a Asset) (string, map[string]string, error) {
	if ctx == nil || !s.accepts(a) || a.State != StatePendingUpload || a.Version != 1 {
		return "", nil, ErrInvalidRequest
	}
	if err := s.upload.ready(ctx); err != nil {
		return "", nil, err
	}
	expires := a.UploadExpiresAt.Sub(s.upload.clock().UTC())
	if expires < time.Second || expires > 30*time.Minute {
		return "", nil, ErrInvalidRequest
	}
	sha, _ := hex.DecodeString(a.SHA256)
	checksum := base64.StdEncoding.EncodeToString(sha)
	b := s.upload.binding
	request, err := s3.NewPresignClient(s.upload.client).PresignPutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(b.OriginalBucket), Key: aws.String(a.ObjectKey), ExpectedBucketOwner: aws.String(b.AccountID),
		ContentType: aws.String(a.ContentType), ContentLength: aws.Int64(a.SizeBytes), ChecksumSHA256: aws.String(checksum), IfNoneMatch: aws.String("*"), Metadata: map[string]string{"sha256": a.SHA256}}, func(o *s3.PresignOptions) { o.Expires = expires })
	if err != nil || request == nil || request.Method != http.MethodPut {
		return "", nil, ErrDependency
	}
	u, err := url.Parse(request.URL)
	if err != nil || !photoProviderURL(u, b, b.OriginalBucket, a.ObjectKey) {
		return "", nil, ErrDependency
	}
	q := u.Query()
	issued, issueErr := time.Parse("20060102T150405Z", q.Get("X-Amz-Date"))
	seconds, expiryErr := strconv.ParseInt(q.Get("X-Amz-Expires"), 10, 32)
	if q.Get("x-amz-expected-bucket-owner") != b.AccountID || issueErr != nil || expiryErr != nil || seconds < 1 || seconds > 1800 || issued.Add(time.Duration(seconds)*time.Second).After(a.UploadExpiresAt) {
		return "", nil, ErrDependency
	}
	headers := map[string]string{"content-type": a.ContentType, "if-none-match": "*", "x-amz-checksum-sha256": checksum, "x-amz-meta-sha256": a.SHA256}
	if len(request.SignedHeader) != len(headers)+2 || request.SignedHeader.Get("Content-Length") != strconv.FormatInt(a.SizeBytes, 10) || request.SignedHeader.Get("Host") != u.Host {
		return "", nil, ErrDependency
	}
	for key, value := range headers {
		if request.SignedHeader.Get(key) != value {
			return "", nil, ErrDependency
		}
	}
	return request.URL, headers, nil
}

func photoProviderURL(u *url.URL, b DeliveryPhotoStorageBinding, bucket, key string) bool {
	domain := ".amazonaws.com"
	if b.Partition == "aws-cn" {
		domain += ".cn"
	}
	return u != nil && u.Scheme == "https" && u.Host == bucket+".s3."+b.Region+domain && u.Path == "/"+key && u.User == nil && u.Fragment == ""
}

func (s *S3DeliveryPhotoStorage) InspectPhotoOriginal(ctx context.Context, a Asset) (DeliveryPhotoVersion, error) {
	if ctx == nil || !s.accepts(a) {
		return DeliveryPhotoVersion{}, ErrInvalidRequest
	}
	if err := s.upload.ready(ctx); err != nil {
		return DeliveryPhotoVersion{}, err
	}
	head, err := headSignatureOriginal(ctx, s.upload.original, a.ObjectKey)
	if err != nil {
		return DeliveryPhotoVersion{}, err
	}
	v, err := signatureOriginalProof(a, head.VersionId, head.ContentType, head.ContentLength, head.ChecksumSHA256, head.ChecksumType, head.DeleteMarker, head.ContentEncoding, head.WebsiteRedirectLocation)
	return DeliveryPhotoVersion{VersionID: v.VersionID, Metadata: v.Metadata}, err
}

func (s *S3DeliveryPhotoStorage) ReadPhotoOriginal(ctx context.Context, a Asset, v DeliveryPhotoVersion) ([]byte, error) {
	if ctx == nil || !s.accepts(a) || !metadataMatches(a, v.Metadata) || !validSignatureOriginalVersionID(v.VersionID) {
		return nil, ErrInvalidRequest
	}
	return readPhotoVersion(ctx, s.upload, a.ObjectKey, s.upload.binding.OriginalBucket, v, false, a.SHA256)
}

func (s *S3DeliveryPhotoStorage) InspectPhotoProcessed(ctx context.Context, a Asset) (DeliveryPhotoVersion, bool, error) {
	if ctx == nil || !s.accepts(a) {
		return DeliveryPhotoVersion{}, false, ErrInvalidRequest
	}
	if err := s.process.ready(ctx); err != nil {
		return DeliveryPhotoVersion{}, false, err
	}
	key := a.ObjectKey + "/" + PrivateProcessingVersion + "/" + a.SHA256
	head, err := s.process.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(s.process.binding.ProcessedBucket), Key: aws.String(key), ExpectedBucketOwner: aws.String(s.process.binding.AccountID), ChecksumMode: types.ChecksumModeEnabled}, purgeNoRetry)
	if purgeProviderCode(err) == "NotFound" || purgeProviderCode(err) == "NoSuchKey" {
		return DeliveryPhotoVersion{}, false, nil
	}
	if err != nil || head == nil {
		return DeliveryPhotoVersion{}, false, ErrDependency
	}
	if head.Metadata[photoSourceMetadata] != a.SHA256 || head.Metadata[photoProcessingMetadata] != PrivateProcessingVersion {
		return DeliveryPhotoVersion{}, false, ErrDependency
	}
	v, err := photoHeadVersion(head)
	if err != nil {
		return DeliveryPhotoVersion{}, false, err
	}
	return v, true, nil
}

func photoHeadVersion(head *s3.HeadObjectOutput) (DeliveryPhotoVersion, error) {
	if head == nil || !validSignatureOriginalVersionID(aws.ToString(head.VersionId)) || aws.ToBool(head.DeleteMarker) || head.ChecksumType != types.ChecksumTypeFullObject ||
		aws.ToString(head.ContentEncoding) != "" || aws.ToString(head.WebsiteRedirectLocation) != "" {
		return DeliveryPhotoVersion{}, ErrDependency
	}
	encoded := aws.ToString(head.ChecksumSHA256)
	sha, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(sha) != sha256.Size || base64.StdEncoding.EncodeToString(sha) != encoded {
		return DeliveryPhotoVersion{}, ErrDependency
	}
	v := DeliveryPhotoVersion{VersionID: aws.ToString(head.VersionId), Metadata: ObjectMetadata{ContentType: aws.ToString(head.ContentType), SizeBytes: aws.ToInt64(head.ContentLength), SHA256: hex.EncodeToString(sha)}}
	if !validMetadata(v.Metadata, PurposeDeliveryPhoto) || !validSignaturePurgeDigest(v.Metadata.SHA256) {
		return DeliveryPhotoVersion{}, ErrInvalidRequest
	}
	return v, nil
}

func (s *S3DeliveryPhotoStorage) ReadPhotoProcessed(ctx context.Context, a Asset, v DeliveryPhotoVersion) ([]byte, error) {
	if ctx == nil || !s.accepts(a) || !validMetadata(v.Metadata, PurposeDeliveryPhoto) || !validSignatureOriginalVersionID(v.VersionID) {
		return nil, ErrInvalidRequest
	}
	return readPhotoVersion(ctx, s.process, a.ObjectKey+"/"+PrivateProcessingVersion+"/"+a.SHA256, s.process.binding.ProcessedBucket, v, true, a.SHA256)
}

func readPhotoVersion(ctx context.Context, p *deliveryPhotoProvider, key, bucket string, v DeliveryPhotoVersion, processed bool, source string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	object, err := p.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), ExpectedBucketOwner: aws.String(p.binding.AccountID), VersionId: aws.String(v.VersionID), ChecksumMode: types.ChecksumModeEnabled}, purgeNoRetry)
	if err != nil || object == nil || object.Body == nil {
		return nil, ErrDependency
	}
	defer object.Body.Close()
	if object.ContentRange != nil || aws.ToString(object.VersionId) != v.VersionID || processed && (object.Metadata[photoSourceMetadata] != source || object.Metadata[photoProcessingMetadata] != PrivateProcessingVersion) {
		return nil, ErrDependency
	}
	a := Asset{ContentType: v.Metadata.ContentType, SizeBytes: v.Metadata.SizeBytes, SHA256: v.Metadata.SHA256}
	if _, err := signatureOriginalProof(a, object.VersionId, object.ContentType, object.ContentLength, object.ChecksumSHA256, object.ChecksumType, object.DeleteMarker, object.ContentEncoding, object.WebsiteRedirectLocation); err != nil {
		return nil, err
	}
	payload, err := io.ReadAll(io.LimitReader(object.Body, v.Metadata.SizeBytes+1))
	if err != nil {
		return nil, ErrDependency
	}
	sha := sha256.Sum256(payload)
	if int64(len(payload)) != v.Metadata.SizeBytes || hex.EncodeToString(sha[:]) != v.Metadata.SHA256 {
		return nil, ErrInvalidRequest
	}
	return payload, nil
}

func (s *S3DeliveryPhotoStorage) PublishPhotoProcessed(ctx context.Context, a Asset, kind string, payload []byte) (DeliveryPhotoVersion, error) {
	if ctx == nil || !s.accepts(a) || len(payload) == 0 || len(payload) > 10<<20 {
		return DeliveryPhotoVersion{}, ErrInvalidRequest
	}
	sha := sha256.Sum256(payload)
	checksum := hex.EncodeToString(sha[:])
	wanted := ObjectMetadata{ContentType: kind, SizeBytes: int64(len(payload)), SHA256: checksum}
	if !validMetadata(wanted, PurposeDeliveryPhoto) {
		return DeliveryPhotoVersion{}, ErrInvalidRequest
	}
	if err := s.process.ready(ctx); err != nil {
		return DeliveryPhotoVersion{}, err
	}
	key := a.ObjectKey + "/" + PrivateProcessingVersion + "/" + a.SHA256
	result, putErr := s.process.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(s.process.binding.ProcessedBucket), Key: aws.String(key), ExpectedBucketOwner: aws.String(s.process.binding.AccountID),
		Body: bytes.NewReader(payload), ContentType: aws.String(kind), ContentLength: aws.Int64(int64(len(payload))), IfNoneMatch: aws.String("*"), ChecksumSHA256: aws.String(base64.StdEncoding.EncodeToString(sha[:])),
		CacheControl: aws.String("private, no-store"), Metadata: map[string]string{"sha256": checksum, photoSourceMetadata: a.SHA256, photoProcessingMetadata: PrivateProcessingVersion}}, purgeNoRetry)
	actual, found, err := s.InspectPhotoProcessed(ctx, a)
	if err != nil || !found || actual.Metadata != wanted {
		return DeliveryPhotoVersion{}, ErrDependency
	}
	if putErr == nil && (result == nil || !validSignatureOriginalVersionID(aws.ToString(result.VersionId)) || aws.ToString(result.VersionId) != actual.VersionID) {
		return DeliveryPhotoVersion{}, ErrDependency
	}
	return actual, nil
}

var _ DeliveryPhotoStorage = (*S3DeliveryPhotoStorage)(nil)
