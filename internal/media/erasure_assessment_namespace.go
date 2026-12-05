package media

import (
	"context"
	"reflect"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/yazhsab/planext4u-backend/internal/erasureassessment"
)

const (
	versionNamespacePageSize = 25
	versionNamespaceMaxPages = 4
)

type versionNamespaceObservation struct {
	state                                      ObjectVersionInventoryState
	original, recorded, additional, unexpected bool
	markers                                    bool
}

func (a *ErasureAssessment) inspectVersionNamespaces(ctx context.Context, assets []Asset) *erasureassessment.MediaVersionNamespace {
	storage := &erasureassessment.MediaVersionNamespace{}
	var observations [erasureassessment.MediaVersionNamespaceLimit]versionNamespaceObservation
	var requests sync.WaitGroup
	for _, asset := range assets {
		if asset.ObjectKey == "" {
			continue
		}
		i := storage.SampledRows
		storage.SampledRows++
		if ctx.Err() == nil {
			requests.Go(func() { observations[i] = a.observeBoundVersionNamespace(ctx, asset) })
		}
		if storage.SampledRows == len(observations) {
			break
		}
	}
	requests.Wait()
	for _, observation := range observations[:storage.SampledRows] {
		switch observation.state {
		case VersionInventoryComplete:
			storage.Complete++
			if observation.original {
				storage.OriginalData++
			}
			if observation.recorded {
				storage.RecordedDerivativeData++
			}
			if observation.additional {
				storage.AdditionalDerivativeData++
			}
			if observation.markers {
				storage.DeleteMarkers++
			}
			if observation.unexpected {
				storage.UnexpectedPaths++
			}
		case VersionInventoryTruncated:
			storage.Truncated++
		case VersionInventoryUnversioned:
			storage.Unversioned++
		default:
			storage.Unavailable++
		}
	}
	return storage
}

