package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
)

// LegacyPhotoStorageBinding locates a historical general-purpose bucket. Its
// generation is independent of the bound two-bucket upload generations.
type LegacyPhotoStorageBinding struct {
	GenerationID uuid.UUID `json:"generation_id"`
	TenantID     uuid.UUID `json:"tenant_id"`
	Country      string    `json:"country"`
	Partition    string    `json:"partition"`
	AccountID    string    `json:"account_id"`
	Region       string    `json:"region"`
	Bucket       string    `json:"bucket"`
	ReaderRole   string    `json:"reader_role_arn"`
}

func (b LegacyPhotoStorageBinding) Fingerprint() (string, error) {
	roleCheck := DeliveryPhotoStorageBinding{Partition: b.Partition, AccountID: b.AccountID}
	region := b.Partition == "aws" && signatureS3Region.MatchString(b.Region) ||
		b.Partition == "aws-cn" && signatureS3China.MatchString(b.Region) ||
		b.Partition == "aws-us-gov" && signatureS3Gov.MatchString(b.Region)
	if b.GenerationID == uuid.Nil || b.TenantID == uuid.Nil || b.Country != "IN" || !region ||
		!signatureS3Account.MatchString(b.AccountID) || !photoStorageBucket(b.Bucket) || !roleCheck.validRole(b.ReaderRole) {
		return "", ErrInvalidRequest
	}
	body, err := json.Marshal(b)
	if err != nil {
		return "", ErrInvalidRequest
	}
	sum := sha256.Sum256(append([]byte("P4U_LEGACY_DELIVERY_PHOTO_STORAGE_V1\n"), body...))
	return hex.EncodeToString(sum[:]), nil
}

type LegacyPhotoVersion struct {
	Key          string    `json:"key"`
	VersionID    string    `json:"version_id"`
	DeleteMarker bool      `json:"delete_marker"`
	Latest       bool      `json:"latest"`
	LastModified time.Time `json:"last_modified"`
}

type LegacyPhotoInventory struct {
	BucketVersioning types.BucketVersioningStatus `json:"bucket_versioning"`
	MFADelete        types.MFADeleteStatus        `json:"mfa_delete,omitempty"`
	Versions         []LegacyPhotoVersion         `json:"versions"`
}

type legacyPhotoListAPI interface {
	s3VersionInventoryAPI
	GetBucketLocation(context.Context, *s3.GetBucketLocationInput, ...func(*s3.Options)) (*s3.GetBucketLocationOutput, error)
}

// InspectLegacyTerminalPhoto reads provider metadata under a scoped read-only
// session. The result includes S3's literal null version when present.
func InspectLegacyTerminalPhoto(ctx context.Context, base aws.Config, binding LegacyPhotoStorageBinding, evidence LegacyTerminalPhotoEvidence,
	check func(context.Context) error) (LegacyPhotoInventory, error) {
	fingerprint, bindingErr := binding.Fingerprint()
	root, processed, keyErr := evidence.ObjectKeys()
	if ctx == nil || check == nil || bindingErr != nil || keyErr != nil || base.Region != binding.Region ||
		binding.TenantID != evidence.Request.TenantID || binding.GenerationID != evidence.Request.NamespaceID ||
		fingerprint != evidence.Request.DescriptorSHA256 || check(ctx) != nil {
		return LegacyPhotoInventory{}, ErrInvalidRequest
	}
	client, err := openLegacyPhotoReader(ctx, base, binding, root)
	if err != nil {
		return LegacyPhotoInventory{}, err
	}
	return inspectLegacyPhotoInventory(ctx, client, binding, evidence, root, processed, check)
}

func openLegacyPhotoReader(ctx context.Context, base aws.Config, binding LegacyPhotoStorageBinding, root string) (*s3.Client, error) {
	policy, err := legacyPhotoReaderPolicy(binding, root)
	if err != nil || !validLegacyPhotoClient(s3.NewFromConfig(base).Options()) {
		return nil, ErrDependency
	}
	role, err := scopedPrivateMediaRoleConfig(ctx, base, binding.Partition, binding.AccountID, binding.ReaderRole,
		"planext4u-legacy-photo-inspection", policy)
	if err != nil {
		return nil, ErrDependency
	}
	client := s3.NewFromConfig(role)
	if !validLegacyPhotoClient(client.Options()) {
		return nil, ErrDependency
	}
	return client, nil
}

