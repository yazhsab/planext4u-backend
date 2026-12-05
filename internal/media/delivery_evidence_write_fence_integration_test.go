//go:build integration

package media_test

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

const (
	deliverySignatureAdmission = `SELECT media.private_delivery_signature_reference_allowed($1,$2,$3,$4,$5)`
	deliveryPhotoAdmission     = `SELECT media.private_delivery_photo_reference_allowed($1,$2,$3,$4,$5)`
	deliverySignatureProof     = `SELECT media.lock_unused_ready_delivery_signature($1,$2,$3,$4,$5)`
)

func TestPostgresDeliveryEvidenceWriteFence(t *testing.T) {
	const dsnKey = "PRIVATE_MEDIA_DELIVERY_EVIDENCE_FENCE_DATABASE_TEST_URL"
	if dsn := os.Getenv(dsnKey); dsn != "" {
		target, err := url.Parse(dsn)
		if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") ||
			!strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("delivery evidence fence requires a disposable local authority database")
		}
	}
	ctx, db := integrationfixture.Database(t, dsnKey)
	mediaOwner := integrationfixture.RuntimePool(t, ctx, db, "planext4u_media_owner")
	mediaRuntime := integrationfixture.RuntimePool(t, ctx, db, "planext4u_media_runtime")
	fulfillmentOwner := integrationfixture.RuntimePool(t, ctx, db, "planext4u_fulfillment_owner")
	fulfillmentRuntime := integrationfixture.RuntimePool(t, ctx, db, "planext4u_fulfillment_runtime")
	assertCode := func(err error, code string) {
		t.Helper()
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != code {
			t.Fatalf("expected SQLSTATE %s, got %v", code, err)
		}
	}
	assertAllowed := func(row pgx.Row, want bool) {
		t.Helper()
		var got bool
		if err := row.Scan(&got); err != nil || got != want {
			t.Fatalf("reference admission: got %t, want %t, error %v", got, want, err)
		}
	}
	assertBoundary := func(row pgx.Row, want *time.Time) {
		t.Helper()
		var got *time.Time
		if err := row.Scan(&got); err != nil || (got == nil) != (want == nil) || (got != nil && !got.Equal(*want)) {
			t.Fatalf("unused signature boundary: got %v, want %v, error %v", got, want, err)
		}
	}
	tenant, rider, task, signature := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	photo, order, event := uuid.NewString(), uuid.NewString(), uuid.NewString()
	created := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Microsecond)
	ready, expires := created.Add(time.Minute), created.Add(10*time.Minute)
	delivered, acked := created.Add(30*time.Minute), created.Add(31*time.Minute)
	args := []any{signature, tenant, "IN", rider, task}
	photoArgs := []any{photo, tenant, "IN", rider, task}
	const assetSQL = `INSERT INTO media.assets(id,tenant_id,country,owner_id,object_key,content_type,size_bytes,checksum_sha256,
		status,classification,created_at,updated_at,purpose,lifecycle_state,upload_expires_at,ready_at,version,resource_id)
		VALUES($1,$2,'IN',$3,'tenants/'||$2::uuid::text||'/owners/'||$3::text||'/media/'||$1::uuid::text,'image/png',9,repeat('a',64),
			$8,'CONFIDENTIAL',$4,$5,$7,$9,$6,$10,3,$11)`
	seedAsset := func(id, purpose, status, state string, readyAt *time.Time) {
		t.Helper()
		if _, err := mediaRuntime.Exec(ctx, assetSQL, id, tenant, rider, created, ready, expires, purpose, status, state, readyAt, task); err != nil {
			t.Fatal(err)
		}
	}
	seedAsset(signature, "DELIVERY_SIGNATURE", "READY", "READY", &ready)
	seedAsset(photo, "DELIVERY_PHOTO", "READY", "READY", &ready)
	if _, err := mediaRuntime.Exec(ctx, `INSERT INTO media.upload_sessions(id,asset_id,expires_at,completed_at,created_at)
		VALUES($1,$1,$2,$3,$4)`, signature, expires, ready, created); err != nil {
		t.Fatal(err)
	}
	assertAllowed(fulfillmentOwner.QueryRow(ctx, deliverySignatureAdmission, args...), true)
	assertAllowed(fulfillmentOwner.QueryRow(ctx, deliveryPhotoAdmission, photoArgs...), true)
	assertAllowed(fulfillmentOwner.QueryRow(ctx, deliveryPhotoAdmission, args...), false)
	assertAllowed(fulfillmentOwner.QueryRow(ctx, deliverySignatureAdmission, photoArgs...), false)
	for _, wrong := range [][]any{
		{signature, uuid.NewString(), "IN", rider, task}, {signature, tenant, "NG", rider, task},
		{signature, tenant, "IN", uuid.NewString(), task}, {signature, tenant, "IN", rider, uuid.NewString()},
		{signature, tenant, nil, rider, task}, {uuid.Nil.String(), tenant, "IN", rider, task},
	} {
		assertAllowed(fulfillmentOwner.QueryRow(ctx, deliverySignatureAdmission, wrong...), false)
		assertBoundary(mediaOwner.QueryRow(ctx, deliverySignatureProof, wrong...), nil)
	}
	var forbidden bool
	assertCode(mediaRuntime.QueryRow(ctx, deliverySignatureAdmission, args...).Scan(&forbidden), "42501")
	assertCode(fulfillmentRuntime.QueryRow(ctx, deliveryPhotoAdmission, photoArgs...).Scan(&forbidden), "42501")
	assertCode(fulfillmentOwner.QueryRow(ctx, deliverySignatureProof, args...).Scan(&forbidden), "42501")
	assertBoundary(mediaOwner.QueryRow(ctx, deliverySignatureProof, args...), nil)

	if _, err := fulfillmentRuntime.Exec(ctx, `INSERT INTO fulfillment.delivery_tasks(id,tenant_id,country,order_id,order_type,
		region_id,territory_id,zone_id,revision,status,assigned_rider_identity_id,pickup,dropoff,distance_meters,earning_minor,
		currency,accepted_at,picked_up_at,delivered_at,pod_blurred_asset_id,delivery_otp_digest,updated_at)
		VALUES($1,$2,'IN',$3,'PRODUCT','region','territory','600001',4,'DELIVERED',$4,
		'{}','{}',500,2000,'INR',$5,$5,$6,$7,decode(repeat('a',64),'hex'),$6)`, task, tenant, order, rider, ready, delivered, photo); err != nil {
		t.Fatal(err)
	}
	if _, err := fulfillmentRuntime.Exec(ctx, `INSERT INTO fulfillment.delivery_sync_outbox(id,tenant_id,country,task_id,task_revision,
		payload,next_attempt_at,completed_at,created_at) VALUES($1,$2,'IN',$3,4,jsonb_build_object(
		'id',$1::uuid,'tenant_id',$2::uuid,'country','IN','task_id',$3::uuid,'order_id',$4::uuid,'order_type','PRODUCT',
		'rider_id',$5::uuid,'photo_asset_id',$6::uuid,'customer_id',$7::uuid,'counterparty_id',$8::uuid,
		'status','DELIVERED','revision',4,'occurred_at',$9::timestamptz),$9,$10,$9)`,
		event, tenant, task, order, rider, photo, uuid.NewString(), uuid.NewString(), delivered, acked); err != nil {
		t.Fatal(err)
	}
	assertBoundary(mediaOwner.QueryRow(ctx, deliverySignatureProof, args...), &acked)
	assertBoundary(mediaOwner.QueryRow(ctx, deliverySignatureProof, photoArgs...), nil)

	begin := func(pool interface {
		BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
	}, level pgx.TxIsoLevel) pgx.Tx {
		t.Helper()
		tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: level})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(ctx) })
		return tx
	}
	finish := func(tx pgx.Tx) {
		t.Helper()
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
	writer := begin(fulfillmentOwner, pgx.Serializable)
	assertAllowed(writer.QueryRow(ctx, deliverySignatureAdmission, args...), true)
	assertBoundary(mediaOwner.QueryRow(ctx, deliverySignatureProof, args...), nil)
	finish(writer)
	assetLocked := begin(mediaOwner, pgx.ReadCommitted)
	var lockedID string
	if err := assetLocked.QueryRow(ctx, `SELECT id::text FROM media.assets WHERE id=$1 FOR UPDATE`, signature).Scan(&lockedID); err != nil {
		t.Fatal(err)
	}
	assertAllowed(fulfillmentOwner.QueryRow(ctx, deliverySignatureAdmission, args...), false)
	assertBoundary(mediaOwner.QueryRow(ctx, deliverySignatureProof, args...), nil)
	finish(assetLocked)

	executor := begin(mediaOwner, pgx.ReadCommitted)
	assertBoundary(executor.QueryRow(ctx, deliverySignatureProof, args...), &acked)
	assertAllowed(fulfillmentOwner.QueryRow(ctx, deliverySignatureAdmission, args...), false)
	assertAllowed(fulfillmentOwner.QueryRow(ctx, deliveryPhotoAdmission, photoArgs...), false)
	_, err := fulfillmentRuntime.Exec(ctx, `UPDATE fulfillment.delivery_sync_outbox SET attempts=attempts+1 WHERE id=$1`, event)
	assertCode(err, "40001")
	assertCode(mediaRuntime.QueryRow(ctx, `SELECT id::text FROM media.upload_sessions WHERE asset_id=$1 FOR UPDATE NOWAIT`, signature).Scan(&lockedID), "55P03")
	assertAllowed(db.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0))`), false)
	finish(executor)
	assertAllowed(fulfillmentOwner.QueryRow(ctx, deliverySignatureAdmission, args...), true)
	assertBoundary(mediaOwner.QueryRow(ctx, deliverySignatureProof, args...), &acked)

	oldSnapshot := begin(mediaOwner, pgx.RepeatableRead)
	assertBoundary(oldSnapshot.QueryRow(ctx, deliverySignatureProof, args...), nil)
	finish(oldSnapshot)
	for _, query := range []string{
		`UPDATE media.assets SET lifecycle_state='DELETED',status='DELETED' WHERE id=$1`,
		`UPDATE media.assets SET resource_id='other-task' WHERE id=$1`,
		`UPDATE media.assets SET ready_at=NULL WHERE id=$1`,
		`DELETE FROM media.assets WHERE id=$1`,
	} {
		_, err = mediaRuntime.Exec(ctx, query, signature)
		assertCode(err, "P4M01")
	}
	const jobSQL = `INSERT INTO media.processing_jobs(asset_id,tenant_id,country,owner_id,next_attempt_at,created_at)
		VALUES($1,$2,'IN',$3,$4,$4)`
	_, err = mediaRuntime.Exec(ctx, jobSQL, signature, tenant, rider, ready)
	assertCode(err, "P4M01")
	neverReady := uuid.NewString()
	seedAsset(neverReady, "DELIVERY_SIGNATURE", "DELETED", "DELETED", nil)
	if _, err = mediaRuntime.Exec(ctx, jobSQL, neverReady, tenant, rider, ready); err != nil {
		t.Fatal("never-ready signature cleanup was blocked", err)
	}
	_, err = mediaRuntime.Exec(ctx, `UPDATE media.assets SET lifecycle_state='READY',status='READY',ready_at=$2 WHERE id=$1`, neverReady, ready)
	assertCode(err, "P4M01")
	assertBoundary(mediaOwner.QueryRow(ctx, deliverySignatureProof, args...), &acked)
	disabled := begin(db, pgx.ReadCommitted)
	if _, err = disabled.Exec(ctx, `ALTER TABLE media.processing_jobs DISABLE TRIGGER protect_ready_delivery_signature_processing`); err != nil {
		t.Fatal(err)
	}
	assertAllowed(disabled.QueryRow(ctx, `SELECT installed FROM media.private_delivery_signature_reference_guard_installed`), false)
	assertAllowed(disabled.QueryRow(ctx, deliverySignatureAdmission, args...), false)
	assertBoundary(disabled.QueryRow(ctx, deliverySignatureProof, args...), nil)
	finish(disabled)
	assertBoundary(mediaOwner.QueryRow(ctx, deliverySignatureProof, args...), &acked)

	t.Run("old outstanding cleanup blocks upgrade and cannot be reclaimed", func(t *testing.T) {
		root := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
		if root == "" {
			root = "../../migrations"
		}
		readMigration := func(stem, direction string) string {
			data, err := os.ReadFile(filepath.Join(root, "media", stem+"."+direction+".sql"))
			if err != nil {
				t.Fatal(err)
			}
			return string(data)
		}
		ddl := begin(db, pgx.ReadCommitted)
		defer func() { _ = ddl.Rollback(ctx) }()
		exec := func(tx pgx.Tx, query string, args ...any) {
			t.Helper()
			if _, err := tx.Exec(ctx, query, args...); err != nil {
				t.Fatal(err)
			}
		}
		// Rehearse Media12 against the schema it originally upgraded. Newer
		// Media migrations install guards on these same tables.
		const fence = "000012_private_delivery_evidence_write_fence"
		successors := []struct{ table, stem string }{
			{"media.bound_signature_restore_recovery_leases", "000018_bound_signature_restore_recovery_leases"},
			{"media.bound_signature_restore_recovery_requests", "000017_bound_signature_restore_recovery_authority"},
			{"media.bound_delivery_signature_restore_sessions", "000016_bound_delivery_signature_restore"},
			{"media.bound_delivery_signature_erasure_jobs", "000015_bound_delivery_signature_erasure"},
			{"media.delivery_signature_original_uploads", "000014_delivery_signature_original_storage"},
			{"media.unused_delivery_signature_erasure_jobs", "000013_unused_delivery_signature_erasure"},
		}
		var reversed []string
		for _, successor := range successors {
			var installed bool
			if err := ddl.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, successor.table).Scan(&installed); err != nil {
				t.Fatal(err)
			}
			if installed {
				exec(ddl, readMigration(successor.stem, "down"))
				reversed = append(reversed, successor.stem)
			}
		}
		exec(ddl, readMigration(fence, "down"))
		legacy := uuid.NewString()
		exec(ddl, assetSQL, legacy, tenant, rider, created, ready, expires, "DELIVERY_SIGNATURE", "DELETED", "DELETED", ready, task)
		exec(ddl, jobSQL, legacy, tenant, rider, ready)
		blocked, err := ddl.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, err = blocked.Exec(ctx, readMigration(fence, "up"))
		assertCode(err, "P4M01")
		finish(blocked)
		assertAllowed(ddl.QueryRow(ctx, `SELECT to_regclass('media.private_delivery_signature_reference_guard_installed') IS NULL`), true)
		exec(ddl, `UPDATE media.processing_jobs SET completed_at=$2 WHERE asset_id=$1`, legacy, ready)
		exec(ddl, readMigration(fence, "up"))
		for i := len(reversed) - 1; i >= 0; i-- {
			exec(ddl, readMigration(reversed[i], "up"))
		}
		if err := ddl.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		_, err = mediaRuntime.Exec(ctx, `UPDATE media.processing_jobs SET completed_at=NULL,lease_token=$2,lease_until=$3 WHERE asset_id=$1`, legacy, uuid.NewString(), time.Now().Add(time.Minute))
		assertCode(err, "P4M01")
		_, err = mediaRuntime.Exec(ctx, `DELETE FROM media.assets WHERE id=$1`, legacy)
		assertCode(err, "P4M01")
	})
}