// observeVersionNamespace uses only a DB-selected asset and the provider's
// version listing. The result is a bounded observation, with no object IDs,
// data, retention facts, or authority to purge anything.
func (adapter *S3Adapter) observeVersionNamespace(ctx context.Context, asset Asset) versionNamespaceObservation {
	unavailable := versionNamespaceObservation{state: VersionInventoryUnavailable}
	if ctx == nil || adapter == nil || !validBucket(adapter.bucket) || !validCountry(asset.Country) ||
		!safeID(asset.TenantID) || asset.TenantID == "." || !safeID(asset.OwnerID) || asset.OwnerID == "." || !safeID(asset.ID) || asset.ID == "." {
		return unavailable
	}
	root := objectKey(asset.TenantID, asset.OwnerID, asset.ID)
	sample := erasureAssetSample{id: asset.ID, key: asset.ObjectKey, checksum: asset.SHA256, sourceChecksum: asset.ProcessingSourceSHA256,
		visualVersion: asset.VisualProcessingVersion, privateVersion: asset.PrivateProcessingVersion}
	key := sample.canonicalKey(erasureassessment.Scope{TenantID: asset.TenantID, SubjectID: asset.OwnerID, Jurisdiction: asset.Country})
	client, ok := adapter.client.(s3VersionInventoryAPI)
	if !ok || key == "" || ctx.Err() != nil {
		return unavailable
	}
	ctx, cancel := context.WithTimeout(ctx, erasureProviderBudget)
	defer cancel()
	bucket := aws.String(adapter.bucket)
	versioning, err := client.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: bucket}, purgeNoRetry)
	if err != nil || versioning == nil || ctx.Err() != nil {
		return unavailable
	}
	switch versioning.Status {
	case "":
		return versionNamespaceObservation{state: VersionInventoryUnversioned}
	case types.BucketVersioningStatusEnabled, types.BucketVersioningStatusSuspended:
	default:
		return unavailable
	}

	var observed versionNamespaceObservation
	rootSeen, recordedSeen := false, false
	customEndpoint := adapter.hasCustomS3Endpoint()
	prefix := root + "/"
	seenVersions := make(map[objectVersionCursor]bool)
	add := func(rowKey, versionID *string, marker bool) bool {
		name, version := aws.ToString(rowKey), aws.ToString(versionID)
		identity := objectVersionCursor{name, version}
		if !strings.HasPrefix(name, root) || !validInventoryToken(name) || !validInventoryToken(version) || seenVersions[identity] {
			return false
		}
		seenVersions[identity] = true
		if name != root && !strings.HasPrefix(name, prefix) {
			// A raw S3 prefix can also match neighboring asset names.
			return true
		}
		observed.markers = observed.markers || marker
		switch {
		case name == root:
			rootSeen = true
			observed.original = observed.original || !marker
		case name == key:
			recordedSeen = true
			observed.recorded = observed.recorded || !marker
		case canonicalGeneratedChild(strings.TrimPrefix(name, prefix)):
			observed.additional = observed.additional || !marker
		default:
			observed.unexpected = true
		}
		return true
	}
	input := s3.ListObjectVersionsInput{Bucket: bucket, Prefix: aws.String(root), MaxKeys: aws.Int32(versionNamespacePageSize)}
	seenCursors := make(map[objectVersionCursor]bool)
	for range versionNamespaceMaxPages {
		page, err := client.ListObjectVersions(ctx, &input, purgeNoRetry)
		if err != nil || page == nil || ctx.Err() != nil || page.IsTruncated == nil || len(page.CommonPrefixes) != 0 ||
			len(page.Versions)+len(page.DeleteMarkers) > versionNamespacePageSize {
			return unavailable
		}
		for _, row := range page.Versions {
			if !add(row.Key, row.VersionId, false) {
				return unavailable
			}
		}
		for _, row := range page.DeleteMarkers {
			if !add(row.Key, row.VersionId, true) {
				return unavailable
			}
		}
		if !*page.IsTruncated {
			// Some compatible providers list a root with any retained
			// version as a leaf, even with a current delete marker.
			if rootSeen && customEndpoint {
				return unavailable
			}
			if key != root && !recordedSeen && !adapter.confirmRecordedDerivativeAbsent(ctx, client, bucket, key) {
				return unavailable
			}
			observed.state = VersionInventoryComplete
			return observed
		}
		next := objectVersionCursor{aws.ToString(page.NextKeyMarker), aws.ToString(page.NextVersionIdMarker)}
		// Custom endpoints can decorate a key cursor with an opaque suffix
		// that does not sort monotonically. Keep the query prefix fixed and
		// reject repeated cursors and versions independently of ordering.
		if !strings.HasPrefix(next.key, root) || !validInventoryToken(next.key) || (!customEndpoint && next.key < aws.ToString(input.KeyMarker)) ||
			(next.version != "" && !validInventoryToken(next.version)) || (next.version == "" && (next.key == root || strings.HasPrefix(next.key, prefix))) || seenCursors[next] {
			return unavailable
		}
		seenCursors[next] = true
		input.KeyMarker, input.VersionIdMarker = page.NextKeyMarker, page.NextVersionIdMarker
	}
	return versionNamespaceObservation{state: VersionInventoryTruncated}
}

func canonicalGeneratedChild(suffix string) bool {
	version, checksum, ok := strings.Cut(suffix, "/")
	return ok && (version == VisualProcessingVersion || version == PrivateProcessingVersion) &&
		regexpSHA256.MatchString(checksum) && checksum == strings.ToLower(checksum)
}

func (adapter *S3Adapter) hasCustomS3Endpoint() bool {
	client, ok := adapter.client.(*s3.Client)
	if !ok {
		return false
	}
	options := client.Options()
	return options.BaseEndpoint != nil || options.EndpointResolver != nil ||
		reflect.TypeOf(options.EndpointResolverV2) != reflect.TypeOf(s3.NewDefaultEndpointResolverV2())
}

func (adapter *S3Adapter) confirmRecordedDerivativeAbsent(ctx context.Context, client s3VersionInventoryAPI, bucket *string, key string) bool {
	page, err := client.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: bucket, Prefix: aws.String(key), MaxKeys: aws.Int32(1)}, purgeNoRetry)
	if err != nil || page == nil || ctx.Err() != nil || page.IsTruncated == nil || *page.IsTruncated || len(page.CommonPrefixes) != 0 ||
		len(page.Versions)+len(page.DeleteMarkers) > 1 {
		return false
	}
	isNeighbor := func(name string) bool { return name != key && strings.HasPrefix(name, key) }
	for _, row := range page.Versions {
		if !isNeighbor(aws.ToString(row.Key)) {
			return false
		}
	}
	for _, row := range page.DeleteMarkers {
		if !isNeighbor(aws.ToString(row.Key)) {
			return false
		}
	}
	return adapter.inspectErasureObject(ctx, key).presence == presenceMissing
}
