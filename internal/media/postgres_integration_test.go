//go:build integration

package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

func TestPostgresMediaLifecycleIsDurableTenantScopedAndVersioned(t *testing.T) {
	databaseURL := os.Getenv("MEDIA_DATABASE_TEST_URL")
	if databaseURL == "" {
		t.Skip("MEDIA_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, `DROP SCHEMA IF EXISTS media CASCADE`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupContext, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_, _ = pool.Exec(cleanupContext, `DROP SCHEMA IF EXISTS media CASCADE`)
	})
	for _, path := range []string{
		"../../migrations/platform/000001_service_roles.up.sql",
		"../../migrations/media/000001_media.up.sql",
		"../../migrations/media/000002_media_lifecycle.up.sql",
		"../../migrations/media/000003_browser_presentations.up.sql",
		"../../migrations/media/000004_private_upload_purposes.up.sql",
		"../../migrations/media/000005_service_completion_evidence.up.sql",
		"../../migrations/media/000006_private_home_images.up.sql",
		"../../migrations/media/000007_sealed_visual_processing.up.sql",
	} {
		migration, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if _, applyErr := pool.Exec(ctx, string(migration)); applyErr != nil {
			t.Fatalf("apply %s: %v", path, applyErr)
		}
	}
	repository, err := NewPostgresRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 31, 13, 0, 0, 123456000, time.UTC)
	objects := &postgresTestObjects{metadata: map[string]ObjectMetadata{}, payloads: map[string][]byte{}, deleted: map[string]bool{}}
	service, err := NewService(repository, postgresTestSigner{}, objects, postgresTestScanner{}, 10*time.Minute, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	tenantID := "d1f47ba2-1ad1-46bf-aa23-2969a9ea656f"
	grant, err := service.Presign(ctx, tenantID, "IN", "owner-postgres", validRequest())
	if err != nil || grant.Asset.Version != 1 {
		t.Fatalf("grant=%#v err=%v", grant, err)
	}
	stored, err := repository.Get(ctx, tenantID, "owner-postgres", grant.Asset.ID)
	if err != nil || stored.Country != "IN" || stored.Purpose != PurposeCatalogImage || stored.State != StatePendingUpload {
		t.Fatalf("stored=%#v err=%v", stored, err)
	}
	// Browser presentation columns arrive with migration 000003; the schema is
	// only ready when they are applied, so assert they persist and round-trip.
	if stored.AltText != "Fresh milk bottle" || stored.Width != 1200 || stored.Height != 1200 {
		t.Fatalf("stored presentation alt=%q width=%d height=%d", stored.AltText, stored.Width, stored.Height)
	}
	var storedAltText string
	var storedWidth, storedHeight int
	if err := pool.QueryRow(ctx, `
		SELECT alt_text, presentation_width, presentation_height
		FROM media.assets
		WHERE tenant_id = $1 AND id = $2`, tenantID, grant.Asset.ID).Scan(&storedAltText, &storedWidth, &storedHeight); err != nil {
		t.Fatal(err)
	}
	if storedAltText != "Fresh milk bottle" || storedWidth != 1200 || storedHeight != 1200 {
		t.Fatalf("presentation columns alt=%q width=%d height=%d", storedAltText, storedWidth, storedHeight)
	}
	if _, err := repository.Get(ctx, "23bf7434-3643-49df-9928-c9169011f69d", "owner-postgres", grant.Asset.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant read error=%v", err)
	}
	objects.metadata[grant.Asset.ObjectKey] = ObjectMetadata{
		ContentType: grant.Asset.ContentType, SizeBytes: grant.Asset.SizeBytes, SHA256: grant.Asset.SHA256,
	}
	ready, err := service.Complete(ctx, tenantID, "owner-postgres", grant.Asset.ID)
	if err != nil || ready.State != StateReady || ready.Version != 3 || ready.ReadyAt == nil {
		t.Fatalf("ready=%#v err=%v", ready, err)
	}
	if err := service.Delete(ctx, tenantID, "owner-postgres", ready.ID); err != nil {
		t.Fatal(err)
	}
	// Deletion commits its tombstone and cleanup intent before touching storage.
	// This fixture's upload grant is in the past relative to the real queue
	// clock, so a restarted worker can finish current-object cleanup now.
	now = now.Add(11 * time.Minute)
	if count, err := service.ProcessVisualJobs(ctx, 1); err != nil || count != 1 {
		t.Fatalf("durable catalog deletion cleanup: count=%d err=%v", count, err)
	}
	var cleanupCompleted *time.Time
	if err := pool.QueryRow(ctx, `SELECT completed_at FROM media.processing_jobs WHERE asset_id=$1`, ready.ID).Scan(&cleanupCompleted); err != nil || cleanupCompleted == nil {
		t.Fatalf("cleanup acknowledgement missing: %v %v", cleanupCompleted, err)
	}
	stale := ready
	stale.State, stale.Version = StateDeleted, ready.Version+1
	if err := repository.Update(ctx, stale, ready.Version); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale update error=%v", err)
	}
	if _, err := repository.Get(ctx, tenantID, "owner-postgres", ready.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted asset read error=%v", err)
	}
	var legacyStatus, lifecycle string
	var version int64
	var completedAt *time.Time
	if err := pool.QueryRow(ctx, `
		SELECT asset.status, asset.lifecycle_state, asset.version, session.completed_at
		FROM media.assets AS asset
		JOIN media.upload_sessions AS session ON session.asset_id = asset.id
		WHERE asset.id = $1`, ready.ID).Scan(&legacyStatus, &lifecycle, &version, &completedAt); err != nil {
		t.Fatal(err)
	}
	if legacyStatus != "DELETED" || lifecycle != string(StateDeleted) || version != 4 || completedAt == nil {
		t.Fatalf("legacy=%s lifecycle=%s version=%d completed=%v", legacyStatus, lifecycle, version, completedAt)
	}
	proofPayload := bytes.Repeat([]byte{0xa1}, 4096)
	proofDigest := sha256.Sum256(proofPayload)
	proofRequest := PresignRequest{Purpose: PurposeDeliveryPhoto, ResourceID: "delivery-task-001", ContentType: "image/jpeg", SizeBytes: int64(len(proofPayload)), SHA256: hex.EncodeToString(proofDigest[:])}
	proof, err := service.Presign(ctx, tenantID, "IN", "owner-postgres", proofRequest)
	if err != nil {
		t.Fatal(err)
	}
	objects.put(proof.Asset.ObjectKey, "image/jpeg", proofPayload)
	processedPayload := bytes.Repeat([]byte{0xb1}, 2048)
	processedDigest := sha256.Sum256(processedPayload)
	service.processor = processFunc(func(_ context.Context, key string, purpose Purpose) error {
		if purpose != PurposeDeliveryPhoto || key != proof.Asset.ObjectKey+"/"+PrivateProcessingVersion+"/"+proofRequest.SHA256 {
			t.Fatalf("external processor received mutable or unbound source: %q %s", key, purpose)
		}
		objects.put(key, "image/jpeg", processedPayload)
		return nil
	})
	queued, err := service.Complete(ctx, tenantID, "owner-postgres", proof.Asset.ID)
	if err != nil || queued.State != StatePendingScan || queued.ProcessedAt != nil {
		t.Fatalf("proof did not durably queue: %+v err=%v", queued, err)
	}
	if count, err := service.ProcessVisualJobs(ctx, 1); err != nil || count != 1 {
		t.Fatalf("proof worker: count=%d err=%v", count, err)
	}
	persisted, err := repository.Get(ctx, tenantID, "owner-postgres", proof.Asset.ID)
	if err != nil || persisted.State != StateReady || !sealedPrivateAsset(persisted) || persisted.SizeBytes != 2048 || persisted.SHA256 != hex.EncodeToString(processedDigest[:]) || persisted.ResourceID != "delivery-task-001" || !objects.deleted[proof.Asset.ObjectKey] {
		t.Fatalf("persisted sealed proof=%+v err=%v", persisted, err)
	}

	var homeImage bytes.Buffer
	if err = png.Encode(&homeImage, image.NewNRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		t.Fatal(err)
	}
	homeDigest := sha256.Sum256(homeImage.Bytes())
	homeGrant, err := service.Presign(ctx, tenantID, "IN", "owner-postgres", PresignRequest{Purpose: PurposeHomeListing, ContentType: "image/png", SizeBytes: int64(homeImage.Len()), SHA256: hex.EncodeToString(homeDigest[:])})
	if err != nil {
		t.Fatal(err)
	}
	objects.put(homeGrant.Asset.ObjectKey, "image/png", homeImage.Bytes())
	visualProcessor, err := NewVisualProcessor(objects, "", "")
	if err != nil || service.SetVisualProcessor(visualProcessor) != nil {
		t.Fatalf("configure actual image codec: %v", err)
	}
	homeQueued, err := service.Complete(ctx, tenantID, "owner-postgres", homeGrant.Asset.ID)
	if err != nil || homeQueued.State != StatePendingScan || homeQueued.ProcessedAt != nil {
		t.Fatalf("listing did not durably queue: %+v %v", homeQueued, err)
	}
	if count, err := service.ProcessVisualJobs(ctx, 1); err != nil || count != 1 {
		t.Fatalf("listing worker: count=%d err=%v", count, err)
	}
	homeStored, err := repository.Get(ctx, tenantID, "owner-postgres", homeGrant.Asset.ID)
	if err != nil || homeStored.State != StateReady || !sealedVisualAsset(homeStored) || homeStored.Width != 2 || homeStored.Height != 3 || !objects.deleted[homeGrant.Asset.ObjectKey] {
		t.Fatalf("actual sealed image durability: %+v %v", homeStored, err)
	}

}

