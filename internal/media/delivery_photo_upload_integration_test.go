//go:build integration

package media

import (
	"context"
	"errors"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

func photoUploadDatabase(t *testing.T, key string) (context.Context, *pgxpool.Pool, func(string) *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv(key)
	if dsn == "" {
		t.Skip(key + " is not set")
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") || !strings.HasPrefix(u.Path, "/p4u_authority_") {
		t.Fatal("photo upload requires a disposable local authority database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(cancel)
	root, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(root.Close)
	all, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := root.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	runner, err := migrations.NewRunner(conn.Conn())
	if err != nil {
		t.Fatal(err)
	}
	if err = runner.Up(ctx, all, "all"); err != nil {
		var detail *pgconn.PgError
		if errors.As(err, &detail) {
			t.Fatalf("migration failed: %v; position=%d internal=%d context=%s", err, detail.Position, detail.InternalPosition, detail.Where)
		}
		t.Fatal(err)
	}
	conn.Release()
	role := func(name string) *pgxpool.Pool {
		t.Helper()
		cfg := root.Config()
		cfg.MaxConns = 1
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
			_, err := c.Exec(ctx, "SET ROLE "+pgx.Identifier{name}.Sanitize())
			return err
		}
		p, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		return p
	}
	return ctx, root, role
}

func TestPostgresDeliveryPhotoStorageAuthority(t *testing.T) {
	ctx, root, role := photoUploadDatabase(t, "DELIVERY_PHOTO_STORAGE_DATABASE_TEST_URL")
	runtime, owner := role("planext4u_media_runtime"), role("planext4u_media_owner")
	repo, err := NewPostgresRepository(runtime)
	if err != nil || repo.DeliveryPhotoAuthorityReady(ctx) != nil {
		t.Fatal("photo authority unavailable", err)
	}
	claim := func() (ProcessingJob, bool, error) {
		deadline := time.Now().Add(time.Second)
		for {
			job, found, err := repo.ClaimProcessing(ctx)
			if err != nil || found || time.Now().After(deadline) {
				return job, found, err
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	migrate := func(direction string) error {
		t.Helper()
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		// Rehearse the complete empty dependency chain without CASCADE.
		names := []string{"000022_delivery_photo_storage", "000023_bound_delivery_photo_erasure",
			"000024_bound_delivery_photo_restore", "000025_bound_photo_restore_recovery", "000026_expire_abandoned_delivery_photo_grants"}
		if direction == "down" {
			slices.Reverse(names)
		}
		for _, name := range names {
			body, err := os.ReadFile("../../migrations/media/" + name + "." + direction + ".sql")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(ctx, string(body)); err != nil {
				return err
			}
		}
		return tx.Commit(ctx)
	}
	if err := migrate("down"); err != nil {
		t.Fatal("empty photo namespace could not roll back", err)
	}
	if repo.DeliveryPhotoAuthorityReady(ctx) == nil {
		t.Fatal("missing photo schema passed readiness")
	}
	if err := migrate("up"); err != nil {
		t.Fatal(err)
	}
	b := DeliveryPhotoStorageBinding{GenerationID: uuid.New(), TenantID: uuid.New(), Country: "IN", Partition: "aws", AccountID: "123456789012", Region: "ap-south-1",
		OriginalBucket: "p4u-photo-original-authority", ProcessedBucket: "p4u-photo-processed-authority", UploadRoleARN: "arn:aws:iam::123456789012:role/photo-upload",
		ProcessorRoleARN: "arn:aws:iam::123456789012:role/photo-process", ErasureRoleARN: "arn:aws:iam::123456789012:role/photo-erasure"}
	b.KeyPrefix = "tenants/" + b.TenantID.String() + "/owners/"
	fingerprint, _ := b.Fingerprint()
	if _, err := owner.Exec(ctx, `INSERT INTO media.delivery_photo_storage_namespaces(id,tenant_id,country,descriptor_sha256,provisioned_at)VALUES($1,$2,'IN',$3,clock_timestamp()-interval '5 minutes')`, b.GenerationID, b.TenantID, fingerprint); err != nil {
		t.Fatal(err)
	}
	if err := repo.DeliveryPhotoStorageReady(ctx, b); err != nil {
		t.Fatal(err)
	}
	assertCode := func(err error, want string) {
		t.Helper()
		var dbErr *pgconn.PgError
		if !errors.As(err, &dbErr) || dbErr.Code != want {
			t.Fatalf("SQLSTATE want %s got %v", want, err)
		}
	}
	for _, table := range []string{"media.delivery_photo_storage_namespaces", "media.delivery_photo_uploads"} {
		_, err := runtime.Exec(ctx, "SELECT * FROM "+table)
		assertCode(err, "42501")
		_, err = runtime.Exec(ctx, "DELETE FROM "+table)
		assertCode(err, "42501")
	}
	for _, name := range []string{"planext4u_transaction_runtime", "planext4u_admin_runtime", "planext4u_fulfillment_runtime"} {
		_, err := role(name).Exec(ctx, `SELECT media.delivery_photo_storage_scope_required($1,'IN')`, b.TenantID)
		assertCode(err, "42501")
	}
	_, err = runtime.Exec(ctx, `INSERT INTO media.delivery_photo_storage_namespaces(id,tenant_id,country,descriptor_sha256)VALUES($1,$2,'IN',$3)`, uuid.New(), b.TenantID, strings.Repeat("a", 64))
	assertCode(err, "42501")
	_, err = owner.Exec(ctx, `UPDATE media.delivery_photo_storage_namespaces SET descriptor_sha256=repeat('a',64) WHERE id=$1`, b.GenerationID)
	assertCode(err, "P4M01")
	if err := migrate("down"); err == nil {
		t.Fatal("provisioned namespace history could be rolled back")
	}
	var now time.Time
	if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	a := Asset{ID: uuid.NewString(), TenantID: b.TenantID.String(), Country: "IN", OwnerID: uuid.NewString(), ResourceID: uuid.NewString(), Purpose: PurposeDeliveryPhoto,
		ContentType: "image/png", SizeBytes: 1024, SHA256: strings.Repeat("a", 64), State: StatePendingUpload, Version: 1, CreatedAt: now, UploadExpiresAt: now.Add(5 * time.Minute)}
	a.ObjectKey = objectKey(a.TenantID, a.OwnerID, a.ID)
	if err := repo.Create(ctx, a); err == nil {
		t.Fatal("legacy raw create bypassed a registered photo namespace")
	}
	if err := repo.createDeliveryPhoto(ctx, a, b); err != nil {
		t.Fatal("bound upload failed", err)
	}
	if err := repo.createDeliveryPhoto(ctx, a, b); err != nil {
		t.Fatal("exact initial grant retry failed", err)
	}
	changed := a
	changed.SizeBytes++
	if err := repo.createDeliveryPhoto(ctx, changed, b); err == nil {
		t.Fatal("changed grant retry succeeded")
	}
	record, err := repo.readDeliveryPhoto(ctx, a)
	if err != nil || record == nil || record.original != nil {
		t.Fatal("original grant receipt unavailable", err)
	}
	foreign := a
	foreign.OwnerID = uuid.NewString()
	if got, err := repo.readDeliveryPhoto(ctx, foreign); err != nil || got != nil {
		t.Fatal("foreign rider read upload provenance", err)
	}
	if _, err := repo.QueueProcessing(ctx, a); err == nil {
		t.Fatal("legacy queue bypassed original pinning")
	}
	original := DeliveryPhotoVersion{VersionID: "synthetic-original-version", Metadata: ObjectMetadata{ContentType: a.ContentType, SizeBytes: a.SizeBytes, SHA256: a.SHA256}}
	if err := repo.queueDeliveryPhoto(ctx, a, *record, original); err != nil {
		t.Fatal("original pinning failed", err)
	}
	if err := repo.queueDeliveryPhoto(ctx, a, *record, original); err != nil {
		t.Fatal("exact queue retry failed", err)
	}
	changedOriginal := original
	changedOriginal.VersionID = "changed-original"
	if err := repo.queueDeliveryPhoto(ctx, a, *record, changedOriginal); err == nil {
		t.Fatal("original provider identity changed")
	}
	a, err = repo.Get(ctx, a.TenantID, a.OwnerID, a.ID)
	if err != nil || a.State != StatePendingScan || a.Version != 2 {
		t.Fatal("queued upload state not durable", err)
	}
	record, err = repo.readDeliveryPhoto(ctx, a)
	if err != nil || record == nil || record.original == nil || *record.original != original.VersionID {
		t.Fatal("pinned original lost", err)
	}
	job, found, err := claim()
	if err != nil || !found || job.AssetID != a.ID {
		t.Fatal("bound processing job unavailable", err)
	}
	derived := DeliveryPhotoVersion{VersionID: "synthetic-derived-version", Metadata: ObjectMetadata{ContentType: "image/jpeg", SizeBytes: 512, SHA256: strings.Repeat("b", 64)}}
	wrong := job
	wrong.Token = uuid.NewString()
	if err := repo.finishDeliveryPhoto(ctx, a, *record, wrong, derived); err == nil {
		t.Fatal("stale lease sealed a derivative")
	}
	legacy := a
	legacy.State = StateReady
	legacy.Version = 3
	legacy.ReadyAt = &now
	legacy.ProcessedAt = &now
	legacy.PrivateProcessingVersion = PrivateProcessingVersion
	legacy.ObjectKey = a.ObjectKey + "/private-v1/" + a.SHA256
	if err := repo.FinishProcessing(ctx, job, legacy, 2, true); err == nil {
		t.Fatal("legacy finish bypassed derivative provenance")
	}
	if err := repo.finishDeliveryPhoto(ctx, a, *record, job, derived); err != nil {
		t.Fatal("two-object completion failed", err)
	}
	if err := repo.finishDeliveryPhoto(ctx, a, *record, job, derived); err != nil {
		t.Fatal("lost completion reply did not recover", err)
	}
	changedDerived := derived
	changedDerived.VersionID = "changed-derived"
	if err := repo.finishDeliveryPhoto(ctx, a, *record, job, changedDerived); err == nil {
		t.Fatal("completed derivative was replaced")
	}
	ready, err := repo.Get(ctx, a.TenantID, a.OwnerID, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := repo.readDeliveryPhoto(ctx, ready)
	if err != nil || sealed == nil || !photoReadyMatches(ready, *sealed) || sealed.derived == nil || *sealed.derived != derived.VersionID {
		t.Fatal("READY did not bind both provider versions", err)
	}
	if _, err := repo.QueueDeletion(ctx, a.TenantID, a.OwnerID, a.ID); err == nil {
		t.Fatal("legacy cleanup admitted a bound photo")
	}
	if _, err := owner.Exec(ctx, `UPDATE media.delivery_photo_uploads SET derived_version_id='changed' WHERE asset_id=$1`, a.ID); err == nil {
		t.Fatal("sealed provenance mutated")
	}
	if _, err := owner.Exec(ctx, `TRUNCATE media.delivery_photo_uploads`); err == nil {
		t.Fatal("provenance could be truncated")
	}
	if _, err := repo.QueueProcessing(ctx, ready); err != nil {
		t.Fatal("ready read-only retry failed", err)
	}
	t.Run("expired-lease-cannot-seal", func(t *testing.T) {
		fresh := a
		fresh.ID = uuid.NewString()
		fresh.ObjectKey = objectKey(fresh.TenantID, fresh.OwnerID, fresh.ID)
		fresh.State = StatePendingUpload
		fresh.Version = 1
		fresh.ProcessingSourceSHA256 = ""
		fresh.CreatedAt = time.Now().UTC()
		fresh.UploadExpiresAt = fresh.CreatedAt.Add(time.Minute)
		if err := repo.createDeliveryPhoto(ctx, fresh, b); err != nil {
			t.Fatal(err)
		}
		origin, err := repo.readDeliveryPhoto(ctx, fresh)
		if err != nil || origin == nil {
			t.Fatal(err)
		}
		if err := repo.queueDeliveryPhoto(ctx, fresh, *origin, original); err != nil {
			t.Fatal(err)
		}
		fresh, err = repo.Get(ctx, fresh.TenantID, fresh.OwnerID, fresh.ID)
		if err != nil {
			t.Fatal(err)
		}
		origin, err = repo.readDeliveryPhoto(ctx, fresh)
		if err != nil {
			t.Fatal(err)
		}
		token := uuid.NewString()
		if _, err := runtime.Exec(ctx, `UPDATE media.processing_jobs SET attempts=attempts+1,lease_token=$2,lease_until=clock_timestamp()+interval '200 milliseconds' WHERE asset_id=$1`, fresh.ID, token); err != nil {
			t.Fatal(err)
		}
		old := ProcessingJob{AssetID: fresh.ID, TenantID: fresh.TenantID, Country: fresh.Country, OwnerID: fresh.OwnerID, Token: token, Attempts: 1}
		time.Sleep(250 * time.Millisecond)
		if err := repo.finishDeliveryPhoto(ctx, fresh, *origin, old, derived); err == nil {
			t.Fatal("expired processing lease sealed READY")
		}
		current, found, err := claim()
		if err != nil || !found || current.AssetID != fresh.ID || current.Token == token || current.Attempts != 2 {
			t.Fatal("expired job was not recoverable", err)
		}
		if err := repo.finishDeliveryPhoto(ctx, fresh, *origin, current, derived); err != nil {
			t.Fatal("new lease could not complete original work", err)
		}
	})
	t.Run("expired-unprocessed-grant-retains-provenance", func(t *testing.T) {
		provision := func(binding DeliveryPhotoStorageBinding) {
			t.Helper()
			digest, err := binding.Fingerprint()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := owner.Exec(ctx, `INSERT INTO media.delivery_photo_storage_namespaces(id,tenant_id,country,descriptor_sha256,provisioned_at)
				VALUES($1,$2,'IN',$3,clock_timestamp()-interval '5 minutes')`, binding.GenerationID, binding.TenantID, digest); err != nil {
				t.Fatal(err)
			}
		}
		prior := b
		prior.GenerationID = uuid.New()
		prior.OriginalBucket = "p4u-photo-original-prior"
		prior.ProcessedBucket = "p4u-photo-processed-prior"
		provision(prior)
		other := b
		other.TenantID, other.GenerationID = uuid.New(), uuid.New()
		other.KeyPrefix = "tenants/" + other.TenantID.String() + "/owners/"
		provision(other)
		var issued time.Time
		if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&issued); err != nil {
			t.Fatal(err)
		}
		grant := func(binding DeliveryPhotoStorageBinding, expires time.Time) Asset {
			t.Helper()
			fresh := a
			fresh.ID, fresh.TenantID = uuid.NewString(), binding.TenantID.String()
			fresh.ObjectKey = objectKey(fresh.TenantID, fresh.OwnerID, fresh.ID)
			fresh.State, fresh.Version = StatePendingUpload, 1
			fresh.ProcessingSourceSHA256 = ""
			fresh.CreatedAt, fresh.UploadExpiresAt = expires.Add(-time.Minute), expires
			if err := repo.createDeliveryPhoto(ctx, fresh, binding); err != nil {
				t.Fatal(err)
			}
			return fresh
		}
		due := issued.Add(2 * time.Second)
		abandoned := grant(prior, due)
		locked := grant(b, due)
		foreign := grant(other, due)
		active := grant(b, issued.Add(time.Minute))
		if count, err := repo.ExpireAbandonedDeliveryPhotoGrants(ctx, b); err != nil || count != 0 {
			t.Fatal("unexpired grant was closed early", count, err)
		}
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `SELECT 1 FROM media.assets WHERE id=$1 FOR UPDATE`, locked.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := root.Exec(ctx, `SELECT pg_sleep(GREATEST(0, EXTRACT(EPOCH FROM ($1::timestamptz-clock_timestamp()))))`, due); err != nil {
			t.Fatal(err)
		}
		var pinChecks int
		repo.SetPhotoRestorePinGuard(func(context.Context) error {
			pinChecks++
			if pinChecks > 1 {
				return ErrDependency
			}
			return nil
		})
		t.Cleanup(func() { repo.SetPhotoRestorePinGuard(nil) })
		if count, err := repo.ExpireAbandonedDeliveryPhotoGrants(ctx, b); !errors.Is(err, ErrDependency) || count != 0 || pinChecks != 2 {
			t.Fatal("changed pin did not roll back expiry", count, err)
		}
		repo.SetPhotoRestorePinGuard(nil)
		if count, err := repo.ExpireAbandonedDeliveryPhotoGrants(ctx, b); err != nil || count != 1 {
			t.Fatal("expiry did not close the available prior-generation grant", count, err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if count, err := repo.ExpireAbandonedDeliveryPhotoGrants(ctx, b); err != nil || count != 1 {
			t.Fatal("expiry did not revisit the locked grant", count, err)
		}
		if count, err := repo.ExpireAbandonedDeliveryPhotoGrants(ctx, b); err != nil || count != 0 {
			t.Fatal("expiry retry changed retained history", count, err)
		}
		for _, item := range []struct {
			asset Asset
			state State
		}{{abandoned, StateExpired}, {locked, StateExpired}, {foreign, StatePendingUpload}, {active, StatePendingUpload}} {
			stored, err := repo.Get(ctx, item.asset.TenantID, item.asset.OwnerID, item.asset.ID)
			if err != nil || stored.State != item.state {
				t.Fatal("unexpected scope or expiry state", stored.State, item.state, err)
			}
		}
		closed, err := repo.readDeliveryPhoto(ctx, abandoned)
		if err != nil || closed == nil || closed.closed == nil || closed.closed.Before(due) || closed.namespace != prior.GenerationID ||
			closed.original != nil || closed.derived != nil || closed.terminal == nil || *closed.terminal != string(StateExpired) {
			t.Fatal("closed original grant lost its exact provenance", err)
		}
		var completed *time.Time
		if err := root.QueryRow(ctx, `SELECT completed_at FROM media.upload_sessions WHERE asset_id=$1`, abandoned.ID).Scan(&completed); err != nil ||
			completed == nil || !completed.Equal(*closed.closed) {
			t.Fatal("expiry did not close the exact upload session atomically", err)
		}
		version := DeliveryPhotoVersion{VersionID: "late-upload-version", Metadata: ObjectMetadata{
			ContentType: abandoned.ContentType, SizeBytes: abandoned.SizeBytes, SHA256: abandoned.SHA256}}
		if err := repo.queueDeliveryPhoto(ctx, abandoned, *closed, version); err == nil {
			t.Fatal("late upload acknowledgement reopened an expired grant")
		}
		if _, err := repo.QueueDeletion(ctx, abandoned.TenantID, abandoned.OwnerID, abandoned.ID); err == nil {
			t.Fatal("legacy cleanup bypassed bound expired storage")
		}
		_, err = role("planext4u_admin_runtime").Exec(ctx, `SELECT media.expire_abandoned_delivery_photo_grants($1,$2,$3)`, b.TenantID, b.GenerationID, fingerprint)
		assertCode(err, "42501")
	})
	t.Run("protection-removal-and-replica-writes-fail-closed", func(t *testing.T) {
		if _, err := owner.Exec(ctx, `ALTER TABLE media.assets DISABLE TRIGGER protect_bound_delivery_photo_asset`); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if _, err := owner.Exec(ctx, `ALTER TABLE media.assets ENABLE ALWAYS TRIGGER protect_bound_delivery_photo_asset`); err != nil {
				t.Error(err)
			}
		}()
		if repo.DeliveryPhotoAuthorityReady(ctx) == nil || repo.DeliveryPhotoStorageReady(ctx, b) == nil {
			t.Fatal("missing bound protection passed readiness")
		}
	})
	tx, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, `UPDATE media.assets SET checksum_sha256=repeat('c',64) WHERE id=$1`, ready.ID)
	assertCode(err, "P4M01")
}