func inspectLegacyPhotoInventory(ctx context.Context, client legacyPhotoListAPI, binding LegacyPhotoStorageBinding,
	evidence LegacyTerminalPhotoEvidence, root, processed string, check func(context.Context) error) (LegacyPhotoInventory, error) {
	first, err := observeLegacyPhotoVersions(ctx, client, binding, evidence, root, processed, check)
	if err != nil {
		return LegacyPhotoInventory{}, err
	}
	second, err := observeLegacyPhotoVersions(ctx, client, binding, evidence, root, processed, check)
	if err != nil || first.BucketVersioning != second.BucketVersioning || first.MFADelete != second.MFADelete ||
		!slices.Equal(first.Versions, second.Versions) || check(ctx) != nil {
		return LegacyPhotoInventory{}, ErrVersionPurgeBlocked
	}
	return first, nil
}

func validLegacyPhotoClient(o s3.Options) bool {
	return o.BaseEndpoint == nil && o.EndpointResolver == nil &&
		reflect.TypeOf(o.EndpointResolverV2) == reflect.TypeOf(s3.NewDefaultEndpointResolverV2()) &&
		!o.EndpointOptions.DisableHTTPS && o.EndpointOptions.UseDualStackEndpoint != aws.DualStackEndpointStateEnabled &&
		o.EndpointOptions.UseFIPSEndpoint != aws.FIPSEndpointStateEnabled && !o.UseAccelerate && !o.UseARNRegion && !o.UsePathStyle
}

func legacyPhotoReaderPolicy(binding LegacyPhotoStorageBinding, root string) (string, error) {
	type statement struct {
		Effect    string                       `json:"Effect"`
		Action    []string                     `json:"Action"`
		Resource  string                       `json:"Resource"`
		Condition map[string]map[string]string `json:"Condition,omitempty"`
	}
	bucket := "arn:" + binding.Partition + ":s3:::" + binding.Bucket
	policy, err := json.Marshal(struct {
		Version   string      `json:"Version"`
		Statement []statement `json:"Statement"`
	}{"2012-10-17", []statement{
		{Effect: "Allow", Action: []string{"s3:GetBucketLocation", "s3:GetBucketVersioning"}, Resource: bucket},
		{Effect: "Allow", Action: []string{"s3:ListBucketVersions"}, Resource: bucket,
			Condition: map[string]map[string]string{"StringEquals": {"s3:prefix": root}}},
	}})
	return string(policy), err
}

