//go:build integration

package media_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

func TestPostgresPrivateMediaErasureWorkerAgainstLocalMinIO(t *testing.T) {
	const dbEnv = "PRIVATE_MEDIA_ERASURE_MINIO_DATABASE_TEST_URL"
	dsn, endpoint := os.Getenv(dbEnv), os.Getenv("MEDIA_VERSION_PURGE_TEST_ENDPOINT")
	if dsn == "" || endpoint == "" {
		t.Skip("disposable PostgreSQL and loopback MinIO fixture were not set")
	}
	database, err := url.Parse(dsn)
	if err != nil || database.Hostname() != "127.0.0.1" ||
		!regexp.MustCompile(`^/p4u_media_owner_s3_[a-f0-9]{32}$`).MatchString(database.Path) || endpoint != "http://127.0.0.1:9000" {
		t.Fatal("owner purge fixture requires its own disposable database and loopback MinIO")
	}
	ctx, root := integrationfixture.Database(t, dbEnv)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	poolFor := func(role string) *pgxpool.Pool {
		t.Helper()
		cfg := root.Config()
		cfg.MaxConns, cfg.MinConns = 1, 0
		cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
			_, err := conn.Exec(ctx, "SET ROLE "+role)
			return err
		}
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		return pool
	}
	adminPool, mediaPool := poolFor("planext4u_admin_runtime"), poolFor("planext4u_media_runtime")
	repo, err := media.NewPostgresRepository(mediaPool)
	if err != nil {
		t.Fatal(err)
	}
	var now time.Time
	if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	tenant, subject := uuid.NewString(), uuid.NewString()
	makeAdmin := func() adminops.Principal {
		p := adminops.Principal{TenantID: tenant, Country: "IN", SubjectID: uuid.NewString(), Roles: []string{adminpolicy.SuperAdmin},
			AuthMethods: []string{"webauthn"}, AuthenticatedAt: now}
		exec(`INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at)
			VALUES($1,'IN',$2,$3,1,clock_timestamp())`, tenant, p.SubjectID, p.Roles)
		return p
	}
	requester, approver := makeAdmin(), makeAdmin()
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)
		VALUES($1,$2,'synthetic',$1,clock_timestamp())`, subject, tenant)
	exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)
		VALUES($1,$2,'SCHEDULED',$3,$4)`, uuid.NewString(), subject, now.Add(-2*time.Hour), now.Add(-time.Hour))

	const payload = "synthetic completed storage PUT"
	checksum := sha256.Sum256([]byte(payload))
	asset := media.Asset{ID: uuid.NewString(), TenantID: tenant, Country: "IN", OwnerID: subject,
		Purpose: media.PurposeIdentityDocument, ContentType: "image/png", SizeBytes: int64(len(payload)), SHA256: hex.EncodeToString(checksum[:]),
		State: media.StatePendingUpload, CreatedAt: now.Add(-48 * time.Hour), UploadExpiresAt: now.Add(-2 * time.Minute), Version: 1}
	asset.ObjectKey = "tenants/" + tenant + "/owners/" + subject + "/media/" + asset.ID
	if err := repo.Create(ctx, asset); err != nil {
		t.Fatal(err)
	}
	neighbor := asset.ObjectKey + "-neighbor"
	client, bucket := newOwnerPurgeScratchBucket(t, ctx, endpoint, asset.ObjectKey, neighbor)
	put := func(key, body string) string {
		t.Helper()
		put, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: strings.NewReader(body)})
		if err != nil || put == nil || aws.ToString(put.VersionId) == "" {
			t.Fatal("synthetic PUT did not produce a real storage version")
		}
		return *put.VersionId
	}
	dataVersion := put(asset.ObjectKey, payload)
	const neighborPayload = "synthetic neighboring object retained"
	neighborVersion := put(neighbor, neighborPayload)
	marker, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(asset.ObjectKey)})
	if err != nil || marker == nil || !aws.ToBool(marker.DeleteMarker) || aws.ToString(marker.VersionId) == "" {
		t.Fatal("synthetic provider marker missing")
	}
	adapter, err := media.NewS3Adapter(client, bucket, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := adapter.VersionPurgeReady(ctx); err != nil {
		t.Fatalf("scratch storage is not ready for an exact-version purge: %v", err)
	}
	before, err := adapter.InventoryObjectVersions(ctx, asset)
	if err != nil || before.State != media.VersionInventoryComplete || len(before.Entries) != 2 ||
		before.Entries[0].VersionID != dataVersion || before.Entries[0].LastModified.IsZero() || !before.Entries[1].DeleteMarker {
		t.Fatal("storage did not show the exact completed PUT and marker")
	}
	// The fixture uses a zero-day rule. Confirm its actual provider timestamp
	// precedes both clocks before attempting the approved purge.
	uploaded := before.Entries[0].LastModified
	deadline := time.Now().Add(5 * time.Second)
	for {
		var dbNow time.Time
		if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&dbNow); err != nil {
			t.Fatal(err)
		}
		if uploaded.Before(dbNow) && uploaded.Before(time.Now()) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("disposable MinIO and database fixture clocks are too far apart")
		}
		time.Sleep(25 * time.Millisecond)
	}

	clock := func() time.Time { return now }
	registry, _ := erasurepolicy.NewService(adminPool)
	live, _ := adminpolicy.NewService(adminPool, clock)
	registry.SetCountryErasureEnabled(false, true)
	live.SetErasureRegistryEnabled(true)
	live.SetCountryErasureEnabled(false, true)
	fallback, _ := adminops.NewPostgresDomainExecutor(adminPool, clock)
	owner, _ := adminops.NewErasureExecutor(registry, live, fallback, true, clock)
	router, _ := adminops.NewRoutingExecutor(fallback, map[adminops.Domain]adminops.Executor{adminops.DomainPolicy: owner})
	ops, _ := adminops.NewPostgresService(adminPool, clock, router)
	ops.SetAuthorizer(live)
	apply := func(action, target string, payload map[string]any) adminops.Change {
		t.Helper()
		change, err := ops.Submit(requester, adminops.Command{Domain: adminops.DomainPolicy, Action: action, TargetID: target,
			Reason: "Synthetic versioned owner erasure check", CorrelationID: "media-owner-" + uuid.NewString(), Payload: payload})
		if err != nil || change.Status != adminops.StatusPending {
			t.Fatalf("request %s: %v", action, err)
		}
		approved, err := ops.Approve(approver, change.ID, change.Revision)
		if err != nil || approved.Status != adminops.StatusExecuted {
			t.Fatalf("independent approval %s: %v", action, err)
		}
		return approved
	}
	evidence := uuid.NewString()
	apply(erasurepolicy.RegisterEvidence, evidence, map[string]any{"jurisdiction": "IN", "expected_revision": 0,
		"reference": uuid.NewString(), "sha256": strings.Repeat("a", 64)})
	days := 0
	apply(erasurepolicy.PublishPolicy, erasurepolicy.PolicyID, map[string]any{"jurisdiction": "IN", "expected_revision": 0,
		"evidence_id": evidence, "catalog_fingerprint": erasurepolicy.CatalogFingerprint(), "rules": []erasurepolicy.Rule{
			{FieldID: erasurepolicy.PrivateMediaField, Trigger: "EFFECTIVE_ACCOUNT_DELETION", Decision: "ERASE", RetentionDays: &days},
		}})
	change := apply(erasurepolicy.ErasePrivateMediaVersions, subject, map[string]any{"jurisdiction": "IN", "expected_revision": 1, "evidence_id": evidence})
	status := func(want string) {
		t.Helper()
		value, err := registry.PrivateMediaErasureStatus(ctx, erasurepolicy.Scope{TenantID: tenant, IssuingCountry: "IN"}, change.ID,
			func(ctx context.Context, tx pgx.Tx) error {
				return live.AuthorizeCountryErasureStatus(ctx, tx, requester)
			})
		if err != nil || value != want || strings.Contains(value, asset.ObjectKey) {
			t.Fatalf("scoped owner status wanted %s, got %q: %v", want, value, err)
		}
	}
	status("QUEUED")
	if _, err := repo.Get(ctx, tenant, subject, asset.ID); !errors.Is(err, media.ErrNotFound) {
		t.Fatal("queued owner asset was not fenced")
	}
	queued, err := adapter.InventoryObjectVersions(ctx, asset)
	if err != nil || len(queued.Entries) != 2 {
		t.Fatal("enqueue changed storage before the worker")
	}
	worker, err := media.NewPrivateMediaErasureWorker(repo, adapter, time.Second)
	if err != nil || worker.Ready(ctx) != nil {
		t.Fatalf("restricted media worker could not start: %v", err)
	}
	if claimed, err := worker.RunOnce(ctx); !claimed || err != nil {
		t.Fatalf("actual storage worker did not complete: claimed=%t err=%v", claimed, err)
	}
	status("VERIFIED")
	if claimed, err := worker.RunOnce(ctx); claimed || err != nil {
		t.Fatalf("verified job was claimed again: claimed=%t err=%v", claimed, err)
	}
	provider, err := client.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String(bucket), Prefix: aws.String(asset.ObjectKey)})
	if err != nil || provider == nil || aws.ToBool(provider.IsTruncated) || len(provider.DeleteMarkers) != 0 || len(provider.Versions) != 1 ||
		aws.ToString(provider.Versions[0].Key) != neighbor || aws.ToString(provider.Versions[0].VersionId) != neighborVersion {
		t.Fatal("real provider listing did not preserve only the neighboring version")
	}
	get, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(neighbor), VersionId: aws.String(neighborVersion)})
	if err != nil || get == nil {
		t.Fatal("neighbor version could not be read after purge")
	}
	body, err := io.ReadAll(io.LimitReader(get.Body, 1024))
	get.Body.Close()
	if err != nil || string(body) != neighborPayload {
		t.Fatal("neighbor data changed")
	}
	t.Log("independently approved durable queue transitioned QUEUED → VERIFIED; exact provider inventory empty, neighboring version and bytes preserved")
}

