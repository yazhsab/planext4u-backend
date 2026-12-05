//go:build integration

package media

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"os"
	"sync"
	"testing"
	"time"
)

func TestPostgresMediaProcessingQueueAtomicRestartLeasesAndScope(t *testing.T) {
	dsn := os.Getenv("MEDIA_PROCESSING_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("MEDIA_PROCESSING_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	connection, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Release()
	catalogue, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(connection.Conn())
	if err = runner.Up(ctx, catalogue, "all"); err != nil {
		t.Fatal(err)
	}
	connection.Release()
	repo, _ := NewPostgresRepository(pool)
	asset := processingTestAsset()
	if err = repo.Create(ctx, asset); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan Asset, 2)
	failures := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			queued, err := repo.QueueProcessing(ctx, asset)
			results <- queued
			failures <- err
		}()
	}
	wg.Wait()
	close(results)
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatal(err)
		}
	}
	for value := range results {
		if value.Version != 2 || value.State != StatePendingScan {
			t.Fatalf("duplicate queue changed version: %+v", value)
		}
	}
	job, found, err := repo.ClaimProcessing(ctx)
	if err != nil || !found || job.Attempts != 1 {
		t.Fatalf("claim %+v %v", job, err)
	}
	restarted, _ := NewPostgresRepository(pool)
	if _, found, err := restarted.ClaimProcessing(ctx); err != nil || found {
		t.Fatalf("active slow job claimed twice: %v", err)
	}
	queued, err := restarted.QueueProcessing(ctx, asset)
	if err != nil || queued.Version != 2 {
		t.Fatal(err)
	}
	var token string
	if err = pool.QueryRow(ctx, `SELECT lease_token::text FROM media.processing_jobs WHERE asset_id=$1`, asset.ID).Scan(&token); err != nil || token != job.Token {
		t.Fatalf("duplicate completion reset lease %s %v", token, err)
	}
	if err = restarted.FinishProcessing(ctx, job, Asset{}, 0, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("pending job falsely acknowledged %v", err)
	}
	if _, err = pool.Exec(ctx, `UPDATE media.processing_jobs SET lease_until=now()-interval '1 second' WHERE asset_id=$1`, asset.ID); err != nil {
		t.Fatal(err)
	}
	recovered, found, err := restarted.ClaimProcessing(ctx)
	if err != nil || !found || recovered.Token == job.Token || recovered.Attempts != 2 {
		t.Fatalf("restart lease %+v %v", recovered, err)
	}
	ready := readyProcessingTestAsset(queued)
	if err = restarted.FinishProcessing(ctx, job, ready, queued.Version, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale lease committed asset %v", err)
	}
	wrong := recovered
	wrong.Country = "NG"
	if err = restarted.FinishProcessing(ctx, wrong, ready, queued.Version, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("country escaped lease scope %v", err)
	}
	// Crash at the final queue write must roll back asset state and session completion.
	_, err = pool.Exec(ctx, `CREATE FUNCTION media.fail_processing_ack_test() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.completed_at IS NOT NULL THEN RAISE EXCEPTION 'synthetic queue acknowledgement crash';END IF;RETURN NEW;END $$;CREATE TRIGGER fail_processing_ack_test BEFORE UPDATE ON media.processing_jobs FOR EACH ROW EXECUTE FUNCTION media.fail_processing_ack_test()`)
	if err != nil {
		t.Fatal(err)
	}
	if err = restarted.FinishProcessing(ctx, recovered, ready, queued.Version, true); err == nil {
		t.Fatal("synthetic final-write crash was not injected")
	}
	actual, err := restarted.Get(ctx, asset.TenantID, asset.OwnerID, asset.ID)
	if err != nil || actual.State != StatePendingScan || actual.Version != 2 {
		t.Fatalf("asset escaped rollback %+v %v", actual, err)
	}
	var completed *time.Time
	if err = pool.QueryRow(ctx, `SELECT completed_at FROM media.upload_sessions WHERE asset_id=$1`, asset.ID).Scan(&completed); err != nil || completed != nil {
		t.Fatalf("session escaped rollback %v %v", completed, err)
	}
	if _, err = pool.Exec(ctx, `DROP TRIGGER fail_processing_ack_test ON media.processing_jobs;DROP FUNCTION media.fail_processing_ack_test()`); err != nil {
		t.Fatal(err)
	}
	if err = restarted.FinishProcessing(ctx, recovered, ready, queued.Version, true); err != nil {
		t.Fatal(err)
	}
	actual, err = restarted.Get(ctx, asset.TenantID, asset.OwnerID, asset.ID)
	if err != nil || !sealedVisualAsset(actual) || actual.Version != 3 || actual.Width != 120 || actual.ProcessingSourceSHA256 != asset.SHA256 {
		t.Fatalf("actual sealed result lost %+v %v", actual, err)
	}
	if err = pool.QueryRow(ctx, `SELECT completed_at FROM media.upload_sessions WHERE asset_id=$1`, asset.ID).Scan(&completed); err != nil || completed == nil {
		t.Fatalf("completed session missing %v %v", completed, err)
	}
	if _, found, err := restarted.ClaimProcessing(ctx); err != nil || found {
		t.Fatalf("acknowledged job replayed %v", err)
	}
	sealed, err := restarted.QueueProcessing(ctx, asset)
	if err != nil || sealed.Version != 3 {
		t.Fatalf("ready asset requeued %+v %v", sealed, err)
	}
	// A crash while inserting/reopening cleanup must not commit the tombstone.
	_, err = pool.Exec(ctx, `CREATE FUNCTION media.fail_deletion_queue_test() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic deletion queue crash';END $$;CREATE TRIGGER fail_deletion_queue_test BEFORE INSERT OR UPDATE ON media.processing_jobs FOR EACH ROW EXECUTE FUNCTION media.fail_deletion_queue_test()`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = restarted.QueueDeletion(ctx, asset.TenantID, asset.OwnerID, asset.ID); err == nil {
		t.Fatal("cleanup update crash was not injected")
	}
	actual, err = restarted.Get(ctx, asset.TenantID, asset.OwnerID, asset.ID)
	if err != nil || actual.State != StateReady || actual.Version != 3 {
		t.Fatalf("tombstone escaped cleanup update rollback %+v %v", actual, err)
	}
	nonProcessing := processingTestAsset()
	nonProcessing.Purpose = PurposeCatalogImage
	if err = repo.Create(ctx, nonProcessing); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.QueueDeletion(ctx, nonProcessing.TenantID, nonProcessing.OwnerID, nonProcessing.ID); err == nil {
		t.Fatal("cleanup insert crash was not injected")
	}
	actual, err = repo.Get(ctx, nonProcessing.TenantID, nonProcessing.OwnerID, nonProcessing.ID)
	if err != nil || actual.State != StatePendingUpload || actual.Version != 1 {
		t.Fatalf("tombstone escaped cleanup insert rollback %+v %v", actual, err)
	}
	if err = pool.QueryRow(ctx, `SELECT completed_at FROM media.upload_sessions WHERE asset_id=$1`, nonProcessing.ID).Scan(&completed); err != nil || completed != nil {
		t.Fatalf("upload session escaped deletion rollback %v", err)
	}
	if _, err = pool.Exec(ctx, `DROP TRIGGER fail_deletion_queue_test ON media.processing_jobs;DROP FUNCTION media.fail_deletion_queue_test()`); err != nil {
		t.Fatal(err)
	}
	deleted, err := restarted.QueueDeletion(ctx, asset.TenantID, asset.OwnerID, asset.ID)
	if err != nil || deleted.State != StateDeleted || deleted.Version != 4 {
		t.Fatalf("completed processing job not reopened for deletion %+v %v", deleted, err)
	}
	repeated, err := restarted.QueueDeletion(ctx, asset.TenantID, asset.OwnerID, asset.ID)
	if err != nil || repeated.Version != deleted.Version {
		t.Fatalf("repeated deletion changed revision %+v %v", repeated, err)
	}
	var due time.Time
	if err = pool.QueryRow(ctx, `SELECT next_attempt_at,completed_at FROM media.processing_jobs WHERE asset_id=$1`, asset.ID).Scan(&due, &completed); err != nil || completed != nil || due.Before(asset.UploadExpiresAt) {
		t.Fatalf("deletion lost grant deadline %v %v", due, err)
	}
	if _, found, err := restarted.ClaimProcessing(ctx); err != nil || found {
		t.Fatalf("cleanup claimed before grant expiry %v", err)
	}
	if _, err = restarted.Get(ctx, asset.TenantID, asset.OwnerID, asset.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted asset readable %v", err)
	}
	if _, err = pool.Exec(ctx, `UPDATE media.assets SET upload_expires_at=now()-interval '1 second' WHERE id=$1`, asset.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE media.processing_jobs SET next_attempt_at=now()-interval '1 second' WHERE asset_id=$1`, asset.ID); err != nil {
		t.Fatal(err)
	}
	cleanup, found, err := restarted.ClaimProcessing(ctx)
	if err != nil || !found {
		t.Fatalf("deletion cleanup not recovered %+v %v", cleanup, err)
	}
	wrong = cleanup
	wrong.OwnerID = "foreign-owner"
	if _, _, err = restarted.DeletedProcessingAsset(ctx, wrong); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign deletion scope disclosed %v", err)
	}
	wrong = cleanup
	wrong.Country = "NG"
	if _, _, err = restarted.DeletedProcessingAsset(ctx, wrong); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign country tombstone disclosed %v", err)
	}
	if _, deleted, err := restarted.DeletedProcessingAsset(ctx, cleanup); err != nil || !deleted {
		t.Fatalf("canonical deletion missing %v", err)
	}
	if err = restarted.FinishProcessing(ctx, cleanup, Asset{}, 0, true); err != nil {
		t.Fatal(err)
	}

	active := processingTestAsset()
	if err = repo.Create(ctx, active); err != nil {
		t.Fatal(err)
	}
	activeQueued, err := repo.QueueProcessing(ctx, active)
	if err != nil {
		t.Fatal(err)
	}
	processing, found, err := repo.ClaimProcessing(ctx)
	if err != nil || !found {
		t.Fatal(err)
	}
	if _, err = repo.QueueDeletion(ctx, active.TenantID, active.OwnerID, active.ID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT lease_token::text,next_attempt_at FROM media.processing_jobs WHERE asset_id=$1`, active.ID).Scan(&token, &due); err != nil || token != processing.Token || due.Before(active.UploadExpiresAt) {
		t.Fatalf("deletion reset active lease/deadline %s %v", token, err)
	}
	if err = repo.FinishProcessing(ctx, processing, Asset{}, 0, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("deletion finished before grant expiry %v", err)
	}
	if err = repo.FinishProcessing(ctx, processing, readyProcessingTestAsset(activeQueued), activeQueued.Version, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("inflight worker republished tombstone %v", err)
	}
	if err = repo.FinishProcessing(ctx, processing, Asset{}, 0, false); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT next_attempt_at FROM media.processing_jobs WHERE asset_id=$1`, active.ID).Scan(&due); err != nil || due.Before(active.UploadExpiresAt) {
		t.Fatalf("retry discarded deletion deadline %v", err)
	}
	if _, err = pool.Exec(ctx, `UPDATE media.assets SET upload_expires_at=now()-interval '1 second' WHERE id=$1`, active.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE media.processing_jobs SET next_attempt_at=now()-interval '1 second' WHERE asset_id=$1`, active.ID); err != nil {
		t.Fatal(err)
	}
	restarted, _ = NewPostgresRepository(pool)
	cleanup, found, err = restarted.ClaimProcessing(ctx)
	if err != nil || !found || cleanup.Token == processing.Token {
		t.Fatalf("restart did not recover tombstone %+v %v", cleanup, err)
	}
	if err = repo.FinishProcessing(ctx, processing, Asset{}, 0, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("old processing lease acknowledged cleanup %v", err)
	}
	if err = restarted.FinishProcessing(ctx, cleanup, Asset{}, 0, false); err != nil {
		t.Fatal(err)
	}
	if _, found, err = restarted.ClaimProcessing(ctx); err != nil || found {
		t.Fatalf("failed cleanup ignored retry backoff %v", err)
	}
	if _, err = pool.Exec(ctx, `UPDATE media.processing_jobs SET next_attempt_at=now()-interval '1 second' WHERE asset_id=$1`, active.ID); err != nil {
		t.Fatal(err)
	}
	retried, found, err := restarted.ClaimProcessing(ctx)
	if err != nil || !found || retried.Token == cleanup.Token || retried.Attempts != cleanup.Attempts+1 {
		t.Fatalf("cleanup retry lease %+v %v", retried, err)
	}
	if err = restarted.FinishProcessing(ctx, retried, Asset{}, 0, true); err != nil {
		t.Fatal(err)
	}
	if _, err = restarted.Get(ctx, active.TenantID, active.OwnerID, active.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cleanup restored deleted asset %v", err)
	}
}
