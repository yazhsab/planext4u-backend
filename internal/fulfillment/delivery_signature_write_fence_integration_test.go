//go:build integration

package fulfillment_test

import (
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

func TestPostgresDeliverySignatureWriteFenceProtectsEveryReferenceAndAssociation(t *testing.T) {
	const dsnVar = "PRIVATE_MEDIA_DELIVERY_SIGNATURE_FENCE_DATABASE_TEST_URL"
	if dsn := os.Getenv(dsnVar); dsn != "" {
		target, err := url.Parse(dsn)
		if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") ||
			!strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("delivery signature fence requires a disposable local authority database")
		}
	}
	ctx, root := integrationfixture.Database(t, dsnVar)
	fulfillment := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_runtime")
	mediaOwner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_media_owner")
	tenant, rider, task, other := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	signature, removed, photo := uuid.NewString(), uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	assertState := func(t *testing.T, err error, code string) {
		t.Helper()
		var failure *pgconn.PgError
		if !errors.As(err, &failure) || failure.Code != code {
			t.Fatalf("wanted PostgreSQL state %s: %v", code, err)
		}
	}
	const seedTask = `INSERT INTO fulfillment.delivery_tasks(id,tenant_id,country,order_id,order_type,region_id,territory_id,
		zone_id,revision,status,assigned_rider_identity_id,pickup,dropoff,distance_meters,earning_minor,currency,delivery_otp_digest,updated_at)
		VALUES($1,$2,'IN',$3,'PRODUCT','region','territory','600001',1,'PICKED_UP',$4,
			'{"label":"Synthetic pickup"}','{"label":"Synthetic dropoff"}',100,100,'INR',decode(repeat('0',64),'hex'),$5)`
	exec(seedTask, task, tenant, uuid.NewString(), rider, now)
	exec(seedTask, other, tenant, uuid.NewString(), rider, now)
	for _, id := range []string{signature, removed} {
		exec(`INSERT INTO media.assets(id,tenant_id,country,owner_id,object_key,content_type,size_bytes,checksum_sha256,
			status,classification,created_at,updated_at,purpose,lifecycle_state,upload_expires_at,ready_at,version,resource_id)
			VALUES($1,$2,'IN',$3,$4,'image/png',9,repeat('a',64),'READY','CONFIDENTIAL',$5,$5,
				'DELIVERY_SIGNATURE','READY',$6,$5,3,$7)`,
			id, tenant, rider, "tenants/"+tenant+"/owners/"+rider+"/media/"+id, now, now.Add(time.Minute), task)
	}
	integrationfixture.ReadyDeliveryPhoto(t, ctx, root, tenant, "IN", rider, task, photo, now)

	const writeTask = `UPDATE fulfillment.delivery_tasks SET pod_signature_asset_id=$2,pod_blurred_asset_id=$3 WHERE id=$1`
	const writeReplay = `INSERT INTO fulfillment.idempotency_records(tenant_id,country,subject_id,operation,
		idempotency_key,request_fingerprint,response_payload,created_at)
		VALUES($1,$2,$3,$4,$5,repeat('0',64),$6::jsonb,$7)`
	const writeOutbox = `INSERT INTO fulfillment.delivery_sync_outbox
		(id,tenant_id,country,task_id,task_revision,payload,next_attempt_at,created_at)
		VALUES($1,$2,$3,$4,1,$5::jsonb,$6,$6)`
	replay := func(scope, actor string, fields map[string]any) []any {
		payload := map[string]any{"id": scope, "assigned_rider_id": actor}
		for name, value := range fields {
			payload[name] = value
		}
		return []any{tenant, "IN", rider, "task:DELIVERED:" + scope, uuid.NewString(), payload, now}
	}
	outbox := func(scope, actor string, fields map[string]any) []any {
		payload := map[string]any{"task_id": scope, "rider_id": actor, "tenant_id": tenant, "country": "IN"}
		for name, value := range fields {
			payload[name] = value
		}
		return []any{uuid.NewString(), tenant, "IN", scope, payload, now}
	}
	lock := func(t *testing.T, tx pgx.Tx, namespace, id string, want bool) {
		t.Helper()
		var held bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1,0))`, namespace+id).Scan(&held); err != nil || held != want {
			t.Fatalf("exclusive lock = %t, wanted %t: %v", held, want, err)
		}
	}
	const taskLock = "media-private-delivery-signature-task:"
	const assetLock = "media-private-delivery-signature:"

	t.Run("old runtime's legitimate references hold both locks", func(t *testing.T) {
		for _, candidate := range []struct {
			query string
			args  []any
		}{
			{writeTask, []any{task, signature, photo}},
			{writeReplay, replay(task, rider, map[string]any{
				"pod_signature_asset_id": "URN:UUID:" + strings.ToUpper(signature), "pod_blurred_asset_id": photo,
			})},
			{writeOutbox, outbox(task, rider, map[string]any{"signature_asset_id": signature, "photo_asset_id": photo})},
		} {
			writer, err := fulfillment.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Rollback(ctx)
			if _, err := writer.Exec(ctx, candidate.query, candidate.args...); err != nil {
				t.Fatal(err)
			}
			proof, err := mediaOwner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer proof.Rollback(ctx)
			lock(t, proof, taskLock, task, false)
			lock(t, proof, assetLock, signature, false)
			lock(t, proof, assetLock, photo, false)
			if err = proof.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if err = writer.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("exclusive task and asset fence refuses writes and restore", func(t *testing.T) {
		proof, err := mediaOwner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer proof.Rollback(ctx)
		lock(t, proof, taskLock, task, true)
		lock(t, proof, assetLock, signature, true)
		_, err = fulfillment.Exec(ctx, `UPDATE fulfillment.delivery_tasks SET status='ASSIGNED' WHERE id=$1`, task)
		assertState(t, err, "40001")
		_, err = fulfillment.Exec(ctx, writeReplay, replay(task, rider, nil)...)
		assertState(t, err, "40001")
		_, err = fulfillment.Exec(ctx, writeOutbox, outbox(task, rider, nil)...)
		assertState(t, err, "40001")
		_, err = fulfillment.Exec(ctx, writeTask, other, nil, signature)
		assertState(t, err, "40001")
		_, err = fulfillment.Exec(ctx, writeReplay, replay(other, rider, map[string]any{"pod_blurred_asset_id": signature})...)
		assertState(t, err, "40001")
		_, err = fulfillment.Exec(ctx, writeOutbox, outbox(other, rider, map[string]any{"photo_asset_id": signature})...)
		assertState(t, err, "40001")
		restore, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer restore.Rollback(ctx)
		if _, err := restore.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
			t.Fatal(err)
		}
		_, err = restore.Exec(ctx, writeTask, other, signature, nil)
		assertState(t, err, "40001")
	})

	t.Run("changing proof metadata locks previous and proposed associations", func(t *testing.T) {
		// Model a restored row whose operation and payload associate it
		// with different tasks. Both must be fenced even without a locator.
		args := replay(other, rider, nil)
		args[3] = "task:DELIVERED:" + task
		exec(writeReplay, args...)
		event := outbox(other, rider, map[string]any{"task_id": task})
		exec(writeOutbox, event...)
		for _, id := range []string{task, other} {
			proof, err := mediaOwner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer proof.Rollback(ctx)
			lock(t, proof, taskLock, id, true)
			_, err = fulfillment.Exec(ctx, `UPDATE fulfillment.idempotency_records
				SET operation='synthetic-detached',response_payload='{}' WHERE idempotency_key=$1`, args[4])
			assertState(t, err, "40001")
			_, err = fulfillment.Exec(ctx, `UPDATE fulfillment.delivery_sync_outbox SET completed_at=$2 WHERE id=$1`, event[0], now)
			assertState(t, err, "40001")
			if err = proof.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("wrong media role, owner, task, and malformed evidence are denied", func(t *testing.T) {
		for _, candidate := range []struct {
			query string
			args  []any
		}{
			{writeTask, []any{other, signature, nil}},
			{writeTask, []any{task, photo, nil}},
			{writeTask, []any{task, nil, signature}},
			{writeTask, []any{task, uuid.NewString(), nil}},
			{writeReplay, replay(task, uuid.NewString(), map[string]any{"pod_signature_asset_id": signature})},
			{writeReplay, replay(task, rider, map[string]any{"pod_signature_asset_id": map[string]any{}})},
			{writeOutbox, outbox(task, rider, map[string]any{"photo_asset_id": signature})},
			{writeOutbox, outbox(task, rider, map[string]any{"signature_asset_id": nil})},
		} {
			_, err := fulfillment.Exec(ctx, candidate.query, candidate.args...)
			assertState(t, err, "23514")
		}
	})

	t.Run("a retained reference cannot be assigned to another replay principal", func(t *testing.T) {
		writer, err := fulfillment.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Rollback(ctx)
		known := replay(task, rider, map[string]any{"pod_signature_asset_id": signature})
		if _, err = writer.Exec(ctx, writeReplay, known...); err != nil {
			t.Fatal(err)
		}
		_, err = writer.Exec(ctx, `UPDATE fulfillment.idempotency_records SET subject_id=$2
			WHERE idempotency_key=$1`, known[4], uuid.NewString())
		assertState(t, err, "23514")
	})

	t.Run("ordered-install compatibility still holds exact advisory keys", func(t *testing.T) {
		writer, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Rollback(ctx)
		if _, err = writer.Exec(ctx, `ALTER VIEW media.private_delivery_signature_reference_guard_installed
			RENAME TO synthetic_media_signature_guard_not_installed`); err != nil {
			t.Fatal(err)
		}
		if _, err = writer.Exec(ctx, `SET LOCAL ROLE planext4u_fulfillment_runtime`); err != nil {
			t.Fatal(err)
		}
		legacy := uuid.NewString()
		if _, err = writer.Exec(ctx, writeTask, task, legacy, nil); err != nil {
			t.Fatal(err)
		}
		proof, err := mediaOwner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer proof.Rollback(ctx)
		lock(t, proof, taskLock, task, false)
		lock(t, proof, assetLock, legacy, false)
	})

	t.Run("installed but disabled Media guard denies new references", func(t *testing.T) {
		writer, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Rollback(ctx)
		if _, err = writer.Exec(ctx, `ALTER TABLE media.assets DISABLE TRIGGER protect_ready_delivery_signature_asset`); err != nil {
			t.Fatal(err)
		}
		if _, err = writer.Exec(ctx, `SET LOCAL ROLE planext4u_fulfillment_runtime`); err != nil {
			t.Fatal(err)
		}
		_, err = writer.Exec(ctx, writeTask, task, signature, nil)
		assertState(t, err, "23514")
	})

	t.Run("stale serializable writer cannot restore a tombstoned asset", func(t *testing.T) {
		stale, err := fulfillment.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
		if err != nil {
			t.Fatal(err)
		}
		defer stale.Rollback(ctx)
		// Establish the old snapshot without locking the media table. The
		// only future-tombstone simulation uses this disposable database.
		if _, err = stale.Exec(ctx, `SELECT count(*) FROM fulfillment.delivery_tasks`); err != nil {
			t.Fatal(err)
		}
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err = tx.Exec(ctx, `ALTER TABLE media.assets DISABLE TRIGGER protect_ready_delivery_signature_asset`); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `UPDATE media.assets SET status='DELETED',lifecycle_state='DELETED',version=4 WHERE id=$1`, removed); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `ALTER TABLE media.assets ENABLE ALWAYS TRIGGER protect_ready_delivery_signature_asset`); err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		_, err = stale.Exec(ctx, writeReplay, replay(task, rider, map[string]any{"pod_signature_asset_id": removed})...)
		assertState(t, err, "23514")
		_, err = fulfillment.Exec(ctx, writeTask, task, removed, nil)
		assertState(t, err, "23514")
	})

	t.Run("retained reference acknowledgment and marker behavior", func(t *testing.T) {
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		// Restore a pre-fence event whose Media bytes were previously lost.
		// Acknowledging unchanged history remains legal; a new binding does not.
		if _, err = tx.Exec(ctx, `ALTER TABLE fulfillment.delivery_sync_outbox DISABLE TRIGGER private_delivery_outbox_write_fence`); err != nil {
			t.Fatal(err)
		}
		var installed bool
		if err = tx.QueryRow(ctx, `SELECT installed FROM fulfillment.private_delivery_signature_write_fence_installed`).Scan(&installed); err != nil || installed {
			t.Fatalf("marker reported incomplete triggers as installed: %t %v", installed, err)
		}
		event := outbox(task, rider, map[string]any{"signature_asset_id": removed})
		if _, err = tx.Exec(ctx, writeOutbox, event...); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `ALTER TABLE fulfillment.delivery_sync_outbox ENABLE ALWAYS TRIGGER private_delivery_outbox_write_fence`); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `SET LOCAL ROLE planext4u_fulfillment_runtime`); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `UPDATE fulfillment.delivery_sync_outbox SET completed_at=$2 WHERE id=$1`, event[0], now); err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(ctx, `UPDATE fulfillment.delivery_sync_outbox SET payload=jsonb_set(payload,'{rider_id}',to_jsonb($2::text)) WHERE id=$1`,
			event[0], uuid.NewString())
		assertState(t, err, "23514")
	})
}
