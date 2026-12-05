//go:build integration

package media

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/yazhsab/planext4u-backend/internal/erasureassessment"
)

func TestErasureVersionNamespaceAgainstMinIO(t *testing.T) {
	client := barrierScratchClient(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	asset := versionNamespaceFixtureAsset("processed-family")
	complete := versionNamespaceFixtureAsset("visible-family")
	empty := erasureVersionAsset("empty-family")
	overflow := erasureVersionAsset("bounded-family")
	root := objectKey(asset.TenantID, asset.OwnerID, asset.ID)
	visibleRoot := objectKey(complete.TenantID, complete.OwnerID, complete.ID)
	additional := visibleRoot + "/" + PrivateProcessingVersion + "/" + strings.Repeat("b", 64)
	unexpected := visibleRoot + "/unexpected"
	neighbor := empty.ObjectKey + "-neighbor/" + VisualProcessingVersion + "/" + strings.Repeat("c", 64)
	keys := []string{root, asset.ObjectKey, complete.ObjectKey, additional, unexpected, neighbor}
	overflowChild := overflow.ObjectKey + "/" + VisualProcessingVersion + "/" + strings.Repeat("d", 64)
	bucket := createPurgeScratchBucket(t, ctx, client, false, append(keys, overflowChild)...)
	if _, err := client.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String(bucket),
		VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled}}); err != nil {
		t.Fatalf("enable isolated bucket versioning: %s", purgeProviderCode(err))
	}
	versions := make([]string, 0, len(keys))
	for _, key := range keys {
		versions = append(versions, putPurgeScratchVersion(t, ctx, client, bucket, key, "synthetic namespace bytes", "", nil))
	}
	createPurgeScratchMarker(t, ctx, client, bucket, asset.ObjectKey)
	createPurgeScratchMarker(t, ctx, client, bucket, complete.ObjectKey)
	adapter, err := NewS3Adapter(client, bucket, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	assessment := &ErasureAssessment{objects: adapter}
	assertNamespace := func(want erasureassessment.MediaVersionNamespace, assets ...Asset) {
		t.Helper()
		if got := assessment.inspectVersionNamespaces(ctx, assets); *got != want {
			t.Fatalf("namespace observation = %+v, want %+v", *got, want)
		}
	}
	exactRoot := erasureVersionAsset(asset.ID)
	rootHistory, rootErr := adapter.InventoryObjectVersions(ctx, exactRoot)
	childHistory, childErr := adapter.InventoryObjectVersions(ctx, asset)
	if rootErr != nil || childErr != nil || len(rootHistory.Entries) != 1 || rootHistory.Entries[0].DeleteMarker ||
		len(childHistory.Entries) != 2 {
		t.Fatal("original and historical derivative must coexist in the provider")
	}
	assertNamespace(erasureassessment.MediaVersionNamespace{SampledRows: 1, Unavailable: 1}, asset)
	createPurgeScratchMarker(t, ctx, client, bucket, root)
	assertNamespace(erasureassessment.MediaVersionNamespace{SampledRows: 1, Unavailable: 1}, asset)
	t.Log("isolated MinIO retained the original and historical derivative while the custom namespace observation declined completeness")
	assertNamespace(erasureassessment.MediaVersionNamespace{SampledRows: 2, Complete: 2, RecordedDerivativeData: 1,
		AdditionalDerivativeData: 1, DeleteMarkers: 1, UnexpectedPaths: 1}, complete, empty, asset)
	for range versionNamespacePageSize*versionNamespaceMaxPages + 1 {
		putPurgeScratchVersion(t, ctx, client, bucket, overflowChild, "synthetic overflow namespace bytes", "", nil)
	}
	assertNamespace(erasureassessment.MediaVersionNamespace{SampledRows: 1, Truncated: 1}, overflow)
	for i, key := range keys {
		if _, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), VersionId: aws.String(versions[i])}); err != nil {
			t.Fatal("the synthetic data version is no longer present")
		}
	}
}
