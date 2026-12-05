package media

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/yazhsab/planext4u-backend/internal/erasureassessment"
)

func versionNamespaceFixtureAsset(id string) Asset {
	asset := erasureVersionAsset(id)
	asset.VisualProcessingVersion, asset.SHA256 = VisualProcessingVersion, strings.Repeat("a", 64)
	asset.ObjectKey += "/" + VisualProcessingVersion + "/" + asset.SHA256
	return asset
}

func TestErasureVersionNamespaceClassifiesBoundedCanonicalFamily(t *testing.T) {
	asset := versionNamespaceFixtureAsset("namespace")
	root := objectKey(asset.TenantID, asset.OwnerID, asset.ID)
	privateChild := root + "/" + PrivateProcessingVersion + "/" + strings.Repeat("b", 64)
	neighbor := root + "-neighbor/" + VisualProcessingVersion + "/" + strings.Repeat("c", 64)
	fixture := &versionInventoryFixture{state: types.BucketVersioningStatusSuspended, list: func(page int, input *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
		if aws.ToString(input.Prefix) != root || aws.ToInt32(input.MaxKeys) != versionNamespacePageSize || input.Delimiter != nil {
			t.Error("namespace listing was not anchored to the exact asset root")
		}
		if page == 1 {
			return &s3.ListObjectVersionsOutput{IsTruncated: aws.Bool(true), NextKeyMarker: aws.String(root), NextVersionIdMarker: aws.String("null"),
				Versions: []types.ObjectVersion{{Key: aws.String(root), VersionId: aws.String("null")}}}, nil
		}
		if aws.ToString(input.KeyMarker) != root || aws.ToString(input.VersionIdMarker) != "null" {
			t.Error("namespace cursor lost its literal null version")
		}
		return &s3.ListObjectVersionsOutput{IsTruncated: aws.Bool(false), Versions: []types.ObjectVersion{
			{Key: aws.String(asset.ObjectKey), VersionId: aws.String("same-version-different-keys")},
			{Key: aws.String(privateChild), VersionId: aws.String("same-version-different-keys")},
			{Key: aws.String(neighbor), VersionId: aws.String("foreign-version")},
		}, DeleteMarkers: []types.DeleteMarkerEntry{{Key: aws.String(root + "/unknown/path"), VersionId: aws.String("unexpected-marker")}}}, nil
	}}
	assessment := &ErasureAssessment{objects: &S3Adapter{bucket: "namespace-fixture", client: fixture}}
	got := assessment.inspectVersionNamespaces(t.Context(), []Asset{{}, asset})
	want := erasureassessment.MediaVersionNamespace{SampledRows: 1, Complete: 1, OriginalData: 1, RecordedDerivativeData: 1,
		AdditionalDerivativeData: 1, DeleteMarkers: 1, UnexpectedPaths: 1}
	if *got != want || fixture.pages != 2 || fixture.checks != 1 {
		t.Fatalf("namespace = %+v, %d pages, %d version checks, want %+v", *got, fixture.pages, fixture.checks, want)
	}
}

type namespaceHeadFixture struct {
	*versionInventoryFixture
	present bool
	heads   int
}

func (fixture *namespaceHeadFixture) HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	fixture.heads++
	if fixture.present {
		return &s3.HeadObjectOutput{}, nil
	}
	return nil, &types.NoSuchKey{}
}

func TestErasureVersionNamespaceRefusesContradictoryRecordedDerivative(t *testing.T) {
	asset := versionNamespaceFixtureAsset("omitted-child")
	root := objectKey(asset.TenantID, asset.OwnerID, asset.ID)
	for _, tc := range []struct {
		name           string
		exactData      bool
		currentPresent bool
		want           ObjectVersionInventoryState
	}{
		{name: "retained child found by exact listing", exactData: true, want: VersionInventoryUnavailable},
		{name: "current child hidden in both listings", currentPresent: true, want: VersionInventoryUnavailable},
		{name: "matching absent observations", want: VersionInventoryComplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &namespaceHeadFixture{present: tc.currentPresent, versionInventoryFixture: &versionInventoryFixture{
				state: types.BucketVersioningStatusEnabled,
				list: func(page int, input *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
					result := &s3.ListObjectVersionsOutput{IsTruncated: aws.Bool(false)}
					if page == 1 {
						if aws.ToString(input.Prefix) != root {
							t.Error("initial namespace prefix is not the original")
						}
						return result, nil
					}
					if aws.ToString(input.Prefix) != asset.ObjectKey || aws.ToInt32(input.MaxKeys) != 1 {
						t.Error("fallback did not check only the missing recorded derivative")
					}
					if tc.exactData {
						result.Versions = []types.ObjectVersion{{Key: aws.String(asset.ObjectKey), VersionId: aws.String("known-version")}}
					}
					return result, nil
				},
			}}
			adapter := &S3Adapter{bucket: "namespace-fixture", client: fixture}
			wantHeads := 1
			if tc.exactData {
				wantHeads = 0
			}
			if got := adapter.observeVersionNamespace(t.Context(), asset); got != (versionNamespaceObservation{state: tc.want}) ||
				fixture.pages != 2 || fixture.heads != wantHeads {
				t.Fatalf("namespace = %+v with %d lists and %d HEADs, want %s", got, fixture.pages, fixture.heads, tc.want)
			}
		})
	}
}

func TestErasureVersionNamespaceDiscardsPartialFactsAndInvalidKeys(t *testing.T) {
	asset := erasureVersionAsset("bounded")
	for _, tc := range []struct {
		name      string
		versioned bool
		malformed bool
		want      ObjectVersionInventoryState
		pages     int
	}{
		{name: "unversioned", want: VersionInventoryUnversioned},
		{name: "foreign version returned", versioned: true, malformed: true, want: VersionInventoryUnavailable, pages: 1},
		{name: "truncated after data seen", versioned: true, want: VersionInventoryTruncated, pages: versionNamespaceMaxPages},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &versionInventoryFixture{list: func(page int, input *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
				key := asset.ObjectKey
				if tc.malformed {
					key = erasureVersionAsset("different-scope").ObjectKey
				}
				id := aws.String(fmt.Sprintf("version-%d", page))
				return &s3.ListObjectVersionsOutput{IsTruncated: aws.Bool(true), NextKeyMarker: input.Prefix, NextVersionIdMarker: id,
					Versions: []types.ObjectVersion{{Key: aws.String(key), VersionId: id}}}, nil
			}}
			if tc.versioned {
				fixture.state = types.BucketVersioningStatusEnabled
			}
			adapter := &S3Adapter{bucket: "namespace-fixture", client: fixture}
			foreign := asset
			foreign.OwnerID = "outside-asset-binding"
			if got := adapter.observeVersionNamespace(t.Context(), foreign); got.state != VersionInventoryUnavailable || fixture.checks != 0 {
				t.Fatal("foreign asset was queried")
			}
			if got := adapter.observeVersionNamespace(t.Context(), asset); got != (versionNamespaceObservation{state: tc.want}) || fixture.pages != tc.pages {
				t.Fatalf("namespace = %+v, %d pages, want %s, %d pages", got, fixture.pages, tc.want, tc.pages)
			}
		})
	}
}