type postgresTestSigner struct{}

func (postgresTestSigner) Present(_ context.Context, key, _ string, expiresAt time.Time) (string, error) {
	return "https://media.example.test/" + key + "?expires=" + strconv.FormatInt(expiresAt.Unix(), 10), nil
}

func (postgresTestSigner) PresignPut(_ context.Context, key string, metadata ObjectMetadata, _ time.Time) (string, map[string]string, error) {
	return "https://uploads.example.test/" + key, map[string]string{
		"content-type": metadata.ContentType, "x-amz-checksum-sha256": metadata.SHA256,
	}, nil
}

type postgresTestObjects struct {
	metadata map[string]ObjectMetadata
	payloads map[string][]byte
	deleted  map[string]bool
}

func (objects *postgresTestObjects) Inspect(_ context.Context, key string) (ObjectMetadata, error) {
	value, exists := objects.metadata[key]
	if !exists {
		return ObjectMetadata{}, errors.New("object not found")
	}
	return value, nil
}

func (objects *postgresTestObjects) Delete(_ context.Context, key string) error {
	objects.deleted[key] = true
	delete(objects.metadata, key)
	delete(objects.payloads, key)
	return nil
}

func (objects *postgresTestObjects) put(key, contentType string, payload []byte) {
	digest := sha256.Sum256(payload)
	objects.metadata[key] = ObjectMetadata{ContentType: contentType, SizeBytes: int64(len(payload)), SHA256: hex.EncodeToString(digest[:])}
	objects.payloads[key] = append([]byte(nil), payload...)
}

