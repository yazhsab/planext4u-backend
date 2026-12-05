//go:build integration

package media_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

func (f *expiredErasureFixture) readyDocument(subject, country string, readyAt time.Time) media.Asset {
	f.t.Helper()
	asset := f.transition(f.asset(subject, country), media.StatePendingScan)
	asset.State, asset.Version, asset.ReadyAt = media.StateReady, asset.Version+1, &readyAt
	// Model the original scan at its historical time without changing an already-ready row.
	f.exec(`UPDATE media.assets SET status='READY',lifecycle_state='READY',version=$2,ready_at=$3,updated_at=$3 WHERE id=$1`,
		asset.ID, asset.Version, readyAt)
	f.exec(`UPDATE media.upload_sessions SET completed_at=$2 WHERE asset_id=$1`, asset.ID, readyAt)
	return asset
}

func (f *expiredErasureFixture) enableReadyDocumentErasure() {
	f.registry.SetReadyIdentityDocumentErasureEnabled(true)
	f.live.SetReadyIdentityDocumentErasureEnabled(true)
}

func TestPostgresReadyIdentityDocumentErasurePreservesReferencesAndFencesLegacyWorker(t *testing.T) {
	f := newExpiredErasureFixture(t, "PRIVATE_MEDIA_READY_IDENTITY_ERASURE_DATABASE_TEST_URL")
	readyAt := f.now.Add(-69 * time.Hour).Truncate(time.Microsecond)
	legacyOwner := uuid.NewString()
	f.seedSubject(legacyOwner)
	f.policy(0, 0)
	legacyPending := f.asset(legacyOwner, "IN")
	legacyReady := f.readyDocument(legacyOwner, "IN", readyAt)
	legacyProposal := f.propose(erasurepolicy.ErasePrivateMediaVersions, legacyOwner, f.erasePayload(1))
	f.enableReadyDocumentErasure()
	if err := f.registry.Ready(f.ctx); err != nil {
		t.Fatal(err)
	}
	if approved, err := f.ops.Approve(f.approver, legacyProposal.ID, legacyProposal.Revision); err != nil || approved.Status != adminops.StatusExecuted {
		t.Fatalf("legacy approval after enabling ready-only actions: %v", err)
	}
	if _, err := f.repo.Get(f.ctx, f.tenant, legacyOwner, legacyPending.ID); !errors.Is(err, media.ErrNotFound) {
		t.Fatal("legacy approval did not tombstone its original pending upload")
	}
	if _, err := f.repo.Get(f.ctx, f.tenant, legacyOwner, legacyReady.ID); err != nil {
		t.Fatal("enabling the new action widened the previously reviewed request")
	}
	legacySetupWorker, err := media.NewPrivateMediaErasureWorker(f.repo, privateMediaPurgeFixture(func(_ context.Context, got media.Asset, _ time.Time) error {
		if got.ID != legacyPending.ID {
			t.Fatal("legacy approval widened beyond the pending upload")
		}
		return nil
	}), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if did, err := legacySetupWorker.RunOnce(f.ctx); !did || err != nil {
		t.Fatalf("legacy queue did not drain: %t, %v", did, err)
	}
	f.policy(1, 1)
	recentOwner := uuid.NewString()
	f.seedSubject(recentOwner)
	recent := f.readyDocument(recentOwner, "IN", f.now)
	tooNew := f.propose(erasurepolicy.EraseReadyIdentityDocuments, recentOwner, f.erasePayload(2))
	if _, err := f.ops.Approve(f.approver, tooNew.ID, tooNew.Revision); !errors.Is(err, adminops.ErrErasureExecutionBlocked) {
		t.Fatalf("ready document before retention cutoff was not preserved: %v", err)
	}
	if _, err := f.repo.QueueDeletion(f.ctx, f.tenant, recent.OwnerID, recent.ID); !errors.Is(err, media.ErrRetained) {
		t.Fatalf("ordinary deletion bypassed retention: %v", err)
	}
	eligible := f.readyDocument(f.subject, "IN", readyAt)
	f.assertReadyDocumentLegacyWritesDenied(eligible)

	otherOwner := uuid.NewString()
	f.seedSubject(otherOwner)
	retained := f.readyDocument(f.subject, "IN", readyAt)
	foreign := f.readyDocument(otherOwner, "IN", readyAt)
	foreignCountry := f.readyDocument(f.subject, "NG", readyAt)
	application := uuid.NewString()
	f.exec(`INSERT INTO supply.vendor_applications(id,tenant_id,country,vendor_identity_id,revision,status,business_name,business_type,contact_name,created_at,updated_at)
		VALUES($1,$2,'IN',$3,1,'DRAFT','Synthetic vendor','RETAIL','Synthetic contact',clock_timestamp(),clock_timestamp())`, application, f.tenant, f.subject)
	f.exec(`INSERT INTO supply.vendor_documents(id,application_id,kind,private_asset_id,ocr_status,created_at)
		VALUES($1,$2,'PAN',$3,'REVIEW_REQUIRED',clock_timestamp())`, uuid.NewString(), application, retained.ID)

	legacy, err := media.NewPrivateMediaErasureWorker(f.repo, privateMediaPurgeFixture(func(context.Context, media.Asset, time.Time) error {
		t.Error("legacy worker reached a ready-document tombstone")
		return media.ErrDependency
	}), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	providerCalls := 0
	worker, err := media.NewReadyIdentityDocumentErasureWorker(f.repo, privateMediaPurgeFixture(func(_ context.Context, asset media.Asset, cutoff time.Time) error {
		providerCalls++
		if asset.ID != eligible.ID || asset.ObjectKey != eligible.ObjectKey || asset.Version != 4 || asset.State != media.StateDeleted ||
			asset.ReadyAt == nil || !asset.ReadyAt.Equal(readyAt) || cutoff.Before(readyAt) || cutoff.After(time.Now().Add(-23*time.Hour)) {
			t.Fatal("unexpected ready-document provider authority")
		}
		return nil
	}), time.Second)
	if err != nil || worker.Ready(f.ctx) != nil {
		t.Fatalf("versioned worker not available: %v", err)
	}

	// A source writer that holds the shared fence prevents freezing the key.
	writer, err := f.root.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback(f.ctx)
	if _, err = writer.Exec(f.ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended('media-private-identity-reference:'||$1,0))`, eligible.ID); err != nil {
		t.Fatal(err)
	}
	contended := f.propose(erasurepolicy.EraseReadyIdentityDocuments, f.subject, f.erasePayload(2))
	if _, err = f.ops.Approve(f.approver, contended.ID, contended.Revision); !errors.Is(err, adminops.ErrErasureExecutionBlocked) {
		t.Fatalf("pending source writer did not fence approval: %v", err)
	}
	if err = writer.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}

	approval := f.apply(erasurepolicy.EraseReadyIdentityDocuments, f.subject, f.erasePayload(2))
	f.status(approval.ID, "QUEUED")
	if did, err := legacy.RunOnce(f.ctx); did || err != nil {
		t.Fatalf("legacy worker claimed ready document: %t, %v", did, err)
	}
	if _, err := f.repo.Get(f.ctx, f.tenant, f.subject, eligible.ID); !errors.Is(err, media.ErrNotFound) {
		t.Fatal("approved original remained visible")
	}
	for _, asset := range []media.Asset{retained, foreign, foreignCountry} {
		got, err := f.repo.Get(f.ctx, asset.TenantID, asset.OwnerID, asset.ID)
		if err != nil || got.State != media.StateReady || got.Version != asset.Version {
			t.Fatalf("a retained or foreign original changed: %v", err)
		}
	}
	f.policy(2, 1)
	wrongReapproval := f.propose(erasurepolicy.ErasePrivateMediaVersions, f.subject, f.erasePayload(3))
	if _, err := f.ops.Approve(f.approver, wrongReapproval.ID, wrongReapproval.Revision); !errors.Is(err, adminops.ErrErasureExecutionBlocked) {
		t.Fatalf("legacy approval could reauthorize a ready-only round: %v", err)
	}
	reapproval := f.apply(erasurepolicy.EraseReadyIdentityDocuments, f.subject, f.erasePayload(3))
	if did, err := worker.RunOnce(f.ctx); !did || err != nil || providerCalls != 1 {
		t.Fatalf("versioned worker did not verify the approved original: %t, %v, %d", did, err, providerCalls)
	}
	f.status(approval.ID, "VERIFIED")
	f.status(reapproval.ID, "VERIFIED")
	if err = f.mediaMigration(f.ctx, 11, false); err == nil || !strings.Contains(err.Error(), "cannot discard ready identity document erasure authority") {
		t.Fatalf("rollback would discard ready-document authority: %v", err)
	}
}

func TestPostgresReadyIdentityDocumentErasureAgainstIsolatedMinIO(t *testing.T) {
	const databaseEnv = "PRIVATE_MEDIA_READY_IDENTITY_ERASURE_MINIO_DATABASE_TEST_URL"
	dsn, endpoint := os.Getenv(databaseEnv), os.Getenv("MEDIA_VERSION_PURGE_TEST_ENDPOINT")
	if dsn == "" || endpoint == "" {
		t.Skip("requires a disposable PostgreSQL database and isolated loopback MinIO")
	}
	database, dbErr := url.Parse(dsn)
	storage, storageErr := url.Parse(endpoint)
	if dbErr != nil || storageErr != nil || database.Hostname() != "127.0.0.1" ||
		!regexp.MustCompile(`^/p4u_media_ready_s3_[a-f0-9]{32}$`).MatchString(database.Path) ||
		storage.Scheme != "http" || storage.Hostname() != "127.0.0.1" || storage.Port() == "" || storage.Port() == "9000" ||
		storage.User != nil || storage.Path != "" || storage.RawQuery != "" || storage.Fragment != "" {
		t.Fatal("ready-document purge requires scratch PostgreSQL and a distinct loopback MinIO listener")
	}
	f := newExpiredErasureFixture(t, databaseEnv)
	f.enableReadyDocumentErasure()
	asset := f.readyDocument(f.subject, "IN", f.now.Add(-69*time.Hour).Truncate(time.Microsecond))
	neighbor := asset.ObjectKey + "-neighbor"
	client, bucket := newOwnerPurgeScratchBucket(t, f.ctx, endpoint, asset.ObjectKey, neighbor)
	adapter, err := media.NewS3Adapter(client, bucket, time.Now)
	if err != nil || adapter.VersionPurgeReady(f.ctx) != nil {
		t.Fatalf("isolated versioned storage unavailable: %v", err)
	}
	for i, key := range []string{asset.ObjectKey, asset.ObjectKey, neighbor} {
		out, err := client.PutObject(f.ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: strings.NewReader("synthetic version " + string(rune('a'+i)))})
		if err != nil || out == nil || aws.ToString(out.VersionId) == "" {
			t.Fatal("scratch upload did not produce a version")
		}
	}
	if out, err := client.DeleteObject(f.ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(asset.ObjectKey)}); err != nil || out == nil || !aws.ToBool(out.DeleteMarker) {
		t.Fatal("scratch delete marker was not created")
	}
	service, err := media.NewService(f.repo, adapter, adapter, expiredFixtureScanner{t: t}, time.Minute, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := media.NewHandler(service)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodDelete, "/v1/media/"+asset.ID, nil)
	request.Header.Set("X-Planext4u-Tenant", asset.TenantID)
	request.Header.Set("X-Planext4u-Country", asset.Country)
	request.Header.Set("X-Planext4u-Subject", asset.OwnerID)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"code":"MEDIA_RETENTION_REQUIRED"`) {
		t.Fatalf("ordinary owner delete did not return the retention conflict: HTTP %d", response.Code)
	}
	stored, err := f.repo.Get(f.ctx, asset.TenantID, asset.OwnerID, asset.ID)
	if err != nil || stored.State != media.StateReady || stored.Version != asset.Version {
		t.Fatalf("ordinary owner delete changed the retained row: %v", err)
	}
	initial, err := adapter.InventoryObjectVersions(f.ctx, asset)
	if err != nil || initial.State != media.VersionInventoryComplete || len(initial.Entries) != 3 {
		t.Fatal("ordinary owner delete changed scratch provider versions")
	}
	f.policy(0, 1)
	approval := f.apply(erasurepolicy.EraseReadyIdentityDocuments, f.subject, f.erasePayload(1))
	worker, err := media.NewReadyIdentityDocumentErasureWorker(f.repo, adapter, time.Second)
	if err != nil || worker.Ready(f.ctx) != nil {
		t.Fatalf("versioned worker unavailable: %v", err)
	}
	if did, err := worker.RunOnce(f.ctx); !did || err != nil {
		t.Fatalf("provider cutoff was not evaluated: %t, %v", did, err)
	}
	f.status(approval.ID, "BLOCKED")
	retained, err := adapter.InventoryObjectVersions(f.ctx, asset)
	if err != nil || retained.State != media.VersionInventoryComplete || len(retained.Entries) != 3 {
		t.Fatal("retention-denied job changed scratch provider versions")
	}
	f.policy(1, 0)
	reapproval := f.apply(erasurepolicy.EraseReadyIdentityDocuments, f.subject, f.erasePayload(2))
	if did, err := worker.RunOnce(f.ctx); !did || err != nil {
		t.Fatalf("independently reapproved purge failed: %t, %v", did, err)
	}
	f.status(reapproval.ID, "VERIFIED")
	listing, err := client.ListObjectVersions(f.ctx, &s3.ListObjectVersionsInput{Bucket: aws.String(bucket), Prefix: aws.String(asset.ObjectKey)})
	if err != nil || listing == nil || aws.ToBool(listing.IsTruncated) || len(listing.DeleteMarkers) != 0 ||
		len(listing.Versions) != 1 || aws.ToString(listing.Versions[0].Key) != neighbor {
		t.Fatal("exact ready-document purge did not preserve its neighboring object")
	}
}

func (f *expiredErasureFixture) assertReadyDocumentLegacyWritesDenied(asset media.Asset) {
	f.t.Helper()
	for _, query := range []string{
		`UPDATE media.assets SET status='DELETED',lifecycle_state='DELETED',version=version+1 WHERE id=$1`,
		`UPDATE media.assets SET ready_at=NULL WHERE id=$1`,
		`INSERT INTO media.processing_jobs(asset_id,tenant_id,country,owner_id,next_attempt_at,created_at)
		    SELECT id,tenant_id,country,owner_id,now(),now() FROM media.assets WHERE id=$1`,
	} {
		tx, err := f.root.Begin(f.ctx)
		if err != nil {
			f.t.Fatal(err)
		}
		if _, err = tx.Exec(f.ctx, "SET LOCAL ROLE planext4u_media_runtime"); err != nil {
			_ = tx.Rollback(f.ctx)
			f.t.Fatal(err)
		}
		_, err = tx.Exec(f.ctx, query, asset.ID)
		_ = tx.Rollback(f.ctx)
		var failure *pgconn.PgError
		if !errors.As(err, &failure) || failure.Code != "P4M01" {
			f.t.Fatalf("legacy write bypassed the ready-document fence: %v", err)
		}
	}
}