func observeLegacyPhotoVersions(ctx context.Context, client legacyPhotoListAPI, binding LegacyPhotoStorageBinding, evidence LegacyTerminalPhotoEvidence,
	root, processed string, check func(context.Context) error) (LegacyPhotoInventory, error) {
	bucket, owner := aws.String(binding.Bucket), aws.String(binding.AccountID)
	if check(ctx) != nil {
		return LegacyPhotoInventory{}, ErrVersionPurgeBlocked
	}
	location, err := client.GetBucketLocation(ctx, &s3.GetBucketLocationInput{Bucket: bucket, ExpectedBucketOwner: owner}, purgeNoRetry)
	if err != nil || location == nil || legacyBucketRegion(location.LocationConstraint) != binding.Region || check(ctx) != nil {
		return LegacyPhotoInventory{}, ErrDependency
	}
	versioning, err := client.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: bucket, ExpectedBucketOwner: owner}, purgeNoRetry)
	if err != nil || versioning == nil || (versioning.Status != types.BucketVersioningStatusEnabled && versioning.Status != types.BucketVersioningStatusSuspended) {
		return LegacyPhotoInventory{}, ErrDependency
	}
	inventory := LegacyPhotoInventory{BucketVersioning: versioning.Status, MFADelete: versioning.MFADelete, Versions: []LegacyPhotoVersion{}}
	var cursor objectVersionCursor
	seenCursors := make(map[objectVersionCursor]bool)
	seenVersions := make(map[objectVersionCursor]bool)
	counts, latest := map[string]int{}, map[string]int{}
	appendVersion := func(key, version string, modified *time.Time, isLatest *bool, marker bool) error {
		if !strings.HasPrefix(key, root) || !validInventoryToken(key) || key < cursor.key || !validInventoryToken(version) ||
			modified == nil || modified.IsZero() || isLatest == nil {
			return ErrDependency
		}
		identity := objectVersionCursor{key: key, version: version}
		if seenVersions[identity] {
			return ErrDependency
		}
		seenVersions[identity] = true
		if key != root && !strings.HasPrefix(key, root+"/") {
			return nil
		}
		if (key != root && key != processed) || modified.Before(evidence.GrantCreatedAt) ||
			modified.After(evidence.Request.CutoffAt) {
			return ErrVersionPurgeBlocked
		}
		counts[key]++
		if *isLatest {
			latest[key]++
		}
		inventory.Versions = append(inventory.Versions, LegacyPhotoVersion{key, version, marker, *isLatest, modified.UTC()})
		return nil
	}
	for range versionInventoryMaxPages {
		if check(ctx) != nil {
			return LegacyPhotoInventory{}, ErrVersionPurgeBlocked
		}
		input := &s3.ListObjectVersionsInput{Bucket: bucket, ExpectedBucketOwner: owner, Prefix: aws.String(root), MaxKeys: aws.Int32(versionInventoryPageSize)}
		if cursor.key != "" {
			input.KeyMarker = aws.String(cursor.key)
			if cursor.version != "" {
				input.VersionIdMarker = aws.String(cursor.version)
			}
		}
		result, err := client.ListObjectVersions(ctx, input, purgeNoRetry)
		if err != nil || result == nil || result.IsTruncated == nil || len(result.CommonPrefixes) != 0 ||
			len(result.Versions)+len(result.DeleteMarkers) > versionInventoryPageSize {
			return LegacyPhotoInventory{}, ErrDependency
		}
		for _, v := range result.Versions {
			if err := appendVersion(aws.ToString(v.Key), aws.ToString(v.VersionId), v.LastModified, v.IsLatest, false); err != nil {
				return LegacyPhotoInventory{}, err
			}
		}
		for _, v := range result.DeleteMarkers {
			if err := appendVersion(aws.ToString(v.Key), aws.ToString(v.VersionId), v.LastModified, v.IsLatest, true); err != nil {
				return LegacyPhotoInventory{}, err
			}
		}
		if !*result.IsTruncated {
			for key := range counts {
				if latest[key] != 1 {
					return LegacyPhotoInventory{}, ErrDependency
				}
			}
			slices.SortFunc(inventory.Versions, func(a, b LegacyPhotoVersion) int {
				if ordering := strings.Compare(a.Key, b.Key); ordering != 0 {
					return ordering
				}
				return strings.Compare(a.VersionID, b.VersionID)
			})
			return inventory, nil
		}
		next := objectVersionCursor{key: aws.ToString(result.NextKeyMarker), version: aws.ToString(result.NextVersionIdMarker)}
		if !strings.HasPrefix(next.key, root) || !validInventoryToken(next.key) || next.key < cursor.key ||
			!validInventoryToken(next.version) || len(result.Versions)+len(result.DeleteMarkers) == 0 ||
			!seenVersions[next] || next == cursor || seenCursors[next] {
			return LegacyPhotoInventory{}, ErrDependency
		}
		seenCursors[next] = true
		cursor = next
	}
	return LegacyPhotoInventory{}, ErrDependency
}

func legacyBucketRegion(value types.BucketLocationConstraint) string {
	switch value {
	case "":
		return "us-east-1"
	case types.BucketLocationConstraintEu:
		return "eu-west-1"
	default:
		return string(value)
	}
}