func (objects *postgresTestObjects) ReadForProcessing(ctx context.Context, key string, max int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	payload, exists := objects.payloads[key]
	if !exists {
		return nil, ErrNotFound
	}
	if int64(len(payload)) > max {
		return nil, ErrInvalidRequest
	}
	return append([]byte(nil), payload...), nil
}

func (objects *postgresTestObjects) ReplaceProcessed(_ context.Context, key, contentType string, payload []byte) error {
	if existing, exists := objects.payloads[key]; exists {
		if !bytes.Equal(existing, payload) || objects.metadata[key].ContentType != contentType {
			return ErrConflict
		}
		return nil
	}
	objects.put(key, contentType, payload)
	return nil
}

func (objects *postgresTestObjects) DeleteAssetObjects(ctx context.Context, tenantID, ownerID, assetID string) error {
	root := objectKey(tenantID, ownerID, assetID)
	for key := range objects.metadata {
		if key == root || strings.HasPrefix(key, root+"/") {
			if err := objects.Delete(ctx, key); err != nil {
				return err
			}
		}
	}
	return nil
}

type postgresTestScanner struct{}

func (postgresTestScanner) Scan(context.Context, string) (ScanResult, error) {
	return ScanResult{Clean: true}, nil
}

// Narrow the repository to the actual predecessor's interfaces during the
// Media20 rehearsal; the bound storage functions do not exist at that point.
type deliveryPhotoPredecessorRepository struct {
	legacy *PostgresRepository
	Repository
	ProcessingQueue
	ProcessingDeletionQueue
}

