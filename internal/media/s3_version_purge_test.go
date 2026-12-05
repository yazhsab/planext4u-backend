package media

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

type versionPurgeFixture struct {
	s3API
	t             *testing.T
	key           string
	now           time.Time
	entries       []ObjectVersionEntry
	trace         []string
	versioning    types.BucketVersioningStatus
	lockErr       error
	retention     func(string) (*s3.GetObjectRetentionOutput, error)
	legalHold     func(string) (*s3.GetObjectLegalHoldOutput, error)
	failDelete    string
	loseDeleteACK bool
	keepMarker    bool
	newData       bool
	wrongHead     bool
	lists         int
}

func versionPurgeAPIError(code string) error {
	return &smithy.GenericAPIError{Code: code, Fault: smithy.FaultClient}
}

func versionPurgeTest(t *testing.T) (*S3Adapter, *versionPurgeFixture, Asset, time.Time) {
	t.Helper()
	asset := versionInventoryAsset()
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-24 * time.Hour)
	fixture := &versionPurgeFixture{t: t, key: asset.ObjectKey, now: now, versioning: types.BucketVersioningStatusEnabled,
		entries: []ObjectVersionEntry{
			{VersionID: "latest/+version", LastModified: cutoff},
			{VersionID: "null", LastModified: cutoff.Add(-time.Hour)},
			{VersionID: "marker", DeleteMarker: true, LastModified: now},
		},
	}
	return &S3Adapter{client: fixture, bucket: "version-fixture", clock: func() time.Time { return now }}, fixture, asset, cutoff
}

func (f *versionPurgeFixture) GetBucketVersioning(context.Context, *s3.GetBucketVersioningInput, ...func(*s3.Options)) (*s3.GetBucketVersioningOutput, error) {
	return &s3.GetBucketVersioningOutput{Status: f.versioning}, nil
}

func (f *versionPurgeFixture) ListObjectVersions(_ context.Context, input *s3.ListObjectVersionsInput, _ ...func(*s3.Options)) (*s3.ListObjectVersionsOutput, error) {
	if aws.ToString(input.Bucket) != "version-fixture" || aws.ToString(input.Prefix) != f.key {
		f.t.Fatal("listing escaped the exact object prefix")
	}
	f.lists++
	f.trace = append(f.trace, "list")
	if f.newData && f.lists == 2 {
		f.entries = append(f.entries, ObjectVersionEntry{VersionID: "concurrent-data", LastModified: f.now})
	}
	result := &s3.ListObjectVersionsOutput{IsTruncated: aws.Bool(false),
		Versions: []types.ObjectVersion{{Key: aws.String(f.key + "-neighbor"), VersionId: aws.String("never-delete")}}}
	for _, item := range f.entries {
		if item.DeleteMarker {
			result.DeleteMarkers = append(result.DeleteMarkers, types.DeleteMarkerEntry{Key: aws.String(f.key), VersionId: aws.String(item.VersionID)})
		} else {
			var modified *time.Time
			if !item.LastModified.IsZero() {
				modified = aws.Time(item.LastModified)
			}
			result.Versions = append(result.Versions, types.ObjectVersion{Key: aws.String(f.key), VersionId: aws.String(item.VersionID), LastModified: modified})
		}
	}
	return result, nil
}

func (f *versionPurgeFixture) GetObjectLockConfiguration(_ context.Context, input *s3.GetObjectLockConfigurationInput, _ ...func(*s3.Options)) (*s3.GetObjectLockConfigurationOutput, error) {
	if aws.ToString(input.Bucket) != "version-fixture" {
		f.t.Fatal("bucket lock read escaped its scope")
	}
	f.trace = append(f.trace, "lock")
	if f.lockErr != nil {
		return nil, f.lockErr
	}
	return &s3.GetObjectLockConfigurationOutput{ObjectLockConfiguration: &types.ObjectLockConfiguration{ObjectLockEnabled: types.ObjectLockEnabledEnabled}}, nil
}

func (f *versionPurgeFixture) versionRequest(bucket, key, version *string) string {
	f.t.Helper()
	if aws.ToString(bucket) != "version-fixture" || aws.ToString(key) != f.key || aws.ToString(version) == "" {
		f.t.Fatal("request did not name the exact version and scoped key")
	}
	return *version
}

func (f *versionPurgeFixture) HeadObject(_ context.Context, input *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	version := f.versionRequest(input.Bucket, input.Key, input.VersionId)
	f.trace = append(f.trace, "head:"+version)
	if f.wrongHead {
		return &s3.HeadObjectOutput{VersionId: aws.String("wrong-version")}, nil
	}
	return &s3.HeadObjectOutput{VersionId: input.VersionId}, nil
}

