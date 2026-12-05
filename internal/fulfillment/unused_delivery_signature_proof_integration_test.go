//go:build integration

package fulfillment_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

const unusedSignatureProbe = `SELECT fulfillment.private_delivery_signature_unused_after($1,$2,$3,$4,$5)`

func TestPostgresPrivateDeliverySignatureUnusedClosedProof(t *testing.T) {
	const dsnVar = "PRIVATE_MEDIA_DELIVERY_SIGNATURE_PROOF_DATABASE_TEST_URL"
	if dsn := os.Getenv(dsnVar); dsn != "" {
		target, err := url.Parse(dsn)
		if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") ||
			!strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("delivery signature proof requires a disposable local authority database")
		}
	}
	ctx, root := integrationfixture.Database(t, dsnVar)
	runtime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_runtime")
	mediaOwner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_media_owner")
	mediaRuntime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_media_runtime")
	tenant, rider, task, order := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	asset, photo, shopper, vendor := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	foreignTenant, foreignTask, foreignRider := uuid.NewString(), uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond).Add(789 * time.Nanosecond)
	deliveryAt, acknowledgedAt := now, now.Add(time.Minute).Truncate(time.Microsecond)
	otp := sha256.Sum256([]byte(`"123456"`))
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO fulfillment.policies(tenant_id,country,version,offer_ttl_seconds,location_ttl_seconds,
		chat_after_delivery_seconds,settlement_cooling_seconds,commission_basis_points,tax_basis_points,updated_at)
		VALUES($1,'IN','synthetic-proof',60,60,60,0,0,0,$2)`, tenant, now)
	const insertTask = `INSERT INTO fulfillment.delivery_tasks(id,tenant_id,country,order_id,order_type,region_id,territory_id,
		zone_id,revision,status,assigned_rider_identity_id,pickup,dropoff,distance_meters,earning_minor,currency,
		accepted_at,picked_up_at,delivery_otp_digest,updated_at)
		VALUES($1,$2,$3,$4,'PRODUCT','region','territory','600001',3,'PICKED_UP',$5,
			'{"label":"Synthetic pickup"}','{"label":"Synthetic dropoff"}',500,3000,'INR',$6,$6,$7,$6)`
	exec(insertTask, task, tenant, "IN", order, rider, now.Add(-time.Minute), otp[:])
	exec(insertTask, foreignTask, foreignTenant, "NG", uuid.NewString(), foreignRider, now, otp[:])
	exec(`INSERT INTO fulfillment.conversations(id,tenant_id,country,order_id,participant_identity_ids,expires_at,blocked)
		VALUES($1,$2,'IN',$3,$4,$5,false)`, uuid.NewString(), tenant, order, []string{shopper, vendor, rider}, now.Add(time.Hour))
	integrationfixture.ReadyDeliveryPhoto(t, ctx, root, tenant, "IN", rider, task, photo, now)
	exec(`INSERT INTO media.assets(id,tenant_id,country,owner_id,object_key,content_type,size_bytes,checksum_sha256,
		status,classification,created_at,updated_at,purpose,lifecycle_state,upload_expires_at,ready_at,version,resource_id)
		VALUES($1,$2,'IN',$3,$4,'image/png',9,repeat('a',64),'READY','CONFIDENTIAL',$5,$5,
			'DELIVERY_SIGNATURE','READY',$6,$5,3,$7)`,
		asset, tenant, rider, "tenants/"+tenant+"/owners/"+rider+"/media/"+asset, now.Add(-time.Hour), now.Add(-time.Minute), task)

	args := []any{tenant, "IN", rider, task, asset}
	assertCutoff := func(t *testing.T, row pgx.Row, expected *time.Time) {
		t.Helper()
		var result *time.Time
		if err := row.Scan(&result); err != nil {
			t.Fatal(err)
		}
		if expected == nil {
			if result != nil {
				t.Fatalf("proof unexpectedly available at %v", result)
			}
			return
		}
		if result == nil || !result.Equal(*expected) {
			t.Fatalf("proof timestamp = %v, want %v", result, expected)
		}
	}
	assertCutoff(t, mediaOwner.QueryRow(ctx, unusedSignatureProbe, args...), nil)
	service, err := fulfillment.NewPostgresService(runtime, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	service.SetMediaValidator(signatureProofPhotoAuthority{tenant, rider, task, photo})
	actor := fulfillment.Actor{TenantID: tenant, Country: "IN", Subject: rider, Roles: []string{"RIDER"}}
	completion := fulfillment.CompletionRequest{OTP: "123456", BlurredPhotoAssetID: photo}
	delivered, replayed, err := service.CompleteDelivery(actor, "synthetic-signature-proof-delivery", task, 3, completion)
	if err != nil || replayed || delivered.Status != "DELIVERED" || delivered.Revision != 4 || delivered.PODSignatureID != "" {
		t.Fatalf("real completion did not create expected delivery: %v, replay=%t, status=%q", err, replayed, delivered.Status)
	}
	assertCutoff(t, mediaOwner.QueryRow(ctx, unusedSignatureProbe, args...), nil)
	now = acknowledgedAt
	count, err := service.ProcessDeliveryEvents(ctx, signatureProofEventSink(func(_ context.Context, event fulfillment.DeliveryEvent) error {
		if event.TenantID != tenant || event.Country != "IN" || event.TaskID != task || event.OrderID != order ||
			event.RiderID != rider || event.Revision != delivered.Revision || event.Status != "DELIVERED" ||
			event.PhotoAssetID != photo || event.SignatureAssetID != "" || !event.OccurredAt.Equal(deliveryAt) {
			t.Fatal("unexpected synthetic delivery event")
		}
		return nil
	}), 1)
	if err != nil || count != 1 {
		t.Fatalf("actual acknowledgment = %d, %v", count, err)
	}
	assertCutoff(t, mediaOwner.QueryRow(ctx, unusedSignatureProbe, args...), &acknowledgedAt)
	again, replayed, err := service.CompleteDelivery(actor, "synthetic-signature-proof-delivery", task, 3, completion)
	if err != nil || !replayed || again.Revision != delivered.Revision {
		t.Fatalf("read-only proof changed completion replay: %v, replay=%t", err, replayed)
	}

	t.Run("read-only and narrow role", func(t *testing.T) {
		for _, caller := range []interface {
			QueryRow(context.Context, string, ...any) pgx.Row
		}{runtime, mediaRuntime} {
			var result *time.Time
			var failure *pgconn.PgError
			if err := caller.QueryRow(ctx, unusedSignatureProbe, args...).Scan(&result); !errors.As(err, &failure) || failure.Code != "42501" {
				t.Fatalf("runtime should not execute owner proof, got %v", err)
			}
		}
		tx, err := mediaOwner.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		assertCutoff(t, tx.QueryRow(ctx, unusedSignatureProbe, args...), &acknowledgedAt)
		for _, wrong := range [][]any{
			{foreignTenant, "IN", rider, task, asset}, {tenant, "NG", rider, task, asset},
			{tenant, "IN", foreignRider, task, asset}, {tenant, "IN", rider, foreignTask, asset},
			{tenant, "IN", rider, task, nil}, {tenant, "IN", rider, task, uuid.Nil.String()},
			{tenant, "IN", rider, task, photo},
		} {
			assertCutoff(t, tx.QueryRow(ctx, unusedSignatureProbe, wrong...), nil)
		}
		stale, err := mediaOwner.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		defer stale.Rollback(ctx)
		assertCutoff(t, stale.QueryRow(ctx, unusedSignatureProbe, args...), nil)
	})

	const injectReplay = `INSERT INTO fulfillment.idempotency_records
		(tenant_id,country,subject_id,operation,idempotency_key,request_fingerprint,response_payload,created_at)
		VALUES($1,$2,$3,$4,'synthetic-restored-replay',repeat('0',64),$5::jsonb,now())`
	const injectOutbox = `INSERT INTO fulfillment.delivery_sync_outbox
		(id,tenant_id,country,task_id,task_revision,payload,next_attempt_at,created_at,completed_at)
		VALUES($1,$2,$3,$4,$5,$6::jsonb,now(),now(),$7)`
	for _, fixture := range []struct {
		name  string
		query string
		args  []any
	}{
		{"missing current acknowledgment", `DELETE FROM fulfillment.delivery_sync_outbox WHERE task_id=$1`, []any{task}},
		{"pending earlier event", injectOutbox, []any{uuid.NewString(), tenant, "IN", task, 2, `{}`, nil}},
		{"acknowledgment scope mismatch", `UPDATE fulfillment.delivery_sync_outbox SET country='NG' WHERE task_id=$1`, []any{task}},
		{"acknowledgment wrong rider", `UPDATE fulfillment.delivery_sync_outbox SET payload=jsonb_set(payload,'{rider_id}',to_jsonb($2::text)) WHERE task_id=$1`, []any{task, foreignRider}},
		{"acknowledgment wrong order", `UPDATE fulfillment.delivery_sync_outbox SET payload=jsonb_set(payload,'{order_id}',to_jsonb($2::text)) WHERE task_id=$1`, []any{task, uuid.NewString()}},
		{"acknowledgment wrong task", `UPDATE fulfillment.delivery_sync_outbox SET payload=jsonb_set(payload,'{task_id}',to_jsonb($2::text)) WHERE task_id=$1`, []any{task, foreignTask}},
		{"acknowledgment malformed revision", `UPDATE fulfillment.delivery_sync_outbox SET payload=jsonb_set(payload,'{revision}','"4"') WHERE task_id=$1`, []any{task}},
		{"acknowledgment invalid time", `UPDATE fulfillment.delivery_sync_outbox SET payload=jsonb_set(payload,'{occurred_at}','"infinity"') WHERE task_id=$1`, []any{task}},
		{"acknowledged historical signature", `UPDATE fulfillment.delivery_sync_outbox SET payload=jsonb_set(payload,'{signature_asset_id}',to_jsonb($2::text)) WHERE task_id=$1`, []any{task, uuid.NewString()}},
		{"malformed outbox locator", `UPDATE fulfillment.delivery_sync_outbox SET payload=jsonb_set(payload,'{signature_asset_id}','{}') WHERE task_id=$1`, []any{task}},
		{"live task signature", `UPDATE fulfillment.delivery_tasks SET pod_signature_asset_id=$2 WHERE id=$1`, []any{task, uuid.NewString()}},
		{"foreign live reference", `UPDATE fulfillment.delivery_tasks SET pod_signature_asset_id=$2 WHERE id=$1`, []any{foreignTask, asset}},
		{"foreign outbox photo locator", injectOutbox, []any{uuid.NewString(), foreignTenant, "NG", foreignTask, 4, `{"photo_asset_id":"` + asset + `"}`, now}},
		{"foreign replay with legacy locator", injectReplay, []any{foreignTenant, "NG", foreignRider, "synthetic-foreign-replay",
			`{"pod_signature_asset_id":"URN:UUID:` + strings.ToUpper(asset) + `"}`}},
		{"malformed relevant replay despite alternate task spelling", injectReplay, []any{tenant, "IN", rider,
			"task:DELIVERED:" + strings.ToUpper(task), `["malformed task replay"]`}},
		{"retained replay signature on exact task", `UPDATE fulfillment.idempotency_records
			SET response_payload=jsonb_set(response_payload,'{pod_signature_asset_id}',to_jsonb($2::text)) WHERE operation=$1`,
			[]any{"task:DELIVERED:" + task, uuid.NewString()}},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			tx, err := root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			// The read proof must also reject history that predates the
			// current write fences. Inject that history only in this
			// isolated root transaction and roll it back after the read.
			if _, err := tx.Exec(ctx, `DO $$ BEGIN
				IF to_regclass('fulfillment.private_delivery_signature_write_fence_installed') IS NOT NULL THEN
					ALTER TABLE fulfillment.delivery_tasks DISABLE TRIGGER private_delivery_task_write_fence;
					ALTER TABLE fulfillment.idempotency_records DISABLE TRIGGER private_delivery_replay_write_fence;
					ALTER TABLE fulfillment.delivery_sync_outbox DISABLE TRIGGER private_delivery_outbox_write_fence;
				END IF;
			END $$`); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, fixture.query, fixture.args...); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `SET LOCAL ROLE planext4u_media_owner`); err != nil {
				t.Fatal(err)
			}
			assertCutoff(t, tx.QueryRow(ctx, unusedSignatureProbe, args...), nil)
		})
	}
	assertCutoff(t, mediaOwner.QueryRow(ctx, unusedSignatureProbe, args...), &acknowledgedAt)

	t.Run("migration reverses without changing the retained source rows", func(t *testing.T) {
		const checkSource = `SELECT jsonb_build_array(
			(SELECT to_jsonb(d) FROM fulfillment.delivery_tasks d WHERE id=$1),
			(SELECT to_jsonb(e) FROM fulfillment.delivery_sync_outbox e WHERE task_id=$1),
			(SELECT to_jsonb(r) FROM fulfillment.idempotency_records r WHERE operation='task:DELIVERED:'||$1::text))::text`
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		var original, retained string
		if err := tx.QueryRow(ctx, checkSource, task).Scan(&original); err != nil {
			t.Fatal(err)
		}
		migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
		if migrationRoot == "" {
			migrationRoot = "../../migrations"
		}
		for _, file := range []string{
			"/media/000013_unused_delivery_signature_erasure.down.sql",
			"/media/000012_private_delivery_evidence_write_fence.down.sql",
			"/fulfillment/000029_delivery_signature_write_fence.down.sql",
			"/fulfillment/000028_unused_delivery_signature_proof.down.sql",
		} {
			down, err := os.ReadFile(migrationRoot + file)
			if os.IsNotExist(err) && !strings.Contains(file, "000028") {
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(ctx, string(down)); err != nil {
				t.Fatal(err)
			}
		}
		if err = tx.QueryRow(ctx, checkSource, task).Scan(&retained); err != nil || retained != original {
			t.Fatalf("reversal changed owner history: %v", err)
		}
		var removed bool
		if err = tx.QueryRow(ctx, `SELECT to_regprocedure(
			'fulfillment.private_delivery_signature_unused_after(uuid,text,uuid,uuid,uuid)') IS NULL`).Scan(&removed); err != nil || !removed {
			t.Fatalf("proof still present after reversal: %v", err)
		}
	})
}

type signatureProofPhotoAuthority struct{ tenant, rider, task, photo string }

func (authority signatureProofPhotoAuthority) Validate(_ context.Context, tenant, country, rider, id string, purpose media.Purpose, resources ...string) error {
	if tenant != authority.tenant || country != "IN" || rider != authority.rider || id != authority.photo ||
		purpose != media.PurposeDeliveryPhoto || len(resources) != 1 || resources[0] != authority.task {
		return media.ErrNotFound
	}
	return nil
}

type signatureProofEventSink func(context.Context, fulfillment.DeliveryEvent) error

func (sink signatureProofEventSink) ApplyDelivery(ctx context.Context, event fulfillment.DeliveryEvent) error {
	return sink(ctx, event)
}
