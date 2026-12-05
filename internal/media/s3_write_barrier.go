package media

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"reflect"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/google/uuid"
)

const (
	barrierContentType = "application/vnd.planext4u.private-write-barrier"
	barrierMetadataKey = "p4u-private-write-barrier"
)

type s3BarrierWriter interface {
	PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error)
}

// S3PrivateBarrierPurger operates only on one separately configured, versioned
// original-upload namespace. Its caller must hold current owner authorization.
// The marker contains no payload and stays current to fence late writes.
type S3PrivateBarrierPurger struct {
	store  *S3Adapter
	tenant uuid.UUID
	policy []byte
	seal   []byte
}

func NewS3PrivateBarrierPurger(ctx context.Context, client *s3.Client, cfg S3PrivateBarrierConfig, clock func() time.Time) (*S3PrivateBarrierPurger, error) {
	if len(cfg.SealKey) < 32 || len(cfg.SealKey) > 64 {
		return nil, ErrInvalidRequest
	}
	purger, err := checkS3PrivateBarrierScope(ctx, client, cfg, clock)
	if err != nil {
		return nil, err
	}
	purger.seal = append([]byte(nil), cfg.SealKey...)
	return purger, nil
}

// CheckS3PrivateBarrierStorage verifies the dedicated storage scope by read
// only. It requires no seal key and does not authorize erasure.
func CheckS3PrivateBarrierStorage(ctx context.Context, client *s3.Client, cfg S3PrivateBarrierConfig) error {
	_, err := checkS3PrivateBarrierScope(ctx, client, cfg, time.Now)
	return err
}

func checkS3PrivateBarrierScope(ctx context.Context, client *s3.Client, cfg S3PrivateBarrierConfig, clock func() time.Time) (*S3PrivateBarrierPurger, error) {
	if ctx == nil || cfg.RecoveryRoleARN != "" || cfg.RecoveryWritersFenced {
		return nil, ErrInvalidRequest
	}
	policy, err := S3PrivateBarrierBucketPolicy(cfg)
	if err != nil {
		return nil, err
	}
	store, err := NewS3Adapter(client, cfg.Bucket, clock)
	if err != nil {
		return nil, err
	}
	// S3-compatible endpoints can accept the same API calls while giving
	// different IAM conditions or concurrency guarantees.
	options := client.Options()
	if options.BaseEndpoint != nil || options.EndpointResolver != nil ||
		reflect.TypeOf(options.EndpointResolverV2) != reflect.TypeOf(s3.NewDefaultEndpointResolverV2()) {
		return nil, ErrPrivateUploadWriteFenceRequired
	}
	purger := &S3PrivateBarrierPurger{store: store, tenant: cfg.TenantID, policy: policy}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := purger.verifyNamespace(ctx); err != nil {
		return nil, err
	}
	if _, err := store.CheckPrivateStorage(ctx, cfg.TenantID); err != nil {
		return nil, err
	}
	return purger, nil
}

func (purger *S3PrivateBarrierPurger) PurgeObjectVersions(ctx context.Context, asset Asset, cutoff time.Time) error {
	if ctx == nil || !purger.accepts(asset) || cutoff.IsZero() {
		return ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, versionPurgeTimeout)
	defer cancel()
	if err := purger.verifyNamespace(ctx); err != nil {
		return err
	}
	return purger.purgeFencedVersions(ctx, asset, cutoff)
}

func (purger *S3PrivateBarrierPurger) accepts(asset Asset) bool {
	eligibleRevision := (asset.Version == 2 || asset.Version == 3) && asset.ReadyAt == nil ||
		asset.Version == 4 && asset.ReadyAt != nil && !asset.ReadyAt.IsZero()
	return purger != nil && purger.store != nil && purger.tenant != uuid.Nil &&
		asset.TenantID == purger.tenant.String() && validCountry(asset.Country) &&
		safeID(asset.OwnerID) && asset.OwnerID != "." && safeID(asset.ID) && asset.ID != "." && validObjectKey(asset.ObjectKey) &&
		asset.ObjectKey == objectKey(asset.TenantID, asset.OwnerID, asset.ID) &&
		asset.Purpose == PurposeIdentityDocument && asset.State == StateDeleted && eligibleRevision &&
		asset.ResourceID == "" && asset.ProcessedAt == nil &&
		asset.VisualProcessingVersion == "" && asset.PrivateProcessingVersion == "" && asset.ProcessingSourceSHA256 == ""
}