func (f *versionPurgeFixture) GetObjectRetention(_ context.Context, input *s3.GetObjectRetentionInput, _ ...func(*s3.Options)) (*s3.GetObjectRetentionOutput, error) {
	version := f.versionRequest(input.Bucket, input.Key, input.VersionId)
	f.trace = append(f.trace, "retention:"+version)
	if f.retention != nil {
		return f.retention(version)
	}
	return nil, versionPurgeAPIError("NoSuchObjectLockConfiguration")
}

func (f *versionPurgeFixture) GetObjectLegalHold(_ context.Context, input *s3.GetObjectLegalHoldInput, _ ...func(*s3.Options)) (*s3.GetObjectLegalHoldOutput, error) {
	version := f.versionRequest(input.Bucket, input.Key, input.VersionId)
	f.trace = append(f.trace, "hold:"+version)
	if f.legalHold != nil {
		return f.legalHold(version)
	}
	return &s3.GetObjectLegalHoldOutput{LegalHold: &types.ObjectLockLegalHold{Status: types.ObjectLockLegalHoldStatusOff}}, nil
}

func (f *versionPurgeFixture) DeleteObject(_ context.Context, input *s3.DeleteObjectInput, options ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	version := f.versionRequest(input.Bucket, input.Key, input.VersionId)
	var config s3.Options
	for _, option := range options {
		option(&config)
	}
	if input.BypassGovernanceRetention != nil || input.MFA != nil || config.Retryer == nil || config.Retryer.MaxAttempts() != 1 {
		f.t.Fatal("purge requested bypass, override, or automatic mutation retry")
	}
	f.trace = append(f.trace, "delete:"+version)
	for i, item := range f.entries {
		if item.VersionID != version {
			continue
		}
		if f.failDelete == version && !f.loseDeleteACK {
			return nil, versionPurgeAPIError("AccessDenied")
		}
		if !item.DeleteMarker || !f.keepMarker {
			f.entries = append(f.entries[:i], f.entries[i+1:]...)
		}
		if f.failDelete == version {
			return nil, errors.New("lost acknowledgement")
		}
		return &s3.DeleteObjectOutput{VersionId: input.VersionId, DeleteMarker: aws.Bool(item.DeleteMarker)}, nil
	}
	f.t.Fatal("unlisted version deletion attempted")
	return nil, nil
}

func TestPurgeObjectVersionsChecksAllDataThenDeletesMarkers(t *testing.T) {
	adapter, f, asset, cutoff := versionPurgeTest(t)
	if err := adapter.PurgeObjectVersions(t.Context(), asset, cutoff); err != nil {
		t.Fatal(err)
	}
	want := []string{"list", "lock", "retention:latest/+version", "hold:latest/+version", "retention:null", "hold:null",
		"delete:null", "delete:latest/+version", "list", "delete:marker", "list"}
	if !reflect.DeepEqual(f.trace, want) || len(f.entries) != 0 {
		t.Fatalf("purge trace = %v, remaining = %v", f.trace, f.entries)
	}
	if err := adapter.PurgeObjectVersions(t.Context(), asset, cutoff); err != nil || f.lists != 4 {
		t.Fatalf("empty retry was not verified: %v, lists=%d", err, f.lists)
	}
}

func TestPurgeObjectVersionsUsesEarlierClock(t *testing.T) {
	adapter, f, asset, _ := versionPurgeTest(t)
	approvedCutoff := f.now.Add(time.Second)
	f.entries[0].LastModified = f.now.Add(time.Millisecond)
	if err := adapter.PurgeObjectVersions(t.Context(), asset, approvedCutoff); !errors.Is(err, ErrVersionPurgeBlocked) ||
		len(f.entries) != 3 || !reflect.DeepEqual(f.trace, []string{"list"}) {
		t.Fatalf("future provider data reached a mutation: %v, calls %v", err, f.trace)
	}
	f.entries[0].LastModified = f.now
	if err := adapter.PurgeObjectVersions(t.Context(), asset, approvedCutoff); err != nil || len(f.entries) != 0 {
		t.Fatalf("data aged under both clocks could not be verified: %v, remaining %v", err, f.entries)
	}
}