// Frozen pre-restore claimant only for constructing the actual Media19 fixture.
// The production claimant intentionally requires the current restore schema.
func (repository deliveryPhotoPredecessorRepository) ClaimProcessing(ctx context.Context) (ProcessingJob, bool, error) {
	if ctx == nil {
		return ProcessingJob{}, false, ErrInvalidRequest
	}
	now, token := time.Now().UTC(), uuid.NewString()
	var job ProcessingJob
	err := repository.legacy.pool.QueryRow(ctx, `WITH due AS (
		SELECT j.asset_id FROM media.processing_jobs j
		WHERE j.completed_at IS NULL AND j.next_attempt_at<=$1 AND (j.lease_until IS NULL OR j.lease_until<=$1)
		AND NOT EXISTS (SELECT 1 FROM media.assets a WHERE a.id=j.asset_id
		                AND a.purpose IN ('DELIVERY_SIGNATURE','DELIVERY_PHOTO','IDENTITY_DOCUMENT')
		                AND (a.status='READY' OR a.lifecycle_state='READY' OR a.ready_at IS NOT NULL
					OR (a.purpose='DELIVERY_PHOTO' AND (a.processed_at IS NOT NULL OR a.private_processing_version IS NOT NULL))))
		ORDER BY j.next_attempt_at,j.created_at,j.asset_id LIMIT 1 FOR UPDATE SKIP LOCKED
	)
	UPDATE media.processing_jobs j SET attempts=attempts+1,lease_token=$2,lease_until=$3
	FROM due WHERE j.asset_id=due.asset_id RETURNING j.asset_id::text,j.tenant_id::text,j.country,j.owner_id,j.attempts`, now, token, now.Add(2*time.Minute)).Scan(&job.AssetID, &job.TenantID, &job.Country, &job.OwnerID, &job.Attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return ProcessingJob{}, false, nil
	}
	job.Token = token
	return job, err == nil, err
}

