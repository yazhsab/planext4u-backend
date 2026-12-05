//go:build integration

package media

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/yazhsab/planext4u-backend/internal/erasureassessment"
)

func TestErasureVersionObservationAgainstMinIO(t *testing.T) {
	client := barrierScratchClient(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	data, markers, empty := erasureVersionAsset("data"), erasureVersionAsset("markers"), erasureVersionAsset("empty")
	neighbor := empty.ObjectKey + "-neighbor"
	bucket := createPurgeScratchBucket(t, ctx, client, false, data.ObjectKey, markers.ObjectKey, empty.ObjectKey, neighbor)
	if _, err := client.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String(bucket),
		VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled}}); err != nil {
		t.Fatalf("enable isolated bucket versioning: %s", purgeProviderCode(err))
	}
	putPurgeScratchVersion(t, ctx, client, bucket, data.ObjectKey, "historical synthetic bytes", "", nil)
	createPurgeScratchMarker(t, ctx, client, bucket, data.ObjectKey)
	markersVersion := putPurgeScratchVersion(t, ctx, client, bucket, markers.ObjectKey, "temporary synthetic bytes", "", nil)
	createPurgeScratchMarker(t, ctx, client, bucket, markers.ObjectKey)
	if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(markers.ObjectKey), VersionId: aws.String(markersVersion)}); err != nil {
		t.Fatalf("prepare marker-only fixture: %s", purgeProviderCode(err))
	}
	neighborVersion := putPurgeScratchVersion(t, ctx, client, bucket, neighbor, "neighbor synthetic bytes", "", nil)
	adapter, err := NewS3Adapter(client, bucket, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	assessment := &ErasureAssessment{objects: adapter}
	before, err := adapter.InventoryObjectVersions(ctx, data)
	if err != nil || before.State != VersionInventoryComplete || len(before.Entries) != 2 {
		t.Fatal("isolated key should start with historical data and a current delete marker")
	}
	providerCtx, stop := context.WithTimeout(ctx, erasureProviderBudget)
	current := assessment.inspectCurrentObjects(providerCtx, []Asset{data})
	history := assessment.inspectVersionObjects(providerCtx, []Asset{data, markers, empty})
	stop()
	if current.SampledRows != 1 || current.MissingCurrent != 1 ||
		*history != (erasureassessment.MediaVersionStorage{SampledRows: 2, WithData: 1, MarkersOnly: 1}) {
		t.Fatalf("current and historical observations disagreed with isolated provider state: %+v, %+v", current, *history)
	}
	providerCtx, stop = context.WithTimeout(ctx, erasureProviderBudget)
	missing := assessment.inspectVersionObjects(providerCtx, []Asset{empty})
	stop()
	if *missing != (erasureassessment.MediaVersionStorage{SampledRows: 1, ObservedEmpty: 1}) {
		t.Fatalf("prefix neighbor was counted as an exact asset version: %+v", *missing)
	}
	after, err := adapter.InventoryObjectVersions(ctx, data)
	if err != nil || after.State != before.State || !slices.Equal(after.Entries, before.Entries) {
		t.Fatal("the preview modified historical data or a delete marker")
	}
	if _, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(neighbor), VersionId: aws.String(neighborVersion)}); err != nil {
		t.Fatal("the preview modified a neighboring asset")
	}
}