func TestPurgeObjectVersionsBlocksBeforeFirstDelete(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*versionPurgeFixture)
	}{
		{"missing modification date", func(f *versionPurgeFixture) { f.entries[1].LastModified = time.Time{} }},
		{"data newer than cutoff", func(f *versionPurgeFixture) { f.entries[1].LastModified = f.now }},
		{"bucket config denied", func(f *versionPurgeFixture) { f.lockErr = versionPurgeAPIError("AccessDenied") }},
		{"disabled bucket exact HEAD disagreement", func(f *versionPurgeFixture) {
			f.lockErr, f.wrongHead = versionPurgeAPIError("ObjectLockConfigurationNotFoundError"), true
		}},
		{"unknown retention", func(f *versionPurgeFixture) {
			f.retention = func(string) (*s3.GetObjectRetentionOutput, error) { return &s3.GetObjectRetentionOutput{}, nil }
		}},
		{"active governance retention", func(f *versionPurgeFixture) {
			f.retention = func(string) (*s3.GetObjectRetentionOutput, error) {
				return &s3.GetObjectRetentionOutput{Retention: &types.ObjectLockRetention{Mode: types.ObjectLockRetentionModeGovernance,
					RetainUntilDate: aws.Time(f.now.Add(time.Hour))}}, nil
			}
		}},
		{"active compliance retention", func(f *versionPurgeFixture) {
			f.retention = func(string) (*s3.GetObjectRetentionOutput, error) {
				return &s3.GetObjectRetentionOutput{Retention: &types.ObjectLockRetention{Mode: types.ObjectLockRetentionModeCompliance,
					RetainUntilDate: aws.Time(f.now.Add(time.Hour))}}, nil
			}
		}},
		{"legal hold on last checked data version", func(f *versionPurgeFixture) {
			f.legalHold = func(id string) (*s3.GetObjectLegalHoldOutput, error) {
				status := types.ObjectLockLegalHoldStatusOff
				if id == "null" {
					status = types.ObjectLockLegalHoldStatusOn
				}
				return &s3.GetObjectLegalHoldOutput{LegalHold: &types.ObjectLockLegalHold{Status: status}}, nil
			}
		}},
		{"unknown legal hold", func(f *versionPurgeFixture) {
			f.legalHold = func(string) (*s3.GetObjectLegalHoldOutput, error) { return nil, versionPurgeAPIError("AccessDenied") }
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			adapter, f, asset, cutoff := versionPurgeTest(t)
			test.change(f)
			if err := adapter.PurgeObjectVersions(t.Context(), asset, cutoff); !errors.Is(err, ErrVersionPurgeBlocked) ||
				strings.Contains(strings.Join(f.trace, " "), "delete:") || len(f.entries) != 3 {
				t.Fatalf("unsafe purge outcome: %v, calls %v", err, f.trace)
			}
		})
	}
}

func TestPurgeObjectVersionsPreservesMarkersOnDataFailureOrUncertainProof(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*versionPurgeFixture)
		want   error
	}{
		{"retention changes during delete", func(f *versionPurgeFixture) { f.failDelete = "latest/+version" }, ErrVersionPurgeBlocked},
		{"lost data delete acknowledgement", func(f *versionPurgeFixture) { f.failDelete, f.loseDeleteACK = "null", true }, ErrDependency},
		{"new data observed before marker phase", func(f *versionPurgeFixture) { f.newData = true }, ErrDependency},
	} {
		t.Run(test.name, func(t *testing.T) {
			adapter, f, asset, cutoff := versionPurgeTest(t)
			test.change(f)
			if err := adapter.PurgeObjectVersions(t.Context(), asset, cutoff); !errors.Is(err, test.want) ||
				strings.Contains(strings.Join(f.trace, " "), "delete:marker") {
				t.Fatalf("data failure did not retain marker: %v, calls %v", err, f.trace)
			}
			if f.loseDeleteACK {
				f.failDelete = ""
				if err := adapter.PurgeObjectVersions(t.Context(), asset, cutoff); err != nil || len(f.entries) != 0 {
					t.Fatalf("fresh retry could not recover lost acknowledgement: %v, remaining %v", err, f.entries)
				}
			}
		})
	}
}

func TestPurgeObjectVersionsRequiresCanonicalKeyAndFinalEmptyListing(t *testing.T) {
	adapter, f, asset, cutoff := versionPurgeTest(t)
	foreign := asset
	foreign.ObjectKey += "-neighbor"
	if err := adapter.PurgeObjectVersions(t.Context(), foreign, cutoff); !errors.Is(err, ErrInvalidRequest) || f.lists != 0 {
		t.Fatalf("invalid scope reached provider: %v, calls %v", err, f.trace)
	}
	f.versioning = ""
	if err := adapter.PurgeObjectVersions(t.Context(), asset, cutoff); !errors.Is(err, ErrDependency) || f.lists != 0 {
		t.Fatalf("unversioned bucket was not blocked: %v, calls %v", err, f.trace)
	}
	f.versioning = types.BucketVersioningStatusSuspended
	f.lockErr = versionPurgeAPIError("ObjectLockConfigurationNotFoundError")
	f.keepMarker = true
	if err := adapter.PurgeObjectVersions(t.Context(), asset, cutoff); !errors.Is(err, ErrDependency) || len(f.entries) != 1 || !f.entries[0].DeleteMarker {
		t.Fatalf("marker remained after provider acknowledgement: %v, remaining %v", err, f.entries)
	}
	f.keepMarker = false
	if err := adapter.PurgeObjectVersions(t.Context(), asset, cutoff); err != nil || len(f.entries) != 0 {
		t.Fatalf("marker-only retry failed: %v, remaining %v", err, f.entries)
	}
}
