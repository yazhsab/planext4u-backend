package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

type s3ProcessingAPI interface {
	GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error)
}

func (adapter *S3Adapter) ReadForProcessing(ctx context.Context, key string, maxBytes int64) ([]byte, error) {
	if ctx == nil || !validObjectKey(key) || maxBytes < 1 || maxBytes > 100<<20 {
		return nil, ErrInvalidRequest
	}
	client, ok := adapter.client.(s3ProcessingAPI)
	if !ok {
		return nil, ErrDependency
	}
	object, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(adapter.bucket), Key: aws.String(key), ChecksumMode: types.ChecksumModeEnabled})
	if err != nil {
		return nil, ErrDependency
	}
	if object == nil || object.Body == nil {
		return nil, ErrDependency
	}
	defer object.Body.Close()
	if object.ContentLength != nil && (*object.ContentLength < 0 || *object.ContentLength > maxBytes) {
		return nil, ErrInvalidRequest
	}
	payload, err := io.ReadAll(io.LimitReader(object.Body, maxBytes+1))
	if err != nil {
		return nil, ErrDependency
	}
	if len(payload) == 0 || int64(len(payload)) > maxBytes {
		return nil, ErrInvalidRequest
	}
	digest := sha256.Sum256(payload)
	checksum := hex.EncodeToString(digest[:])
	if given := strings.ToLower(strings.TrimSpace(object.Metadata["sha256"])); given != "" && given != checksum {
		return nil, ErrInvalidRequest
	}
	if given := aws.ToString(object.ChecksumSHA256); given != "" && given != base64.StdEncoding.EncodeToString(digest[:]) {
		return nil, ErrInvalidRequest
	}
	return payload, nil
}
func (adapter *S3Adapter) ReplaceProcessed(ctx context.Context, key, contentType string, payload []byte) error {
	if ctx == nil || !validObjectKey(key) || len(payload) == 0 || len(payload) > 100<<20 {
		return ErrInvalidRequest
	}
	digest := sha256.Sum256(payload)
	checksum := hex.EncodeToString(digest[:])
	visual := strings.HasSuffix(key, "/"+VisualProcessingVersion+"/"+checksum) && (contentType == "image/jpeg" || contentType == "image/png" || contentType == "video/mp4")
	metadata := ObjectMetadata{ContentType: contentType, SizeBytes: int64(len(payload)), SHA256: checksum}
	private := strings.HasSuffix(key, "/"+PrivateProcessingVersion+"/"+checksum) && (validMetadata(metadata, PurposeDeliveryPhoto) || validMetadata(metadata, PurposeSocialVoice))
	if !visual && !private {
		return ErrInvalidRequest
	}
	client, ok := adapter.client.(s3ProcessingAPI)
	if !ok {
		return ErrDependency
	}
	_, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(adapter.bucket), Key: aws.String(key), Body: bytes.NewReader(payload), ContentType: aws.String(contentType), ContentLength: aws.Int64(int64(len(payload))), ChecksumSHA256: aws.String(base64.StdEncoding.EncodeToString(digest[:])), IfNoneMatch: aws.String("*"), Metadata: map[string]string{"sha256": checksum}, CacheControl: aws.String("private, no-store")})
	if err == nil {
		return nil
	}
	var apiError smithy.APIError
	if !errors.As(err, &apiError) || (apiError.ErrorCode() != "PreconditionFailed" && apiError.ErrorCode() != "ConditionalRequestConflict") {
		return ErrDependency
	}
	// A lost successful PUT acknowledgement may be retried. Never overwrite an
	// existing object; accept it only when its immutable content exactly matches.
	actual, inspectErr := adapter.Inspect(ctx, key)
	if inspectErr != nil || actual.ContentType != contentType || actual.SizeBytes != int64(len(payload)) || actual.SHA256 != checksum {
		return ErrDependency
	}
	return nil
}
