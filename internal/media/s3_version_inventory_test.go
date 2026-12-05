package media

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func versionInventoryAsset() Asset {
	asset := Asset{ID: "versioned-asset", TenantID: "tenant-1", OwnerID: "owner-1", Country: "IN"}
	asset.ObjectKey = objectKey(asset.TenantID, asset.OwnerID, asset.ID)
	return asset
}

func TestInventoryObjectVersionsS3WireContract(t *testing.T) {
	asset := versionInventoryAsset()
	key := asset.ObjectKey
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/version-fixture" {
			t.Errorf("unexpected S3 request method or bucket")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		if query.Has("versioning") {
			fmt.Fprint(w, `<VersioningConfiguration><Status>Suspended</Status></VersioningConfiguration>`)
			return
		}
		if !query.Has("versions") || query.Get("prefix") != key || query.Get("max-keys") != "100" || query.Has("delimiter") {
			t.Errorf("unexpected S3 list parameters")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !query.Has("key-marker") && !query.Has("version-id-marker") {
			fmt.Fprintf(w, `<ListVersionsResult><IsTruncated>true</IsTruncated><NextKeyMarker>%s</NextKeyMarker><NextVersionIdMarker>null</NextVersionIdMarker>
<DeleteMarker><Key>%s</Key><VersionId>null</VersionId><IsLatest>true</IsLatest></DeleteMarker></ListVersionsResult>`, key, key)
			return
		}
		if query.Get("key-marker") != key || query.Get("version-id-marker") != "null" {
			t.Errorf("continuation did not preserve the literal null marker")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, `<ListVersionsResult><IsTruncated>false</IsTruncated>
<Version><Key>%s</Key><VersionId>opaque/V+1=</VersionId><IsLatest>false</IsLatest></Version>
<Version><Key>%s-sibling</Key><VersionId>foreign-version</VersionId></Version>
<DeleteMarker><Key>%s/derived</Key><VersionId>foreign-marker</VersionId></DeleteMarker></ListVersionsResult>`, key, key, key)
	}))
	defer server.Close()
	client := s3.New(s3.Options{Region: "us-east-1", Credentials: aws.AnonymousCredentials{}, BaseEndpoint: aws.String(server.URL), UsePathStyle: true})
	adapter, err := NewS3Adapter(client, "version-fixture", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	got, err := adapter.InventoryObjectVersions(context.Background(), asset)
	want := ObjectVersionInventory{State: VersionInventoryComplete, BucketVersioning: types.BucketVersioningStatusSuspended,
		Entries: []ObjectVersionEntry{{VersionID: "null", DeleteMarker: true}, {VersionID: "opaque/V+1="}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("inventory = %+v, %v; want %+v", got, err, want)
	}
}

type versionInventoryFixture struct {
	s3API
	state    types.BucketVersioningStatus
	stateErr error
	checks   int
	pages    int
	list     func(int, *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error)
}

func (f *versionInventoryFixture) GetBucketVersioning(_ context.Context, _ *s3.GetBucketVersioningInput, _ ...func(*s3.Options)) (*s3.GetBucketVersioningOutput, error) {
	f.checks++
	return &s3.GetBucketVersioningOutput{Status: f.state}, f.stateErr
}

func (f *versionInventoryFixture) ListObjectVersions(_ context.Context, input *s3.ListObjectVersionsInput, _ ...func(*s3.Options)) (*s3.ListObjectVersionsOutput, error) {
	f.pages++
	return f.list(f.pages, input)
}

func TestInventoryObjectVersionsDistinguishesIncompleteStates(t *testing.T) {
	asset := versionInventoryAsset()
	versionPage := func(id string, more bool) *s3.ListObjectVersionsOutput {
		return &s3.ListObjectVersionsOutput{IsTruncated: aws.Bool(more), NextKeyMarker: aws.String(asset.ObjectKey),
			NextVersionIdMarker: aws.String(id), Versions: []types.ObjectVersion{{Key: aws.String(asset.ObjectKey), VersionId: aws.String(id)}}}
	}
	tests := []struct {
		name    string
		fixture versionInventoryFixture
		state   ObjectVersionInventoryState
		wantErr error
		pages   int
		entries int
	}{
		{name: "never versioned", state: VersionInventoryUnversioned},
		{name: "versioning denied", fixture: versionInventoryFixture{stateErr: errors.New("denied")}, state: VersionInventoryUnavailable, wantErr: ErrDependency},
		{name: "unknown bucket state", fixture: versionInventoryFixture{state: "future"}, state: VersionInventoryUnavailable, wantErr: ErrDependency},
		{name: "complete null object", fixture: versionInventoryFixture{state: types.BucketVersioningStatusEnabled, list: func(_ int, _ *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
			return versionPage("null", false), nil
		}}, state: VersionInventoryComplete, pages: 1, entries: 1},
		{name: "bounded traversal", fixture: versionInventoryFixture{state: types.BucketVersioningStatusEnabled, list: func(page int, _ *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
			return versionPage(fmt.Sprintf("version-%d", page), true), nil
		}}, state: VersionInventoryTruncated, pages: versionInventoryMaxPages, entries: versionInventoryMaxPages},
		{name: "dependency error discards prior observations", fixture: versionInventoryFixture{state: types.BucketVersioningStatusEnabled, list: func(page int, _ *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
			if page == 1 {
				return versionPage("first", true), nil
			}
			return nil, errors.New("unavailable")
		}}, state: VersionInventoryUnavailable, wantErr: ErrDependency, pages: 2},
		{name: "missing exact key version cursor", fixture: versionInventoryFixture{state: types.BucketVersioningStatusEnabled, list: func(_ int, _ *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
			page := versionPage("first", true)
			page.NextVersionIdMarker = nil
			return page, nil
		}}, state: VersionInventoryUnavailable, wantErr: ErrDependency, pages: 1},
		{name: "missing truncation flag", fixture: versionInventoryFixture{state: types.BucketVersioningStatusEnabled, list: func(_ int, _ *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
			return &s3.ListObjectVersionsOutput{}, nil
		}}, state: VersionInventoryUnavailable, wantErr: ErrDependency, pages: 1},
		{name: "replayed cursor", fixture: versionInventoryFixture{state: types.BucketVersioningStatusEnabled, list: func(page int, _ *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
			result := versionPage(fmt.Sprintf("version-%d", page), true)
			result.NextVersionIdMarker = aws.String("replayed")
			return result, nil
		}}, state: VersionInventoryUnavailable, wantErr: ErrDependency, pages: 2},
		{name: "missing version id is not null", fixture: versionInventoryFixture{state: types.BucketVersioningStatusEnabled, list: func(_ int, _ *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
			page := versionPage("", false)
			page.Versions[0].VersionId = nil
			return page, nil
		}}, state: VersionInventoryUnavailable, wantErr: ErrDependency, pages: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			adapter := &S3Adapter{client: &tc.fixture, bucket: "version-fixture"}
			got, err := adapter.InventoryObjectVersions(context.Background(), asset)
			if got.State != tc.state || !errors.Is(err, tc.wantErr) || len(got.Entries) != tc.entries || tc.fixture.pages != tc.pages || tc.fixture.checks != 1 {
				t.Fatalf("inventory = %+v, %v, pages = %d; want %s, %v, %d", got, err, tc.fixture.pages, tc.state, tc.wantErr, tc.pages)
			}
			if tc.name == "complete null object" && got.Entries[0] != (ObjectVersionEntry{VersionID: "null"}) {
				t.Fatalf("null data version lost: %+v", got.Entries[0])
			}
		})
	}
}

func TestInventoryObjectVersionsValidatesRecordedCanonicalKey(t *testing.T) {
	asset := versionInventoryAsset()
	root := asset.ObjectKey
	fixture := &versionInventoryFixture{}
	adapter := &S3Adapter{client: fixture, bucket: "version-fixture"}
	for _, invalid := range []string{root + "-neighbor", root + "/unknown", objectKey(asset.TenantID, "foreign-owner", asset.ID), "tenants/"} {
		asset.ObjectKey = invalid
		got, err := adapter.InventoryObjectVersions(context.Background(), asset)
		if !errors.Is(err, ErrInvalidRequest) || got.State != VersionInventoryUnavailable || fixture.checks != 0 {
			t.Fatalf("invalid record reached S3: %+v, %v", got, err)
		}
	}
	asset.VisualProcessingVersion = VisualProcessingVersion
	asset.SHA256 = strings.Repeat("a", 64)
	asset.ObjectKey = root + "/" + VisualProcessingVersion + "/" + asset.SHA256
	got, err := adapter.InventoryObjectVersions(context.Background(), asset)
	if err != nil || got.State != VersionInventoryUnversioned || fixture.checks != 1 {
		t.Fatalf("canonical processed record was rejected: %+v, %v", got, err)
	}
}