func TestPostgresRetainsReadyDeliveryPhotoAndPreservesUnusedUploadCleanup(t *testing.T) {
	const dsnKey = "PRIVATE_MEDIA_READY_DELIVERY_PHOTO_DATABASE_TEST_URL"
	raw := os.Getenv(dsnKey)
	if raw == "" {
		t.Skip(dsnKey + " is not set")
	}
	target, err := url.Parse(raw)
	if err != nil || target.Hostname() != "127.0.0.1" || !strings.HasPrefix(target.Path, "/p4u_authority_") {
		t.Fatal("ready delivery photo validation requires a disposable loopback authority database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	root, err := pgxpool.New(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	conn, err := root.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	all, err := migrations.Discover(migrationRoot)
	if err != nil {
		t.Fatal(err)
	}
	var prior, photoFence, followOns []migrations.Migration
	for _, migration := range all {
		if migration.Service == "media" && migration.Version == 20 {
			photoFence = append(photoFence, migration)
		} else if migration.Service == "media" && migration.Version > 20 {
			// Exercise migration20 against its actual predecessor. Later Media
			// migrations consume this guard and must be installed afterwards.
			followOns = append(followOns, migration)
		} else {
			prior = append(prior, migration)
		}
	}
	if len(photoFence) != 1 {
		t.Fatal("missing exact delivery photo fence")
	}
	runner, err := migrations.NewRunner(conn.Conn())
	if err != nil {
		t.Fatal(err)
	}
	if err = runner.Up(ctx, prior, "all"); err != nil {
		t.Fatal(err)
	}
	runtime := func(role string) *pgxpool.Pool {
		t.Helper()
		config := root.Config()
		config.MaxConns = 1
		config.AfterConnect = func(ctx context.Context, connection *pgx.Conn) error {
			_, err := connection.Exec(ctx, "SET ROLE "+pgx.Identifier{role}.Sanitize())
			return err
		}
		result, err := pgxpool.NewWithConfig(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(result.Close)
		return result
	}
	exec := func(pool *pgxpool.Pool, statement string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	assertFence := func(err error) {
		t.Helper()
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "P4M01" {
			t.Fatalf("expected Media retention fence, got %v", err)
		}
	}
	mediaRuntime := runtime("planext4u_media_runtime")
	fulfillmentRuntime := runtime("planext4u_fulfillment_runtime")
	repo, err := NewPostgresRepository(mediaRuntime)
	if err != nil {
		t.Fatal(err)
	}
	objects := &postgresTestObjects{metadata: map[string]ObjectMetadata{}, payloads: map[string][]byte{}, deleted: map[string]bool{}}
	source, blurred := bytes.Repeat([]byte{0xa1}, 1024), bytes.Repeat([]byte{0xb1}, 512)
	sourceDigest, blurredDigest := sha256.Sum256(source), sha256.Sum256(blurred)
	processor := processFunc(func(_ context.Context, key string, purpose Purpose) error {
		if purpose != PurposeDeliveryPhoto || !strings.HasSuffix(key, "/"+PrivateProcessingVersion+"/"+hex.EncodeToString(sourceDigest[:])) {
			t.Fatal("processing did not use the source-bound derivative")
		}
		objects.put(key, "image/jpeg", blurred)
		return nil
	})
	predecessor := deliveryPhotoPredecessorRepository{legacy: repo, Repository: repo, ProcessingQueue: repo, ProcessingDeletionQueue: repo}
	service, err := NewService(predecessor, postgresTestSigner{}, objects, postgresTestScanner{}, time.Minute, time.Now, processor)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(service)
	if err != nil {
		t.Fatal(err)
	}
	tenant, rider, task := uuid.NewString(), uuid.NewString(), uuid.NewString()
	upload := func(task string) Asset {
		t.Helper()
		grant, err := service.Presign(ctx, tenant, "IN", rider, PresignRequest{
			Purpose: PurposeDeliveryPhoto, ResourceID: task, ContentType: "image/jpeg",
			SizeBytes: int64(len(source)), SHA256: hex.EncodeToString(sourceDigest[:]),
		})
		if err != nil {
			t.Fatal(err)
		}
		objects.put(grant.Asset.ObjectKey, "image/jpeg", source)
		return grant.Asset
	}
	process := func(raw Asset) Asset {
		t.Helper()
		pending, err := service.Complete(ctx, tenant, rider, raw.ID)
		if err != nil || pending.State != StatePendingScan {
			t.Fatalf("photo did not enter normal processing: %v", err)
		}
		if count, err := service.ProcessVisualJobs(ctx, 1); err != nil || count != 1 {
			t.Fatalf("normal photo processing count=%d: %v", count, err)
		}
		asset, err := repo.Get(ctx, tenant, rider, raw.ID)
		if err != nil || asset.State != StateReady || !sealedPrivateAsset(asset) ||
			asset.SHA256 != hex.EncodeToString(blurredDigest[:]) || !objects.deleted[raw.ObjectKey] || objects.deleted[asset.ObjectKey] {
			t.Fatalf("photo did not retain its sealed derivative: %v", err)
		}
		var acknowledged bool
		if err = root.QueryRow(ctx, `SELECT completed_at IS NOT NULL AND lease_token IS NULL
			FROM media.processing_jobs WHERE asset_id=$1`, asset.ID).Scan(&acknowledged); err != nil || !acknowledged {
			t.Fatalf("normal processing did not acknowledge its lease: %v", err)
		}
		return asset
	}
	ready := process(upload(task))
	historical := process(upload(uuid.NewString()))
	exec(mediaRuntime, `UPDATE media.assets SET status='DELETED',lifecycle_state='DELETED',ready_at=NULL,version=version+1 WHERE id=$1`, historical.ID)

	order, event := uuid.NewString(), uuid.NewString()
	delivered := time.Now().UTC().Truncate(time.Microsecond)
	exec(fulfillmentRuntime, `INSERT INTO fulfillment.delivery_tasks(id,tenant_id,country,order_id,order_type,
		region_id,territory_id,zone_id,revision,status,assigned_rider_identity_id,pickup,dropoff,distance_meters,earning_minor,
		currency,accepted_at,picked_up_at,delivered_at,pod_blurred_asset_id,delivery_otp_digest,updated_at)
		VALUES($1,$2,'IN',$3,'PRODUCT','region','territory','600001',4,'DELIVERED',$4,
		'{}','{}',500,2000,'INR',$5,$5,$5,$6,decode(repeat('a',64),'hex'),$5)`, task, tenant, order, rider, delivered, ready.ID)
	exec(fulfillmentRuntime, `INSERT INTO fulfillment.delivery_sync_outbox(id,tenant_id,country,task_id,task_revision,
		payload,next_attempt_at,completed_at,created_at) VALUES($1,$2,'IN',$3,4,jsonb_build_object(
		'id',$1::uuid,'tenant_id',$2::uuid,'country','IN','task_id',$3::uuid,'order_id',$4::uuid,'order_type','PRODUCT',
		'rider_id',$5::uuid,'photo_asset_id',$6::uuid,'customer_id',$7::uuid,'counterparty_id',$8::uuid,
		'status','DELIVERED','revision',4,'occurred_at',$9::timestamptz),$9,$9,$9)`,
		event, tenant, task, order, rider, ready.ID, uuid.NewString(), uuid.NewString(), delivered)
	exec(mediaRuntime, `UPDATE media.processing_jobs SET completed_at=NULL,next_attempt_at=now(),
		lease_token=gen_random_uuid(),lease_until=now()+interval '1 minute' WHERE asset_id=$1`, ready.ID)
	assertFence(runner.Up(ctx, photoFence, "media"))
	var unresolved, installed bool
	if err = root.QueryRow(ctx, `SELECT EXISTS(SELECT FROM media.processing_jobs WHERE asset_id=$1 AND completed_at IS NULL),
		EXISTS(SELECT FROM platform_migrations.applied WHERE service='media' AND version=20)`, ready.ID).
		Scan(&unresolved, &installed); err != nil || !unresolved || installed {
		t.Fatalf("blocked upgrade changed its legacy evidence: %v", err)
	}
	// The synthetic job never ran and has no provider writes to drain.
	exec(mediaRuntime, `UPDATE media.processing_jobs SET completed_at=now(),lease_token=NULL,lease_until=NULL WHERE asset_id=$1`, ready.ID)
	if err = runner.Up(ctx, photoFence, "media"); err != nil {
		t.Fatal(err)
	}
	nextRaw := upload(uuid.NewString())
	if pending, err := service.Complete(ctx, tenant, rider, nextRaw.ID); err != nil || pending.State != StatePendingScan {
		t.Fatalf("photo did not enter normal processing: %v", err)
	}
	writer, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback(ctx)
	if _, err = writer.Exec(ctx, `SELECT 1 FROM media.assets WHERE id=$1 FOR UPDATE`, nextRaw.ID); err != nil {
		t.Fatal(err)
	}
	_, err = mediaRuntime.Exec(ctx, `UPDATE media.processing_jobs SET attempts=attempts+1 WHERE asset_id=$1`, nextRaw.ID)
	assertFence(err)
	if err = writer.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	newReady := process(nextRaw)
	if replay, err := service.Complete(ctx, tenant, rider, newReady.ID); err != nil || replay.Version != newReady.Version {
		t.Fatalf("ready photo completion replay changed the derivative: %v", err)
	}
	if _, err := repo.QueueDeletion(ctx, tenant, rider, historical.ID); !errors.Is(err, ErrRetained) {
		t.Fatalf("a historical derivative lost protection after its readiness timestamp was cleared: %v", err)
	}
	_, err = mediaRuntime.Exec(ctx, `UPDATE media.processing_jobs SET completed_at=NULL,next_attempt_at=now() WHERE asset_id=$1`, historical.ID)
	assertFence(err)

	deleteAsOwner := func(asset Asset) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodDelete, "/v1/media/"+asset.ID, nil)
		request.Header.Set("X-Planext4u-Tenant", tenant)
		request.Header.Set("X-Planext4u-Country", "IN")
		request.Header.Set("X-Planext4u-Subject", rider)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	for _, asset := range []Asset{ready, newReady} {
		response := deleteAsOwner(asset)
		if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"code":"MEDIA_RETENTION_REQUIRED"`) ||
			objects.deleted[asset.ObjectKey] {
			t.Fatalf("ready photo deletion was admitted: HTTP %d", response.Code)
		}
		for _, query := range []string{
			`UPDATE media.assets SET status='DELETED',lifecycle_state='DELETED',version=version+1 WHERE id=$1`,
			`UPDATE media.assets SET ready_at=NULL,object_key=object_key||'/foreign' WHERE id=$1`,
			`UPDATE media.processing_jobs SET completed_at=NULL,next_attempt_at=now() WHERE asset_id=$1`,
			`INSERT INTO media.processing_jobs(asset_id,tenant_id,country,owner_id,next_attempt_at,created_at)
                SELECT id,tenant_id,country,owner_id,now(),now() FROM media.assets WHERE id=$1 ON CONFLICT DO NOTHING`,
		} {
			_, err = mediaRuntime.Exec(ctx, query, asset.ID)
			assertFence(err)
		}
	}
	var retained bool
	if err = root.QueryRow(ctx, `SELECT a.lifecycle_state='READY' AND j.completed_at IS NOT NULL
		AND d.pod_blurred_asset_id=a.id AND o.completed_at IS NOT NULL AND o.payload->>'photo_asset_id'=a.id::text
		FROM media.assets a JOIN media.processing_jobs j ON j.asset_id=a.id
		JOIN fulfillment.delivery_tasks d ON d.id=$2 JOIN fulfillment.delivery_sync_outbox o ON o.id=$3
		WHERE a.id=$1`, ready.ID, task, event).Scan(&retained); err != nil || !retained {
		t.Fatalf("retained photo or delivery acknowledgement changed: %v", err)
	}
	assertFence(runner.Down(ctx, photoFence, "media", 1))

	// An unused upload can still be discarded, including object-prefix cleanup
	// after its original write grant has expired.
	service.clock = func() time.Time { return time.Now().Add(-2 * time.Minute) }
	unused := upload(uuid.NewString())
	service.clock = time.Now
	if response := deleteAsOwner(unused); response.Code != http.StatusNoContent || !objects.deleted[unused.ObjectKey] {
		t.Fatalf("never-ready unused upload did not delete normally: HTTP %d", response.Code)
	}
	staleKey := unused.ObjectKey + "/synthetic-unpublished"
	objects.put(staleKey, "image/jpeg", source)
	if count, err := service.ProcessVisualJobs(ctx, 1); err != nil || count != 1 || !objects.deleted[staleKey] {
		t.Fatalf("unused upload prefix cleanup count=%d: %v", count, err)
	}
	_, err = mediaRuntime.Exec(ctx, `UPDATE media.assets SET status='READY',lifecycle_state='READY',ready_at=now() WHERE id=$1`, unused.ID)
	assertFence(err)
	if err = runner.Up(ctx, followOns, "media"); err != nil {
		t.Fatal("install current Media successors after original retention acceptance", err)
	}
	for _, asset := range []Asset{ready, newReady} {
		response := deleteAsOwner(asset)
		if response.Code != http.StatusConflict || objects.deleted[asset.ObjectKey] {
			t.Fatalf("current Media successor removed ordinary ready-photo retention: HTTP %d", response.Code)
		}
	}
}
