//go:build integration

package media

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/erasureassessment"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

type mediaErasureObjectFixture struct {
	erasureVersionProbe
	head func(context.Context, string) (*s3.HeadObjectOutput, error)
}

func (f mediaErasureObjectFixture) HeadObject(ctx context.Context, input *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	if aws.ToString(input.Bucket) != "test-private-media" || input.VersionId != nil || len(opts) != 1 {
		return nil, errors.New("unexpected HEAD shape")
	}
	return f.head(ctx, aws.ToString(input.Key))
}

func TestMediaErasureAssessmentAgainstPostgres(t *testing.T) {
	dsn := os.Getenv("MEDIA_ERASURE_ASSESSMENT_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("MEDIA_ERASURE_ASSESSMENT_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	root, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	catalog, err := migrations.Discover(migrationRoot)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := root.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	err = runner.Up(ctx, catalog, "all")
	conn.Release()
	if err != nil {
		t.Fatal(err)
	}
	cfg := root.Config()
	cfg.MinConns, cfg.MaxConns = 0, 1
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, `SET ROLE planext4u_media_runtime`)
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	repository, err := NewPostgresRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	tenant, subject, foreignTenant := uuid.NewString(), uuid.NewString(), uuid.NewString()
	scope := erasureassessment.Scope{TenantID: tenant, SubjectID: subject, Jurisdiction: "IN"}
	now := time.Now().UTC()
	checksum := strings.Repeat("a", 64)
	sealedChecksum := strings.Repeat("b", 64)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	insert := func(tenant, owner, country, id, key, class, purpose string, state State, resource, privateVersion, sourceChecksum *string) {
		t.Helper()
		exec(`INSERT INTO media.assets(id,tenant_id,country,owner_id,object_key,content_type,size_bytes,
			checksum_sha256,status,classification,purpose,lifecycle_state,upload_expires_at,version,created_at,updated_at,
			resource_id,private_processing_version,processing_source_sha256)
			VALUES($1,$2,$3,$4,$5,'image/jpeg',100,$6,$7,$8,$9,$10,$11::timestamptz+interval '1 hour',1,$11,$11,$12,$13,$14)`,
			id, tenant, country, owner, key, checksum, legacyStatus(state), class, purpose, state, now, resource, privateVersion, sourceChecksum)
	}
	const deletedID, readyID = "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"
	invalidID, unavailableID, noHeadersID, cleanupID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	readyKey := objectKey(tenant, subject, readyID)
	deletedRoot := objectKey(tenant, subject, deletedID)
	deletedKey := deletedRoot + "/" + PrivateProcessingVersion + "/" + sealedChecksum
	unavailableKey := objectKey(tenant, subject, unavailableID)
	noHeadersKey := objectKey(tenant, subject, noHeadersID)
	cleanupKey := objectKey(tenant, subject, cleanupID)
	foreignKey := objectKey(foreignTenant, subject, invalidID)
	resource, privateVersion := "private-resource", PrivateProcessingVersion
	insert(tenant, subject, "IN", readyID, readyKey, "RESTRICTED", "IDENTITY_DOCUMENT", StateReady, nil, nil, nil)
	insert(tenant, subject, "IN", deletedID, deletedKey, "CONFIDENTIAL", "DELIVERY_PHOTO", StateDeleted, &resource, &privateVersion, &sealedChecksum)
	insert(tenant, subject, "IN", invalidID, foreignKey, "RESTRICTED", "IDENTITY_DOCUMENT", StatePendingUpload, nil, nil, nil)
	insert(tenant, subject, "IN", unavailableID, unavailableKey, "RESTRICTED", "IDENTITY_DOCUMENT", StateExpired, nil, nil, nil)
	insert(tenant, subject, "IN", noHeadersID, noHeadersKey, "INTERNAL", "SOCIAL_VOICE", StateRejected, nil, nil, nil)
	insert(tenant, subject, "IN", cleanupID, cleanupKey, "RESTRICTED", "IDENTITY_DOCUMENT", StateDeleted, nil, nil, nil)
	_, err = root.Exec(ctx, `INSERT INTO media.processing_jobs(asset_id,tenant_id,country,owner_id,next_attempt_at,created_at)
		VALUES($1,$2,'IN',$3,clock_timestamp(),clock_timestamp())`, deletedID, tenant, subject)
	var retainedPhotoError *pgconn.PgError
	if !errors.As(err, &retainedPhotoError) || retainedPhotoError.Code != "P4M01" {
		t.Fatalf("retained delivery photo admitted cleanup: %v", err)
	}
	// A tombstoned original that was never processed can still have legitimate
	// cleanup work; the retained delivery photo must not enter that queue.
	exec(`INSERT INTO media.processing_jobs(asset_id,tenant_id,country,owner_id,next_attempt_at,created_at)
		VALUES($1,$2,'IN',$3,clock_timestamp(),clock_timestamp())`, cleanupID, tenant, subject)
	for _, other := range []struct{ tenant, owner, country, classification, purpose string }{
		{tenant, subject, "NG", "RESTRICTED", "IDENTITY_DOCUMENT"},
		{tenant, "foreign-owner", "IN", "RESTRICTED", "IDENTITY_DOCUMENT"},
		{foreignTenant, subject, "IN", "RESTRICTED", "IDENTITY_DOCUMENT"},
		{tenant, subject, "IN", "PUBLIC", "CATALOG_IMAGE"},
	} {
		id := uuid.NewString()
		insert(other.tenant, other.owner, other.country, id, objectKey(other.tenant, other.owner, id), other.classification, other.purpose, StateReady, nil, nil, nil)
	}
	var heads atomic.Int32
	var versions atomic.Int32
	var outage atomic.Bool
	objects := &S3Adapter{bucket: "test-private-media", clock: func() time.Time { return now }, client: mediaErasureObjectFixture{
		erasureVersionProbe: erasureVersionProbe{
			versioning: func(context.Context) (*s3.GetBucketVersioningOutput, error) {
				return &s3.GetBucketVersioningOutput{Status: types.BucketVersioningStatusEnabled}, nil
			},
			list: func(_ context.Context, input *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
				versions.Add(1)
				switch aws.ToString(input.Prefix) {
				case deletedRoot:
					return &s3.ListObjectVersionsOutput{IsTruncated: aws.Bool(false), Versions: []types.ObjectVersion{
						{Key: input.Prefix, VersionId: aws.String("synthetic-original-version")},
						{Key: aws.String(deletedKey), VersionId: aws.String("synthetic-history-id")},
					}}, nil
				case readyKey, deletedKey, unavailableKey, noHeadersKey:
					return &s3.ListObjectVersionsOutput{IsTruncated: aws.Bool(false), Versions: []types.ObjectVersion{
						{Key: input.Prefix, VersionId: aws.String("synthetic-history-id")},
					}}, nil
				default:
					t.Error("version observation escaped the canonical owner sample")
					return nil, errors.New("wrong version listing scope")
				}
			},
		},
		head: func(ctx context.Context, key string) (*s3.HeadObjectOutput, error) {
			heads.Add(1)
			if outage.Load() {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			switch key {
			case readyKey:
				return &s3.HeadObjectOutput{ObjectLockMode: types.ObjectLockModeCompliance,
					ObjectLockRetainUntilDate: aws.Time(now.Add(time.Hour)), ObjectLockLegalHoldStatus: types.ObjectLockLegalHoldStatusOn}, nil
			case deletedKey, cleanupKey:
				return nil, &types.NotFound{}
			case unavailableKey:
				return nil, errors.New("access denied")
			case noHeadersKey:
				return &s3.HeadObjectOutput{}, nil
			default:
				t.Error("HEAD escaped the exact set of canonical scoped keys")
				return nil, errors.New("wrong object key")
			}
		},
	}}
	assessment, err := NewErasureAssessment(repository, objects, ErasureAssessmentOptions{
		Scopes: []ErasureAssessmentScope{{TenantID: tenant, Country: "IN"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = assessment.Ready(ctx); err != nil || heads.Load() != 0 {
		t.Fatalf("DB readiness reached provider: heads %d, error %v", heads.Load(), err)
	}
	key := []byte("synthetic-dedicated-media-erasure-proof-key")
	handler, err := erasureassessment.NewMediaServer(assessment, key)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	client, err := erasureassessment.NewMediaClient(server.URL, key, true)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	first, err := client.AssessMedia(ctx, scope)
	wantInventory := erasureassessment.MediaInventory{AssetRows: 6, PendingUpload: 1, Ready: 1, Rejected: 1, Expired: 1, Tombstoned: 2, CleanupPending: 1, ResourceBound: 1}
	wantStorage := erasureassessment.MediaStorage{SampledRows: 6, Present: 2, MissingCurrent: 2, Unverified: 2, ActiveRetention: 1, RetentionUnverified: 1, LegalHoldOn: 1, LegalHoldUnverified: 1}
	if err != nil || first.Inventory != wantInventory || first.Storage != wantStorage || first.VersionStorage != nil || first.VersionNamespace != nil || heads.Load() != 5 || versions.Load() != 0 {
		t.Fatalf("unexpected owner evidence %+v, heads %d, error %v", first, heads.Load(), err)
	}
	raw, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{tenant, subject, readyID, deletedID, resource, checksum, readyKey, "image/jpeg"} {
		if strings.Contains(string(raw), value) {
			t.Fatal("private identifier or object metadata escaped owner output")
		}
	}
	for _, foreign := range []erasureassessment.Scope{
		{TenantID: foreignTenant, SubjectID: subject, Jurisdiction: "IN"},
		{TenantID: tenant, SubjectID: subject, Jurisdiction: "NG"},
	} {
		if _, err = client.AssessMedia(ctx, foreign); !errors.Is(err, erasureassessment.ErrDenied) {
			t.Fatalf("unbound scope was accepted, error %v", err)
		}
	}
	empty, err := client.AssessMedia(ctx, erasureassessment.Scope{TenantID: tenant, SubjectID: "no-matching-rows", Jurisdiction: "IN"})
	if err != nil || empty.Inventory.AssetRows != 0 || empty.Storage.SampledRows != 0 || heads.Load() != 5 {
		t.Fatalf("empty assessment unexpectedly checked provider %+v, heads %d, error %v", empty, heads.Load(), err)
	}
	outage.Store(true)
	degraded, err := client.AssessMedia(ctx, scope)
	if err != nil || degraded.Inventory != wantInventory || degraded.Storage != (erasureassessment.MediaStorage{SampledRows: 6, Unverified: 6}) {
		t.Fatalf("provider outage erased DB evidence %+v, error %v", degraded, err)
	}
	var state string
	var complete *time.Time
	if err = root.QueryRow(ctx, `SELECT a.lifecycle_state,j.completed_at FROM media.assets a
		JOIN media.processing_jobs j ON j.asset_id=a.id WHERE a.id=$1`, cleanupID).Scan(&state, &complete); err != nil || state != string(StateDeleted) || complete != nil {
		t.Fatalf("assessment modified owner state %q, %v, %v", state, complete, err)
	}
	var retainedPhotoJobs int
	if err = root.QueryRow(ctx, `SELECT lifecycle_state,(SELECT count(*) FROM media.processing_jobs WHERE asset_id=$1)
		FROM media.assets WHERE id=$1`, deletedID).Scan(&state, &retainedPhotoJobs); err != nil || state != string(StateDeleted) || retainedPhotoJobs != 0 {
		t.Fatalf("assessment changed retained delivery photo: state %q, jobs %d, error %v", state, retainedPhotoJobs, err)
	}
	exec(`INSERT INTO media.assets(id,tenant_id,country,owner_id,object_key,content_type,size_bytes,
		checksum_sha256,status,classification,purpose,lifecycle_state,upload_expires_at,version,created_at,updated_at)
		SELECT gen_random_uuid(),$1,'IN','truncated-subject','synthetic-noncanonical-'||n,'image/jpeg',100,
		$2,'PENDING','RESTRICTED','IDENTITY_DOCUMENT','PENDING_UPLOAD',clock_timestamp()+interval '1 hour',1,clock_timestamp(),clock_timestamp()
		FROM generate_series(1,$3) n`, tenant, checksum, erasureassessment.MediaInventoryLimit+1)
	bounded, err := client.AssessMedia(ctx, erasureassessment.Scope{TenantID: tenant, SubjectID: "truncated-subject", Jurisdiction: "IN"})
	if err != nil || bounded.Inventory != (erasureassessment.MediaInventory{AssetRows: erasureassessment.MediaInventoryLimit,
		PendingUpload: erasureassessment.MediaInventoryLimit, Truncated: true}) ||
		bounded.Storage != (erasureassessment.MediaStorage{SampledRows: erasureassessment.MediaStorageLimit, Unverified: erasureassessment.MediaStorageLimit}) ||
		heads.Load() != 10 {
		t.Fatalf("unbounded or ambiguous inventory %+v, heads %d, error %v", bounded, heads.Load(), err)
	}
	outage.Store(false)
	withVersions, err := NewErasureAssessment(repository, objects, ErasureAssessmentOptions{
		Scopes: []ErasureAssessmentScope{{TenantID: tenant, Country: "IN"}}, ObserveVersions: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := withVersions.AssessMedia(ctx, erasureassessment.Scope{TenantID: tenant, SubjectID: subject, Jurisdiction: "NG"}); !errors.Is(err, erasureassessment.ErrDenied) || versions.Load() != 0 {
		t.Fatal("unbound country reached the optional version listing")
	}
	observed, err := withVersions.AssessMedia(ctx, scope)
	wantVersions := erasureassessment.MediaVersionStorage{SampledRows: 2, WithData: 2}
	if err != nil || observed.VersionStorage == nil || *observed.VersionStorage != wantVersions || observed.VersionNamespace != nil ||
		observed.Storage != wantStorage || versions.Load() != 2 {
		t.Fatalf("optional version observation changed the owner sample or existing evidence: %+v, calls %d, error %v", observed, versions.Load(), err)
	}
	raw, err = json.Marshal(observed)
	if err != nil || strings.Contains(string(raw), "synthetic-history-id") || strings.Contains(string(raw), subject) {
		t.Fatal("version observation exposed identifiers")
	}
	withNamespace, err := NewErasureAssessment(repository, objects, ErasureAssessmentOptions{
		Scopes: []ErasureAssessmentScope{{TenantID: tenant, Country: "IN"}}, ObserveVersionNamespace: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	namespaceHandler, err := erasureassessment.NewMediaServer(withNamespace, key)
	if err != nil {
		t.Fatal(err)
	}
	namespaceServer := httptest.NewServer(namespaceHandler)
	defer namespaceServer.Close()
	namespaceClient, err := erasureassessment.NewMediaClient(namespaceServer.URL, key, true)
	if err != nil {
		t.Fatal(err)
	}
	defer namespaceClient.CloseIdleConnections()
	if _, err := namespaceClient.AssessMedia(ctx, erasureassessment.Scope{TenantID: tenant, SubjectID: subject, Jurisdiction: "NG"}); !errors.Is(err, erasureassessment.ErrDenied) || versions.Load() != 2 {
		t.Fatal("unbound country reached the optional namespace listing")
	}
	namespaces, err := namespaceClient.AssessMedia(ctx, scope)
	wantNamespace := erasureassessment.MediaVersionNamespace{SampledRows: 2, Complete: 2, OriginalData: 2, RecordedDerivativeData: 1}
	if err != nil || namespaces.VersionNamespace == nil || *namespaces.VersionNamespace != wantNamespace ||
		namespaces.VersionStorage != nil || namespaces.Storage != wantStorage || versions.Load() != 4 {
		t.Fatalf("optional namespace observation altered other evidence: %+v, lists %d, error %v", namespaces, versions.Load(), err)
	}
	raw, err = json.Marshal(namespaces)
	if err != nil || strings.Contains(string(raw), "synthetic-original-version") || strings.Contains(string(raw), deletedKey) || strings.Contains(string(raw), subject) {
		t.Fatal("namespace observation exposed identifiers")
	}
}