func newOwnerPurgeScratchBucket(t *testing.T, ctx context.Context, endpoint string, keys ...string) (*s3.Client, string) {
	t.Helper()
	credential := func(name string) string {
		raw, err := os.ReadFile(os.Getenv(name))
		if err != nil || strings.TrimSpace(string(raw)) == "" {
			t.Fatal("isolated MinIO credentials unavailable")
		}
		return strings.TrimSpace(string(raw))
	}
	client := s3.New(s3.Options{Region: "ap-south-1", BaseEndpoint: aws.String(endpoint), UsePathStyle: true, Retryer: aws.NopRetryer{},
		Credentials: credentials.NewStaticCredentialsProvider(credential("MEDIA_VERSION_PURGE_TEST_ACCESS_KEY_FILE"), credential("MEDIA_VERSION_PURGE_TEST_SECRET_KEY_FILE"), "")})
	bucket := "p4u-owner-purge-" + uuid.NewString()
	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		t.Fatal("could not create fresh scratch bucket")
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, key := range keys {
			page, err := client.ListObjectVersions(cleanup, &s3.ListObjectVersionsInput{Bucket: aws.String(bucket), Prefix: aws.String(key)})
			if err != nil || page == nil || aws.ToBool(page.IsTruncated) {
				t.Error("could not enumerate own scratch versions for cleanup")
				continue
			}
			remove := func(k, v *string) {
				if aws.ToString(k) == key && aws.ToString(v) != "" {
					if _, err := client.DeleteObject(cleanup, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: k, VersionId: v}); err != nil {
						t.Error("could not remove own scratch version")
					}
				}
			}
			for _, version := range page.Versions {
				remove(version.Key, version.VersionId)
			}
			for _, marker := range page.DeleteMarkers {
				remove(marker.Key, marker.VersionId)
			}
		}
		if _, err := client.DeleteBucket(cleanup, &s3.DeleteBucketInput{Bucket: aws.String(bucket)}); err != nil {
			t.Error("could not remove fresh scratch bucket")
			return
		}
		t.Log("unique MinIO scratch bucket and all its fixture versions removed")
	})
	if _, err := client.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String(bucket),
		VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled}}); err != nil {
		t.Fatal("could not enable versioning in fresh scratch bucket")
	}
	return client, bucket
}
