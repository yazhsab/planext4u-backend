package media

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/yazhsab/planext4u-backend/internal/erasureassessment"
)

type erasureVersionProbe struct {
	s3API
	versioning func(context.Context) (*s3.GetBucketVersioningOutput, error)
	list       func(context.Context, *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error)
}

func (probe erasureVersionProbe) GetBucketVersioning(ctx context.Context, _ *s3.GetBucketVersioningInput, _ ...func(*s3.Options)) (*s3.GetBucketVersioningOutput, error) {
	return probe.versioning(ctx)
}

func (probe erasureVersionProbe) ListObjectVersions(ctx context.Context, input *s3.ListObjectVersionsInput, _ ...func(*s3.Options)) (*s3.ListObjectVersionsOutput, error) {
	return probe.list(ctx, input)
}

func erasureVersionAsset(id string) Asset {
	asset := versionInventoryAsset()
	asset.ID = id
	asset.ObjectKey = objectKey(asset.TenantID, asset.OwnerID, id)
	return asset
}

func TestErasureVersionObservationSamplesOnlyTwoExactKeys(t *testing.T) {
	withData, markers, ignored := erasureVersionAsset("data"), erasureVersionAsset("markers"), erasureVersionAsset("third")
	var providerCalls atomic.Int32
	assessment := &ErasureAssessment{objects: &S3Adapter{bucket: "version-fixture", client: erasureVersionProbe{
		versioning: func(context.Context) (*s3.GetBucketVersioningOutput, error) {
			return &s3.GetBucketVersioningOutput{Status: types.BucketVersioningStatusEnabled}, nil
		},
		list: func(_ context.Context, input *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
			providerCalls.Add(1)
			key := aws.ToString(input.Prefix)
			page := &s3.ListObjectVersionsOutput{IsTruncated: aws.Bool(false),
				DeleteMarkers: []types.DeleteMarkerEntry{{Key: aws.String(key), VersionId: aws.String("synthetic-marker")}}}
			switch key {
			case withData.ObjectKey:
				page.Versions = []types.ObjectVersion{{Key: aws.String(key), VersionId: aws.String("null")}}
			case markers.ObjectKey:
				page.Versions = []types.ObjectVersion{{Key: aws.String(key + "-neighbor"), VersionId: aws.String("synthetic-neighbor")}}
			default:
				t.Error("version probe requested a key outside the two selected owner assets")
			}
			return page, nil
		},
	}}}
	got := assessment.inspectVersionObjects(t.Context(), []Asset{{}, withData, markers, ignored})
	want := erasureassessment.MediaVersionStorage{SampledRows: 2, WithData: 1, MarkersOnly: 1}
	if *got != want || providerCalls.Load() != 2 {
		t.Fatalf("unexpected version observation: %+v, %d lists", *got, providerCalls.Load())
	}
}

func TestErasureVersionObservationDoesNotTreatPartialOrUnavailableAsEmpty(t *testing.T) {
	asset := erasureVersionAsset("exact-object")
	for _, tc := range []struct {
		name       string
		versioning types.BucketVersioningStatus
		list       func(*s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error)
		want       erasureassessment.MediaVersionStorage
	}{
		{name: "complete empty", versioning: types.BucketVersioningStatusEnabled,
			list: func(*s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
				return &s3.ListObjectVersionsOutput{IsTruncated: aws.Bool(false)}, nil
			}, want: erasureassessment.MediaVersionStorage{SampledRows: 1, ObservedEmpty: 1}},
		{name: "unversioned", want: erasureassessment.MediaVersionStorage{SampledRows: 1, Unversioned: 1}},
		{name: "truncated after observing a data version", versioning: types.BucketVersioningStatusEnabled,
			list: func(input *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
				id := aws.ToString(input.VersionIdMarker) + "v"
				return &s3.ListObjectVersionsOutput{IsTruncated: aws.Bool(true), NextKeyMarker: input.Prefix,
					NextVersionIdMarker: aws.String(id), Versions: []types.ObjectVersion{{Key: input.Prefix, VersionId: aws.String(id)}}}, nil
			}, want: erasureassessment.MediaVersionStorage{SampledRows: 1, Truncated: 1}},
		{name: "denied list", versioning: types.BucketVersioningStatusEnabled,
			list: func(*s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
				return nil, errors.New("provider rejected the exact listing")
			}, want: erasureassessment.MediaVersionStorage{SampledRows: 1, Unverified: 1}},
		{name: "malformed list", versioning: types.BucketVersioningStatusEnabled,
			list: func(*s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
				return &s3.ListObjectVersionsOutput{}, nil
			}, want: erasureassessment.MediaVersionStorage{SampledRows: 1, Unverified: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assessment := &ErasureAssessment{objects: &S3Adapter{bucket: "version-fixture", client: erasureVersionProbe{
				versioning: func(context.Context) (*s3.GetBucketVersioningOutput, error) {
					return &s3.GetBucketVersioningOutput{Status: tc.versioning}, nil
				},
				list: func(_ context.Context, input *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
					return tc.list(input)
				},
			}}}
			if got := assessment.inspectVersionObjects(t.Context(), []Asset{asset}); *got != tc.want {
				t.Fatalf("got %+v, want %+v", *got, tc.want)
			}
		})
	}
}

func TestErasureVersionObservationHonorsProviderDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	assessment := &ErasureAssessment{objects: &S3Adapter{bucket: "version-fixture", client: erasureVersionProbe{
		versioning: func(ctx context.Context) (*s3.GetBucketVersioningOutput, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}}}
	got := assessment.inspectVersionObjects(ctx, []Asset{erasureVersionAsset("first"), erasureVersionAsset("second")})
	if *got != (erasureassessment.MediaVersionStorage{SampledRows: 2, Unverified: 2}) || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("deadline reported %+v, context error %v", *got, ctx.Err())
	}
}