func (purger *S3PrivateBarrierPurger) purgeFencedVersions(ctx context.Context, asset Asset, cutoff time.Time) error {
	store := purger.store
	if now := store.clock(); cutoff.After(now) {
		cutoff = now
	}
	original, err := purger.inventory(ctx, asset)
	if err != nil {
		return err
	}
	head, err := purger.current(ctx, asset.ObjectKey)
	if err != nil {
		return err
	}
	seal := purger.sealFor(asset.ObjectKey)
	barrier := ""
	if head != nil && (head.Metadata[barrierMetadataKey] != "" || aws.ToString(head.ContentType) == barrierContentType) {
		if !validBarrier(head, seal) {
			return ErrVersionPurgeBlocked
		}
		barrier = aws.ToString(head.VersionId)
	}
	data, markers, currentSeen := make([]ObjectVersionEntry, 0, len(original.Entries)), make(map[string]bool), head == nil
	for _, entry := range original.Entries {
		currentSeen = currentSeen || !entry.DeleteMarker && head != nil && entry.VersionID == aws.ToString(head.VersionId)
		if entry.VersionID == barrier {
			continue
		}
		if entry.DeleteMarker {
			markers[entry.VersionID] = true
			continue
		}
		if entry.LastModified.IsZero() || entry.LastModified.After(cutoff) {
			return ErrVersionPurgeBlocked
		}
		data = append(data, entry)
	}
	if !currentSeen {
		return ErrDependency
	}
	if len(data) > 0 {
		if err := store.checkVersionProtection(ctx, asset.ObjectKey, data); err != nil {
			return err
		}
	}
	if barrier == "" {
		barrier, err = purger.place(ctx, asset.ObjectKey, seal, head)
		if err != nil {
			return err
		}
	}
	fenced, err := purger.inventory(ctx, asset)
	if err != nil || !matchesBarrierVersions(fenced, barrier, data, markers) ||
		!purger.barrierCurrent(ctx, asset.ObjectKey, barrier, seal) {
		return ErrDependency
	}
	for i := len(data) - 1; i >= 0; i-- {
		if err := store.deleteListedVersion(ctx, asset.ObjectKey, data[i]); err != nil {
			return err
		}
	}
	if len(data) > 0 {
		fenced, err = purger.inventory(ctx, asset)
		if err != nil || !matchesBarrierVersions(fenced, barrier, nil, markers) ||
			!purger.barrierCurrent(ctx, asset.ObjectKey, barrier, seal) {
			return ErrDependency
		}
	}
	for _, entry := range fenced.Entries {
		if entry.DeleteMarker {
			if err := store.deleteListedVersion(ctx, asset.ObjectKey, entry); err != nil {
				return err
			}
		}
	}
	verified, err := purger.inventory(ctx, asset)
	if err != nil || !matchesBarrierVersions(verified, barrier, nil, nil) ||
		!purger.barrierCurrent(ctx, asset.ObjectKey, barrier, seal) {
		return ErrDependency
	}
	return nil
}

func (purger *S3PrivateBarrierPurger) inventory(ctx context.Context, asset Asset) (ObjectVersionInventory, error) {
	inventory, err := purger.store.completePurgeInventory(ctx, asset)
	if err != nil || inventory.BucketVersioning != types.BucketVersioningStatusEnabled {
		return ObjectVersionInventory{}, ErrDependency
	}
	for _, item := range inventory.Entries {
		if item.VersionID == "null" {
			return ObjectVersionInventory{}, ErrVersionPurgeBlocked
		}
	}
	return inventory, nil
}

func (purger *S3PrivateBarrierPurger) current(ctx context.Context, key string) (*s3.HeadObjectOutput, error) {
	result, err := purger.store.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(purger.store.bucket), Key: aws.String(key),
	}, purgeNoRetry)
	var response *smithyhttp.ResponseError
	if errors.As(err, &response) && response.HTTPStatusCode() == 404 {
		return nil, nil
	}
	if err != nil || result == nil || aws.ToBool(result.DeleteMarker) || aws.ToString(result.VersionId) == "null" ||
		!validInventoryToken(aws.ToString(result.VersionId)) || !validInventoryToken(aws.ToString(result.ETag)) {
		return nil, ErrDependency
	}
	return result, nil
}

func (purger *S3PrivateBarrierPurger) place(ctx context.Context, key, seal string, previous *s3.HeadObjectOutput) (string, error) {
	client, ok := purger.store.client.(s3BarrierWriter)
	if !ok {
		return "", ErrDependency
	}
	input := &s3.PutObjectInput{Bucket: aws.String(purger.store.bucket), Key: aws.String(key), Body: strings.NewReader(""),
		ContentLength: aws.Int64(0), ContentType: aws.String(barrierContentType), Metadata: map[string]string{barrierMetadataKey: seal}}
	checksum := sha256.Sum256(nil)
	input.ChecksumSHA256 = aws.String(base64.StdEncoding.EncodeToString(checksum[:]))
	if previous == nil {
		input.IfNoneMatch = aws.String("*")
	} else {
		input.IfMatch = previous.ETag
	}
	result, err := client.PutObject(ctx, input, purgeNoRetry)
	if err != nil || result == nil || !validInventoryToken(aws.ToString(result.VersionId)) || aws.ToString(result.VersionId) == "null" {
		return "", ErrDependency
	}
	return *result.VersionId, nil
}

func (purger *S3PrivateBarrierPurger) sealFor(key string) string {
	mac := hmac.New(sha256.New, purger.seal)
	mac.Write([]byte("p4u-private-write-barrier-v1\n" + purger.store.bucket + "\n" + key))
	return hex.EncodeToString(mac.Sum(nil))
}

func validBarrier(head *s3.HeadObjectOutput, seal string) bool {
	return head != nil && head.ContentLength != nil && *head.ContentLength == 0 && aws.ToString(head.ContentType) == barrierContentType && len(head.Metadata) == 1 &&
		hmac.Equal([]byte(head.Metadata[barrierMetadataKey]), []byte(seal))
}

func (purger *S3PrivateBarrierPurger) barrierCurrent(ctx context.Context, key, barrier, seal string) bool {
	head, err := purger.current(ctx, key)
	return err == nil && validBarrier(head, seal) && aws.ToString(head.VersionId) == barrier
}

func matchesBarrierVersions(inventory ObjectVersionInventory, barrier string, data []ObjectVersionEntry, markers map[string]bool) bool {
	if len(inventory.Entries) != 1+len(data)+len(markers) {
		return false
	}
	payloads := make(map[string]time.Time, len(data))
	for _, item := range data {
		payloads[item.VersionID] = item.LastModified
	}
	for _, item := range inventory.Entries {
		if item.DeleteMarker {
			if !markers[item.VersionID] {
				return false
			}
		} else if item.VersionID != barrier {
			date, known := payloads[item.VersionID]
			if !known || !date.Equal(item.LastModified) {
				return false
			}
		}
	}
	return true
}

var _ VersionPurger = (*S3PrivateBarrierPurger)(nil)
