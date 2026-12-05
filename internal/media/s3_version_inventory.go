package media

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/yazhsab/planext4u-backend/internal/erasureassessment"
)

type ObjectVersionInventoryState string

const (
	VersionInventoryComplete    ObjectVersionInventoryState = "COMPLETE"
	VersionInventoryTruncated   ObjectVersionInventoryState = "TRUNCATED"
	VersionInventoryUnversioned ObjectVersionInventoryState = "UNVERSIONED"
	VersionInventoryUnavailable ObjectVersionInventoryState = "UNAVAILABLE"

	versionInventoryPageSize = 100
	versionInventoryMaxPages = 8
	versionInventoryTimeout  = 3 * time.Second
)

type ObjectVersionEntry struct {
	// VersionID preserves S3's literal "null" for unnumbered versions and markers.
	VersionID    string
	DeleteMarker bool
	LastModified time.Time
}

type ObjectVersionInventory struct {
	State            ObjectVersionInventoryState
	BucketVersioning types.BucketVersioningStatus
	Entries          []ObjectVersionEntry
	currentVersionID string
	latestComplete   bool
}

type s3VersionInventoryAPI interface {
	GetBucketVersioning(context.Context, *s3.GetBucketVersioningInput, ...func(*s3.Options)) (*s3.GetBucketVersioningOutput, error)
	ListObjectVersions(context.Context, *s3.ListObjectVersionsInput, ...func(*s3.Options)) (*s3.ListObjectVersionsOutput, error)
}

type objectVersionCursor struct{ key, version string }

// InventoryObjectVersions observes a single exact key from an owner-authorized
// media repository record. COMPLETE means the provider listing finished. It is
// neither a snapshot across pages nor authority to mutate the object.
func (adapter *S3Adapter) InventoryObjectVersions(ctx context.Context, asset Asset) (ObjectVersionInventory, error) {
	return adapter.inventoryObjectVersions(ctx, asset, false)
}

func (adapter *S3Adapter) inventoryObjectVersions(ctx context.Context, asset Asset, recordLatest bool) (ObjectVersionInventory, error) {
	unavailable := ObjectVersionInventory{State: VersionInventoryUnavailable}
	if ctx == nil || adapter == nil || !validBucket(adapter.bucket) ||
		!safeID(asset.TenantID) || asset.TenantID == "." || !safeID(asset.OwnerID) || asset.OwnerID == "." ||
		!safeID(asset.ID) || asset.ID == "." || !validCountry(asset.Country) {
		return unavailable, ErrInvalidRequest
	}
	sample := erasureAssetSample{
		id: asset.ID, key: asset.ObjectKey, checksum: asset.SHA256, sourceChecksum: asset.ProcessingSourceSHA256,
		visualVersion: asset.VisualProcessingVersion, privateVersion: asset.PrivateProcessingVersion,
	}
	key := sample.canonicalKey(erasureassessment.Scope{TenantID: asset.TenantID, SubjectID: asset.OwnerID, Jurisdiction: asset.Country})
	if key == "" {
		return unavailable, ErrInvalidRequest
	}
	client, ok := adapter.client.(s3VersionInventoryAPI)
	if !ok {
		return unavailable, ErrDependency
	}
	ctx, cancel := context.WithTimeout(ctx, versionInventoryTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return unavailable, err
	}
	noRetry := func(options *s3.Options) { options.Retryer = aws.NopRetryer{} }
	versioning, err := client.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String(adapter.bucket)}, noRetry)
	if err != nil || versioning == nil || ctx.Err() != nil {
		return unavailable, ErrDependency
	}
	switch versioning.Status {
	case "":
		return ObjectVersionInventory{State: VersionInventoryUnversioned}, nil
	case types.BucketVersioningStatusEnabled, types.BucketVersioningStatusSuspended:
	default:
		return unavailable, ErrDependency
	}

	result := ObjectVersionInventory{State: VersionInventoryTruncated, BucketVersioning: versioning.Status, latestComplete: recordLatest}
	seenVersions := make(map[string]bool)
	observe := func(rowKey, versionID *string, modified *time.Time, latest *bool, marker bool) bool {
		listed := aws.ToString(rowKey)
		if listed != key {
			return strings.HasPrefix(listed, key)
		}
		version := aws.ToString(versionID)
		if !validInventoryToken(version) || seenVersions[version] {
			return false
		}
		seenVersions[version] = true
		if recordLatest {
			if latest == nil || aws.ToBool(latest) && result.currentVersionID != "" {
				result.latestComplete = false
			}
			if aws.ToBool(latest) {
				result.currentVersionID = version
			}
		}
		entry := ObjectVersionEntry{VersionID: version, DeleteMarker: marker}
		if modified != nil {
			entry.LastModified = modified.UTC()
		}
		result.Entries = append(result.Entries, entry)
		return true
	}
	input := s3.ListObjectVersionsInput{Bucket: aws.String(adapter.bucket), Prefix: aws.String(key), MaxKeys: aws.Int32(versionInventoryPageSize)}
	seenCursors := make(map[objectVersionCursor]bool)
	for range versionInventoryMaxPages {
		page, err := client.ListObjectVersions(ctx, &input, noRetry)
		if err != nil || page == nil || ctx.Err() != nil || page.IsTruncated == nil || len(page.CommonPrefixes) != 0 ||
			len(page.Versions)+len(page.DeleteMarkers) > versionInventoryPageSize {
			return unavailable, ErrDependency
		}
		for _, row := range page.Versions {
			if !observe(row.Key, row.VersionId, row.LastModified, row.IsLatest, false) {
				return unavailable, ErrDependency
			}
		}
		for _, row := range page.DeleteMarkers {
			if !observe(row.Key, row.VersionId, row.LastModified, row.IsLatest, true) {
				return unavailable, ErrDependency
			}
		}
		if !*page.IsTruncated {
			result.State = VersionInventoryComplete
			result.latestComplete = result.latestComplete && (len(result.Entries) == 0 || result.currentVersionID != "")
			return result, nil
		}
		next := objectVersionCursor{aws.ToString(page.NextKeyMarker), aws.ToString(page.NextVersionIdMarker)}
		if !strings.HasPrefix(next.key, key) || !validInventoryToken(next.key) || next.key < aws.ToString(input.KeyMarker) ||
			(next.version != "" && !validInventoryToken(next.version)) || (next.key == key && next.version == "") || seenCursors[next] {
			return unavailable, ErrDependency
		}
		seenCursors[next] = true
		input.KeyMarker = page.NextKeyMarker
		input.VersionIdMarker = page.NextVersionIdMarker
	}
	return result, nil
}

func validInventoryToken(value string) bool {
	return len(value) > 0 && len(value) <= 1024 && utf8.ValidString(value) && !strings.ContainsAny(value, "\x00\r\n")
}
