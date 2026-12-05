//go:build integration

package fulfillment_test

import (
	"context"
	"crypto/sha256"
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
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/deliverysync"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/order"
)

type unusedPhotoUncalledFood struct{ deliverysync.FoodOrders }

func TestPostgresUnusedReadyDeliveryPhotoTombstoneAdmission(t *testing.T) {
	const dsnVar = "PRIVATE_MEDIA_UNUSED_DELIVERY_PHOTO_DATABASE_TEST_URL"
	if dsn := os.Getenv(dsnVar); dsn != "" {
		target, err := url.Parse(dsn)
		if err != nil || target.Hostname() != "127.0.0.1" || !strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("requires a disposable local authority database")
		}
	}
	ctx, root := integrationfixture.Database(t, dsnVar)
	fulfillDB := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_runtime")
	orderDB := integrationfixture.RuntimePool(t, ctx, root, "planext4u_ordering_runtime")
	checkoutDB := integrationfixture.RuntimePool(t, ctx, root, "planext4u_commerce_runtime")
	mediaDB := integrationfixture.RuntimePool(t, ctx, root, "planext4u_media_owner")
	mediaRuntime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_media_runtime")

	paths := []string{"fulfillment/000043_unused_delivery_photo_proof", "ordering/000032_unused_delivery_photo_reference", "commerce/000030_unused_delivery_photo_replay", "admin/000012_unused_delivery_photo_tombstone_approval",
		"ordering/000033_unused_delivery_photo_tombstone_reference", "commerce/000031_unused_delivery_photo_tombstone_reference",
		"media/000021_unused_delivery_photo_tombstones", "media/000022_delivery_photo_storage", "media/000023_bound_delivery_photo_erasure", "media/000024_bound_delivery_photo_restore", "media/000025_bound_photo_restore_recovery"}
	migrate := func(tx pgx.Tx, name, direction string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join("../../migrations", name+"."+direction+".sql"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, string(raw)); err != nil {
			t.Fatalf("%s %s: %v", direction, name, err)
		}
	}
	rootExec := func(query string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	tenant, customer, vendor, rider, task, product := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	candidate, used, foreign := uuid.NewString(), uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	deliveredAt, acknowledgedAt := now, now.Add(time.Minute)
	otp := sha256.Sum256([]byte(`"123456"`))
	integrationfixture.ReadyDeliveryPhoto(t, ctx, root, tenant, "IN", rider, task, used, now)
	createReady := func(candidate string) {
		t.Helper()
		repository, err := media.NewPostgresRepository(mediaRuntime)
		if err != nil {
			t.Fatal(err)
		}
		var providerClock time.Time
		if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&providerClock); err != nil {
			t.Fatal(err)
		}
		raw := media.Asset{ID: candidate, TenantID: tenant, Country: "IN", OwnerID: rider, Purpose: media.PurposeDeliveryPhoto,
			ObjectKey: "tenants/" + tenant + "/owners/" + rider + "/media/" + candidate, ContentType: "image/png", SHA256: strings.Repeat("a", 64),
			SizeBytes: 9, State: media.StatePendingUpload, CreatedAt: providerClock.Add(-2 * time.Second),
			UploadExpiresAt: providerClock.Add(400 * time.Millisecond), Version: 1, ResourceID: task}
		if err := repository.Create(ctx, raw); err != nil {
			t.Fatal(err)
		}
		queued, err := repository.QueueProcessing(ctx, raw)
		if err != nil || queued.Version != 2 {
			t.Fatalf("queue normal photo: %v", err)
		}
		job, found, err := repository.ClaimProcessing(ctx)
		if err != nil || !found || job.AssetID != candidate {
			t.Fatalf("claim normal photo: %t %v", found, err)
		}
		if err := root.QueryRow(ctx, `SELECT created_at FROM media.processing_jobs WHERE asset_id=$1`, candidate).Scan(&providerClock); err != nil {
			t.Fatal(err)
		}
		if _, err := root.Exec(ctx, `SELECT pg_sleep(greatest(0,extract(epoch FROM $1::timestamptz-clock_timestamp()))+0.01)`, providerClock); err != nil {
			t.Fatal(err)
		}
		ready := queued
		ready.State, ready.Version = media.StateReady, 3
		ready.ProcessedAt, ready.ReadyAt = &providerClock, &providerClock
		ready.ObjectKey = raw.ObjectKey + "/" + media.PrivateProcessingVersion + "/" + raw.SHA256
		ready.PrivateProcessingVersion = media.PrivateProcessingVersion
		ready.SHA256 = strings.Repeat("b", 64)
		if err := repository.FinishProcessing(ctx, job, ready, 2, true); err != nil {
			t.Fatalf("finish restricted photo: %v", err)
		}
		// Test upload expiry admission on the database clock without waiting on a provider.
		if _, err := root.Exec(ctx, `SELECT pg_sleep(greatest(0,extract(epoch FROM greatest($1::timestamptz,completed_at)-clock_timestamp()))+0.05)
			FROM media.processing_jobs WHERE asset_id=$2`, raw.UploadExpiresAt, candidate); err != nil {
			t.Fatal(err)
		}
	}
	createReady(candidate)
	governedCandidate := uuid.NewString()
	createReady(governedCandidate)
	rootExec(`INSERT INTO fulfillment.policies(tenant_id,country,version,offer_ttl_seconds,location_ttl_seconds,
		chat_after_delivery_seconds,settlement_cooling_seconds,commission_basis_points,tax_basis_points,updated_at)
		VALUES($1,'IN','synthetic-proof',60,60,60,0,0,0,$2)`, tenant, now)
	rootExec(`INSERT INTO fulfillment.delivery_tasks(id,tenant_id,country,order_id,order_type,region_id,territory_id,zone_id,
		revision,status,assigned_rider_identity_id,pickup,dropoff,distance_meters,earning_minor,currency,accepted_at,picked_up_at,
		delivery_otp_digest,updated_at) VALUES($1,$2,'IN',$3,'PRODUCT','region','territory','600001',3,'PICKED_UP',$4,
		'{"label":"Synthetic pickup"}','{"label":"Synthetic dropoff"}',500,3000,'INR',$5,$5,$6,$5)`, task, tenant, product, rider, now.Add(-time.Minute), otp[:])
	rootExec(`INSERT INTO fulfillment.conversations(id,tenant_id,country,order_id,participant_identity_ids,expires_at,blocked)
		VALUES($1,$2,'IN',$3,$4,$5,false)`, uuid.NewString(), tenant, product, []string{customer, vendor, rider}, now.Add(time.Hour))
	state := order.Order{ID: product, Revision: 1, Status: order.StatusReadyForHandover, CreatedAt: now.Add(-time.Minute), UpdatedAt: now.Add(-time.Minute),
		Snapshot: order.CheckoutSnapshot{FulfillmentMode: "STANDARD", Lines: []order.LineSnapshot{{VendorID: vendor}},
			PaymentID: uuid.NewString(), ReservationID: uuid.NewString(), PaymentMethod: "RAZORPAY", Total: order.Money{AmountMinor: 10000, Currency: "INR"}}}
	rootExec(`INSERT INTO ordering.orders(id,tenant_id,country,customer_identity_id,revision,status,checkout_snapshot,allowed_actions,created_at,updated_at,state_snapshot)
		VALUES($1,$2,'IN',$3,1,'READY_FOR_HANDOVER',$4::jsonb,'{}',$5,$5,$6::jsonb)`, product, tenant, customer, state.Snapshot, state.CreatedAt, state)

	fs, err := fulfillment.NewPostgresService(fulfillDB, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	fs.SetMediaValidator(signatureProofPhotoAuthority{tenant, rider, task, used})
	osvc, err := order.NewPostgresService(orderDB, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	sink, err := deliverysync.New(osvc, unusedPhotoUncalledFood{}, func(context.Context, string, string, string) (string, error) {
		return "", errors.New("Product fixture cannot access Food")
	})
	if err != nil {
		t.Fatal(err)
	}
	actor := fulfillment.Actor{TenantID: tenant, Country: "IN", Subject: rider, Roles: []string{"RIDER"}}
	req := fulfillment.CompletionRequest{OTP: "123456", BlurredPhotoAssetID: used}
	delivered, replay, err := fs.CompleteDelivery(actor, "synthetic-photo-source-completion", task, 3, req)
	if err != nil || replay || delivered.Status != "DELIVERED" || !delivered.UpdatedAt.Equal(deliveredAt) {
		t.Fatalf("normal restricted completion: replay=%t status=%s err=%v", replay, delivered.Status, err)
	}

	const f = `SELECT fulfillment.lock_unused_delivery_photo_source($1,$2,$3,$4,$5,$6,$7,$8)`
	const o = `SELECT ordering.lock_unused_delivery_photo_source($1,$2,$3,$4,$5,$6)`
	fArgs := []any{tenant, "IN", rider, task, product, customer, used, candidate}
	oArgs := []any{tenant, "IN", customer, product, used, candidate}
	checkF := func(row pgx.Row, want bool) {
		t.Helper()
		var at *time.Time
		if err := row.Scan(&at); err != nil || (at != nil) != want || (want && !at.Equal(acknowledgedAt)) {
			t.Fatalf("Fulfillment proof available = %v, want %t: %v", at, want, err)
		}
	}
	checkO := func(row pgx.Row, want bool) {
		t.Helper()
		var result bool
		if err := row.Scan(&result); err != nil || result != want {
			t.Fatalf("Ordering proof = %t, want %t: %v", result, want, err)
		}
	}
	checkF(mediaDB.QueryRow(ctx, f, fArgs...), false)
	now = acknowledgedAt
	if processed, err := fs.ProcessDeliveryEvents(ctx, sink, 1); err != nil || processed != 1 {
		t.Fatalf("normal restricted sink/ack count=%d: %v", processed, err)
	}
	checkF(mediaDB.QueryRow(ctx, f, fArgs...), true)
	checkO(mediaDB.QueryRow(ctx, o, oArgs...), false)
	scope := order.Scope{TenantID: tenant, Country: "IN", CustomerID: customer}
	pending, err := osvc.Get(scope, product)
	if err != nil || pending.Status != order.StatusDeliveredPendingConfirmation {
		t.Fatalf("normal Product POD projection: %s %v", pending.Status, err)
	}
	done, replay, err := osvc.Transition(scope, "synthetic-product-confirmed", product, pending.Revision, order.StatusCompleted, "CUSTOMER", "")
	if err != nil || replay || done.Status != order.StatusCompleted {
		t.Fatalf("normal Product confirmation: %s %t %v", done.Status, replay, err)
	}
	checkO(mediaDB.QueryRow(ctx, o, oArgs...), true)
	_, replay, err = fs.CompleteDelivery(actor, "synthetic-photo-source-completion", task, 3, req)
	if err != nil || !replay {
		t.Fatalf("original replay changed: %t %v", replay, err)
	}

	stateErr := func(err error, code string) {
		t.Helper()
		var failure *pgconn.PgError
		if !errors.As(err, &failure) || failure.Code != code {
			t.Fatalf("wanted PostgreSQL state %s: %v", code, err)
		}
	}
	t.Run("owner-only scope and fresh reads", func(t *testing.T) {
		var found bool
		stateErr(orderDB.QueryRow(ctx, o, oArgs...).Scan(&found), "42501")
		stateErr(mediaRuntime.QueryRow(ctx, o, oArgs...).Scan(&found), "42501")
		stateErr(mediaRuntime.QueryRow(ctx, f, fArgs...).Scan(&found), "42501")
		for _, args := range [][]any{
			{foreign, "IN", rider, task, product, customer, used, candidate},
			{tenant, "NG", rider, task, product, customer, used, candidate},
			{tenant, "IN", foreign, task, product, customer, used, candidate},
			{tenant, "IN", rider, foreign, product, customer, used, candidate},
			{tenant, "IN", rider, task, foreign, customer, used, candidate},
			{tenant, "IN", rider, task, product, foreign, used, candidate},
			{tenant, "IN", rider, task, product, customer, used, used},
		} {
			checkF(mediaDB.QueryRow(ctx, f, args...), false)
		}
		for _, args := range [][]any{
			{foreign, "IN", customer, product, used, candidate},
			{tenant, "NG", customer, product, used, candidate},
			{tenant, "IN", foreign, product, used, candidate},
			{tenant, "IN", customer, foreign, used, candidate},
			{tenant, "IN", customer, product, used, used},
		} {
			checkO(mediaDB.QueryRow(ctx, o, args...), false)
		}
		stale, err := mediaDB.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		defer stale.Rollback(ctx)
		checkF(stale.QueryRow(ctx, f, fArgs...), false)
		checkO(stale.QueryRow(ctx, o, oArgs...), false)
	})

	const putOrderReplay = `INSERT INTO ordering.idempotency_records(tenant_id,country,customer_identity_id,idempotency_key,request_fingerprint,response_payload,created_at)
		VALUES($1,$2,$3,$4,repeat('0',64),$5::jsonb,now())`
	nested := map[string]any{"id": uuid.NewString(), "shipments": []any{map[string]any{"proof": map[string]any{"photo_asset_id": "URN:UUID:" + strings.ToUpper(candidate)}}}}
	badNested := map[string]any{"id": uuid.NewString(), "proof": map[string]any{"photo_asset_id": []any{candidate}}}
	t.Run("both race directions including old runtime and replica inserts", func(t *testing.T) {
		writer, err := orderDB.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Rollback(ctx)
		if _, err := writer.Exec(ctx, putOrderReplay, foreign, "NG", customer, uuid.NewString(), nested); err != nil {
			t.Fatal(err)
		}
		checkF(mediaDB.QueryRow(ctx, f, fArgs...), false)
		if err := writer.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		proof, err := mediaDB.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		defer proof.Rollback(ctx)
		checkF(proof.QueryRow(ctx, f, fArgs...), true)
		checkO(proof.QueryRow(ctx, o, oArgs...), true)
		_, err = fulfillDB.Exec(ctx, `UPDATE fulfillment.delivery_tasks SET updated_at=updated_at WHERE id=$1`, task)
		stateErr(err, "40001")
		_, err = orderDB.Exec(ctx, putOrderReplay, foreign, "NG", customer, uuid.NewString(), nested)
		stateErr(err, "40001")
		_, err = orderDB.Exec(ctx, putOrderReplay, foreign, "NG", customer, uuid.NewString(), badNested)
		stateErr(err, "40001")
		_, err = orderDB.Exec(ctx, putOrderReplay, tenant, "IN", customer, uuid.NewString(), map[string]any{"proof": map[string]any{"photo_asset_id": "malformed"}})
		stateErr(err, "40001")
		_, err = orderDB.Exec(ctx, `UPDATE ordering.delivery_proofs SET photo_asset_id=$2 WHERE order_id=$1`, product, candidate)
		stateErr(err, "40001")
		restore, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer restore.Rollback(ctx)
		if _, err := restore.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
			t.Fatal(err)
		}
		_, err = restore.Exec(ctx, putOrderReplay, foreign, "NG", customer, uuid.NewString(), nested)
		stateErr(err, "40001")
	})

	t.Run("each independent durable Ordering locus blocks", func(t *testing.T) {
		foreignOrder, foreignShipment := uuid.NewString(), uuid.NewString()
		rootExec(`INSERT INTO ordering.orders(id,tenant_id,country,customer_identity_id,revision,status,checkout_snapshot,
			allowed_actions,created_at,updated_at,state_snapshot) VALUES($1,$2,'NG',$3,1,'COMPLETED','{}','{}',now(),now(),'{}')`,
			foreignOrder, foreign, customer)
		defer rootExec(`DELETE FROM ordering.orders WHERE id=$1`, foreignOrder)
		for _, fixture := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO ordering.delivery_proofs(order_id,policy_version,photo_asset_id) VALUES($1,'legacy-proof',$2)`,
				[]any{foreignOrder, candidate}},
			{`UPDATE ordering.orders SET state_snapshot=$2 WHERE id=$1`, []any{foreignOrder, nested}},
			{`INSERT INTO ordering.shipments(id,order_id,tenant_id,country,customer_identity_id,vendor_identity_id,revision,
				status,state_snapshot,created_at,updated_at) VALUES($1,$2,$3,'NG',$4,$5,1,'COMPLETED',$6,now(),now())`,
				[]any{foreignShipment, foreignOrder, foreign, customer, vendor, badNested}},
		} {
			tx, err := orderDB.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if _, err := tx.Exec(ctx, fixture.query, fixture.args...); err != nil {
				t.Fatal(err)
			}
			checkO(mediaDB.QueryRow(ctx, o, oArgs...), false)
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			checkO(mediaDB.QueryRow(ctx, o, oArgs...), false)
			rootExec(`DELETE FROM ordering.delivery_proofs WHERE order_id=$1`, foreignOrder)
			rootExec(`UPDATE ordering.orders SET state_snapshot='{}' WHERE id=$1`, foreignOrder)
			rootExec(`DELETE FROM ordering.shipments WHERE id=$1`, foreignShipment)
			checkO(mediaDB.QueryRow(ctx, o, oArgs...), true)
		}
	})

	t.Run("incomplete proof and marker removal fail closed", func(t *testing.T) {
		for _, fixture := range []struct {
			query string
			args  []any
			fq    bool
		}{
			{`UPDATE fulfillment.delivery_sync_outbox SET completed_at=NULL WHERE task_id=$1`, []any{task}, true},
			{`ALTER TABLE fulfillment.delivery_tasks DISABLE TRIGGER private_delivery_task_write_fence`, nil, true},
			{`UPDATE ordering.orders SET checkout_snapshot=checkout_snapshot-'fulfillment_mode' WHERE id=$1`, []any{product}, false},
			{`ALTER TABLE ordering.shipments DISABLE TRIGGER private_delivery_photo_write_fence`, nil, false},
		} {
			tx, err := root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if _, err := tx.Exec(ctx, fixture.query, fixture.args...); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `SET LOCAL ROLE planext4u_media_owner`); err != nil {
				t.Fatal(err)
			}
			if fixture.fq {
				checkF(tx.QueryRow(ctx, f, fArgs...), false)
			} else {
				checkO(tx.QueryRow(ctx, o, oArgs...), false)
			}
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("committed historical and malformed copies block", func(t *testing.T) {
		for _, item := range []struct {
			tenant, country string
			payload         any
		}{
			{foreign, "NG", nested},
			{foreign, "NG", badNested},
			{foreign, "NG", map[string]any{"id": strings.ToUpper(product), "proof": []any{}}},
			{tenant, "IN", map[string]any{"id": product, "proof": map[string]any{"photo_asset_id": map[string]any{}}}},
			{tenant, "IN", map[string]any{"broken": "missing relevant replay association"}},
		} {
			key := uuid.NewString()
			rootExec(putOrderReplay, item.tenant, item.country, customer, key, item.payload)
			checkO(mediaDB.QueryRow(ctx, o, oArgs...), false)
			rootExec(`DELETE FROM ordering.idempotency_records WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND idempotency_key=$4`,
				item.tenant, item.country, customer, key)
		}
		checkO(mediaDB.QueryRow(ctx, o, oArgs...), true)
	})

	t.Run("Commerce owner composes with the held Fulfillment and Ordering asset fence", func(t *testing.T) {
		const probe = `SELECT commerce.lock_unused_delivery_photo_replay($1,$2,$3,$4,$5)`
		const put = `INSERT INTO commerce.checkout_commands(tenant_id,country,customer_identity_id,command_type,
			idempotency_key,request_fingerprint,response_payload,created_at)
			VALUES($1,$2,$3,$4,$5,repeat('a',64),$6::jsonb,now())`
		checkoutReplay := map[string]any{
			"order":       done,
			"quote":       map[string]any{"id": uuid.NewString()},
			"payment":     map[string]any{"id": done.Snapshot.PaymentID},
			"reservation": map[string]any{"id": done.Snapshot.ReservationID, "tenant_id": tenant, "country": "IN"},
		}
		if _, err := checkoutDB.Exec(ctx, put, tenant, "IN", customer, "PLACE", uuid.NewString(), checkoutReplay); err != nil {
			t.Fatal(err)
		}
		args := []any{tenant, "IN", customer, product, candidate}
		reference := map[string]any{"order": nested}
		// A different scoped, even mislabeled restored checkout command
		// can block an exact photo proof before its transaction commits.
		writer, err := checkoutDB.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Rollback(ctx)
		if _, err := writer.Exec(ctx, put, foreign, "NG", customer, "QUOTE", uuid.NewString(), reference); err != nil {
			t.Fatal(err)
		}
		checkF(mediaDB.QueryRow(ctx, f, fArgs...), false)
		if err := writer.Rollback(ctx); err != nil {
			t.Fatal(err)
		}

		proof, err := mediaDB.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		defer proof.Rollback(ctx)
		checkF(proof.QueryRow(ctx, f, fArgs...), true)
		checkO(proof.QueryRow(ctx, o, oArgs...), true)
		checkO(proof.QueryRow(ctx, probe, args...), true)
		_, err = checkoutDB.Exec(ctx, put, foreign, "NG", customer, "QUOTE", uuid.NewString(), reference)
		stateErr(err, "40001")
	})

	t.Run("reversal preserves actual completed order, outbox and replays", func(t *testing.T) {
		const source = `SELECT jsonb_build_array(
			(SELECT to_jsonb(d) FROM fulfillment.delivery_tasks d WHERE id=$1),
			(SELECT jsonb_agg(e ORDER BY task_revision) FROM fulfillment.delivery_sync_outbox e WHERE task_id=$1),
			(SELECT to_jsonb(o) FROM ordering.orders o WHERE id=$2),
			(SELECT to_jsonb(p) FROM ordering.delivery_proofs p WHERE order_id=$2),
			(SELECT jsonb_agg(r ORDER BY idempotency_key) FROM ordering.idempotency_records r WHERE response_payload->>'id'=$2::text),
			(SELECT jsonb_agg(c ORDER BY idempotency_key) FROM commerce.checkout_commands c WHERE response_payload #>> '{order,id}'=$2::text))::text`
		var before, after string
		if err := root.QueryRow(ctx, source, task, product).Scan(&before); err != nil {
			t.Fatal(err)
		}
		reverse, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer reverse.Rollback(ctx)
		for index := len(paths) - 1; index >= 0; index-- {
			migrate(reverse, paths[index], "down")
		}
		if err := reverse.QueryRow(ctx, source, task, product).Scan(&after); err != nil || before != after {
			t.Fatalf("reversal changed retained owner data: %v", err)
		}
	})

	t.Run("approved tombstone enforces current retention and all writer fences", func(t *testing.T) {
		ctx := ctx
		catalog, evidence, change := erasurepolicy.CatalogFingerprint(), uuid.NewString(),
			"change-"+strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
		requester, approver, correlation := uuid.NewString(), uuid.NewString(), uuid.NewString()
		rootExec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)
			VALUES($1,$2,'synthetic',$1,$3)`, rider, tenant, now.Add(-7*24*time.Hour))
		rootExec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)
			VALUES($1,$2,'SCHEDULED',$3,$4)`, uuid.NewString(), rider, now.Add(-5*24*time.Hour), now.Add(-3*24*time.Hour))
		registry := func(jurisdiction, kind, entity, subject, field string, revision int, active bool, terms any) {
			t.Helper()
			rootExec(`INSERT INTO configuration.erasure_registry_versions(tenant_id,jurisdiction,kind,entity_id,revision,
				active,subject_id,field_id,evidence_id,terms,change_id,fingerprint,action,issuing_country,requested_by,approved_by,created_at)
				VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::jsonb,$11,repeat('c',64),'SYNTHETIC','IN',$12,$13,$14)`,
				tenant, jurisdiction, kind, entity, revision, active, subject, field, evidence, terms, uuid.NewString(), requester, approver, now)
			rootExec(`INSERT INTO configuration.erasure_registry_heads(tenant_id,jurisdiction,kind,entity_id,revision)
				VALUES($1,$2,$3,$4,$5) ON CONFLICT (tenant_id,jurisdiction,kind,entity_id) DO UPDATE SET revision=excluded.revision`,
				tenant, jurisdiction, kind, entity, revision)
		}
		registry("IN", "EVIDENCE", evidence, "", "", 1, true, map[string]any{})
		policy := func(revision, days int) {
			registry("IN", "POLICY", "account-erasure", "", "", revision, true, map[string]any{
				"catalog_fingerprint": catalog, "rules": []any{map[string]any{"field_id": "media.private_assets",
					"trigger": "EFFECTIVE_ACCOUNT_DELETION", "decision": "ERASE", "retention_days": days}},
			})
		}
		approval := func(change string, revision int, asset string) {
			t.Helper()
			payload := map[string]any{"jurisdiction": "IN", "expected_revision": revision, "evidence_id": evidence,
				"task_id": task, "order_id": product, "customer_id": customer, "used_photo_id": used,
				"asset_id": asset, "expected_asset_revision": 3}
			command := map[string]any{"domain": "POLICY", "action": "RESERVE_UNUSED_DELIVERY_PHOTO_TOMBSTONE",
				"target_id": rider, "correlation_id": correlation, "payload": payload}
			rootExec(`INSERT INTO admin.changes(id,revision,tenant_id,country,command,risk,status,requested_by,approved_by,created_at,updated_at)
				VALUES($1,2,$2,'IN',$3::jsonb,'HIGH','EXECUTED',$4,$5,$6,$6)`, change, tenant, command, requester, approver, now)
			rootExec(`INSERT INTO admin.operation_events(tenant_id,country,actor_id,action,target_id,outcome,reason,correlation_id,created_at)
				VALUES($1,'IN',$2,'POLICY.RESERVE_UNUSED_DELIVERY_PHOTO_TOMBSTONE',$3,'SUCCEEDED','FOUR_EYES_APPROVED',$4,$5)`,
				tenant, approver, rider, correlation, now)
		}
		policy(1, 1)
		olderApproval := "change-" + strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
		approval(olderApproval, 1, candidate)
		approval(change, 2, candidate)
		const reserve = `SELECT media.reserve_unused_delivery_photo_tombstone($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`
		current := []any{tenant, "IN", rider, change, 2, evidence, catalog, task, product, customer, used, candidate, 3}
		status := func(row pgx.Row, want string) {
			t.Helper()
			var got string
			if err := row.Scan(&got); err != nil || got != want {
				t.Fatalf("admission=%q want=%q: %v", got, want, err)
			}
		}
		tooYoung := append([]any(nil), current...)
		tooYoung[3], tooYoung[4] = olderApproval, 1
		status(mediaDB.QueryRow(ctx, reserve, tooYoung...), "BLOCKED")
		policy(2, 0)
		var denied string
		stateErr(mediaRuntime.QueryRow(ctx, reserve, current...).Scan(&denied), "42501")
		adminRuntime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
		stateErr(adminRuntime.QueryRow(ctx, reserve, current...).Scan(&denied), "42501")
		for _, pair := range []struct {
			index int
			value any
		}{
			{1, "NG"}, {2, uuid.NewString()}, {5, uuid.NewString()}, {8, uuid.NewString()}, {9, uuid.NewString()}, {11, used}, {12, 4},
		} {
			wrong := append([]any(nil), current...)
			wrong[pair.index] = pair.value
			status(mediaDB.QueryRow(ctx, reserve, wrong...), "BLOCKED")
		}
		hold := uuid.NewString()
		registry("GLOBAL", "HOLD", hold, rider, "*", 1, true, map[string]any{})
		status(mediaDB.QueryRow(ctx, reserve, current...), "BLOCKED")
		registry("GLOBAL", "HOLD", hold, rider, "*", 2, false, map[string]any{})

		const replaySQL = `INSERT INTO commerce.checkout_commands(tenant_id,country,customer_identity_id,command_type,
			idempotency_key,request_fingerprint,response_payload,created_at)
			VALUES($1,$2,$3,'PLACE',$4,repeat('a',64),$5::jsonb,now())`
		locator := map[string]any{"order": nested}
		writer, err := checkoutDB.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Rollback(ctx)
		if _, err := writer.Exec(ctx, replaySQL, foreign, "NG", customer, uuid.NewString(), locator); err != nil {
			t.Fatal(err)
		}
		status(mediaDB.QueryRow(ctx, reserve, current...), "BLOCKED")
		if err := writer.Rollback(ctx); err != nil {
			t.Fatal(err)
		}

		staleReplica, err := root.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
		if err != nil {
			t.Fatal(err)
		}
		defer staleReplica.Rollback(ctx)
		if _, err := staleReplica.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
			t.Fatal(err)
		}
		var staleCount int
		if err := staleReplica.QueryRow(ctx, `SELECT count(*) FROM media.unused_delivery_photo_tombstones`).Scan(&staleCount); err != nil || staleCount != 0 {
			t.Fatalf("establish stale snapshot: %d %v", staleCount, err)
		}
		reservation, err := mediaDB.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer reservation.Rollback(ctx)
		status(reservation.QueryRow(ctx, reserve, current...), "PROVIDER_PROOF_REQUIRED")
		_, err = checkoutDB.Exec(ctx, replaySQL, foreign, "NG", customer, uuid.NewString(), locator)
		stateErr(err, "40001")
		if err = reservation.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		status(mediaDB.QueryRow(ctx, reserve, current...), "PROVIDER_PROOF_REQUIRED")
		_, err = staleReplica.Exec(ctx, replaySQL, foreign, "NG", customer, uuid.NewString(), locator)
		stateErr(err, "23514")
		if err = staleReplica.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := orderDB.Exec(ctx, `UPDATE ordering.delivery_proofs SET policy_version=policy_version WHERE order_id=$1`, product); err != nil {
			t.Fatalf("retained used photo replay changed: %v", err)
		}
		_, err = checkoutDB.Exec(ctx, replaySQL, foreign, "NG", customer, uuid.NewString(), locator)
		stateErr(err, "23514")
		_, err = orderDB.Exec(ctx, putOrderReplay, foreign, "NG", customer, uuid.NewString(), badNested)
		stateErr(err, "23514")
		_, err = fulfillDB.Exec(ctx, `UPDATE fulfillment.delivery_tasks SET pod_blurred_asset_id=$2 WHERE id=$1`, task, candidate)
		stateErr(err, "23514")
		_, err = mediaRuntime.Exec(ctx, `UPDATE media.upload_sessions SET completed_at=now() WHERE asset_id=$1`, candidate)
		stateErr(err, "P4M01")
		_, err = mediaRuntime.Exec(ctx, `UPDATE media.processing_jobs SET completed_at=NULL WHERE asset_id=$1`, candidate)
		stateErr(err, "P4M01")
		_, err = mediaRuntime.Exec(ctx, `UPDATE media.assets SET status='READY',lifecycle_state='READY' WHERE id=$1`, candidate)
		stateErr(err, "P4M01")
		_, err = mediaRuntime.Exec(ctx, `DELETE FROM media.assets WHERE id=$1`, candidate)
		stateErr(err, "P4M01")

		repo, err := media.NewPostgresRepository(mediaRuntime)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = repo.Get(ctx, tenant, rider, candidate); !errors.Is(err, media.ErrNotFound) {
			t.Fatalf("tombstoned read: %v", err)
		}
		if retained, err := repo.Get(ctx, tenant, rider, used); err != nil || retained.State != media.StateReady {
			t.Fatalf("used photo changed: %v", err)
		}
		if _, err := repo.QueueDeletion(ctx, tenant, rider, candidate); !errors.Is(err, media.ErrRetained) {
			t.Fatalf("ordinary deletion could attempt storage cleanup: %v", err)
		}
		if _, found, err := repo.ClaimProcessing(ctx); err != nil || found {
			t.Fatalf("provider cleanup became claimable: %t %v", found, err)
		}
		_, err = mediaDB.Exec(ctx, `DELETE FROM media.unused_delivery_photo_tombstones WHERE asset_id=$1`, candidate)
		stateErr(err, "P4M01")
		replica, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer replica.Rollback(ctx)
		if _, err = replica.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
			t.Fatal(err)
		}
		_, err = replica.Exec(ctx, replaySQL, foreign, "NG", customer, uuid.NewString(), locator)
		stateErr(err, "23514")
		if err = replica.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		registry("GLOBAL", "HOLD", hold, rider, "*", 3, true, map[string]any{})
		status(mediaDB.QueryRow(ctx, reserve, current...), "BLOCKED")

		t.Run("normal governed approval is atomic scoped and separately enabled", func(t *testing.T) {
			clock := func() time.Time { return time.Now().UTC() }
			actor := func() adminops.Principal {
				id := uuid.NewString()
				rootExec(`INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at)
					VALUES($1,'IN',$2,$3,1,clock_timestamp())`, tenant, id, []string{adminpolicy.SuperAdmin})
				return adminops.Principal{TenantID: tenant, Country: "IN", SubjectID: id,
					Roles: []string{adminpolicy.SuperAdmin}, AuthMethods: []string{"webauthn"}, AuthenticatedAt: clock()}
			}
			requester, approver := actor(), actor()
			policyService, err := adminpolicy.NewService(adminRuntime, clock)
			if err != nil {
				t.Fatal(err)
			}
			policyService.SetErasureRegistryEnabled(true)
			policyService.SetCountryErasureEnabled(false, true)
			policyService.SetUnusedDeliverySignatureErasureEnabled(true)
			registryService, err := erasurepolicy.NewService(adminRuntime)
			if err != nil {
				t.Fatal(err)
			}
			registryService.SetCountryErasureEnabled(false, true)
			fallback, err := adminops.NewPostgresDomainExecutor(adminRuntime, clock)
			if err != nil {
				t.Fatal(err)
			}
			executor, err := adminops.NewErasureExecutor(registryService, policyService, fallback, true, clock)
			if err != nil {
				t.Fatal(err)
			}
			operations, err := adminops.NewPostgresService(adminRuntime, clock, executor)
			if err != nil {
				t.Fatal(err)
			}
			operations.SetAuthorizer(policyService)
			cmd := adminops.Command{Domain: adminops.DomainPolicy, Action: erasurepolicy.ReserveUnusedDeliveryPhoto,
				TargetID: rider, CorrelationID: "photo-" + uuid.NewString(), Reason: "Synthetic India unused delivery photo retention review",
				Payload: map[string]any{"jurisdiction": "IN", "expected_revision": 2, "evidence_id": evidence,
					"task_id": task, "order_id": product, "customer_id": customer, "used_photo_id": used,
					"asset_id": governedCandidate, "expected_asset_revision": 3}}
			if _, err := operations.Submit(requester, cmd); !errors.Is(err, adminops.ErrForbidden) {
				t.Fatalf("signature flag granted photo reservation: %v", err)
			}
			policyService.SetUnusedDeliveryPhotoTombstoneEnabled(true)
			registryService.SetUnusedDeliveryPhotoTombstoneEnabled(true)
			if err := registryService.Ready(ctx); err != nil {
				t.Fatal("photo readiness", err)
			}
			pending, err := operations.Submit(requester, cmd)
			if err != nil || pending.Status != adminops.StatusPending || pending.Risk != adminops.RiskHigh {
				t.Fatalf("normal photo proposal: %s %s %v", pending.Status, pending.Risk, err)
			}
			if _, err := operations.Approve(requester, pending.ID, pending.Revision); !errors.Is(err, adminops.ErrFourEyesRequired) {
				t.Fatalf("self approval: %v", err)
			}
			stale := approver
			stale.AuthenticatedAt = clock().Add(-10 * time.Minute)
			if _, err := operations.Approve(stale, pending.ID, pending.Revision); !errors.Is(err, adminops.ErrFreshMFARequired) {
				t.Fatalf("stale MFA: %v", err)
			}
			if _, err := operations.Approve(approver, pending.ID, pending.Revision); !errors.Is(err, adminops.ErrErasureExecutionBlocked) {
				t.Fatalf("global hold did not block normal approval: %v", err)
			}
			assertUnchanged := func() {
				t.Helper()
				var untouched bool
				if err := root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM media.assets WHERE id=$1 AND status='READY' AND version=3)
					AND NOT EXISTS(SELECT 1 FROM media.unused_delivery_photo_tombstones WHERE asset_id=$1)
					AND EXISTS(SELECT 1 FROM admin.changes WHERE id=$2 AND status='PENDING_APPROVAL' AND revision=$3)
					AND NOT EXISTS(SELECT 1 FROM admin.operation_events WHERE correlation_id=$4 AND outcome='SUCCEEDED' AND reason='FOUR_EYES_APPROVED')`,
					governedCandidate, pending.ID, pending.Revision, cmd.CorrelationID).Scan(&untouched); err != nil || !untouched {
					t.Fatalf("failed approval leaked a partial effect: %t %v", untouched, err)
				}
			}
			assertUnchanged()
			registry("GLOBAL", "HOLD", hold, rider, "*", 4, false, map[string]any{})
			rootExec(`UPDATE configuration.admin_role_bindings SET roles=$2,revision=revision+1 WHERE subject_id=$1`, requester.SubjectID, []string{adminpolicy.Viewer})
			if _, err := operations.Approve(approver, pending.ID, pending.Revision); !errors.Is(err, adminops.ErrForbidden) {
				t.Fatalf("withdrawn requester retained authority: %v", err)
			}
			assertUnchanged()
			rootExec(`UPDATE configuration.admin_role_bindings SET roles=$2,revision=revision+1 WHERE subject_id=$1`, requester.SubjectID, []string{adminpolicy.SuperAdmin})
			rootExec(`ALTER TABLE commerce.checkout_commands DISABLE TRIGGER reject_tombstoned_delivery_photo_references`)
			if err := registryService.Ready(ctx); !errors.Is(err, erasurepolicy.ErrForbidden) {
				t.Fatalf("missing fence readiness: %v", err)
			}
			if _, err := operations.Approve(approver, pending.ID, pending.Revision); !errors.Is(err, adminops.ErrErasureExecutionBlocked) {
				t.Fatalf("missing checkout fence admitted normal approval: %v", err)
			}
			assertUnchanged()
			rootExec(`ALTER TABLE commerce.checkout_commands ENABLE ALWAYS TRIGGER reject_tombstoned_delivery_photo_references`)
			accepted, err := operations.Approve(approver, pending.ID, pending.Revision)
			if err != nil || accepted.Status != adminops.StatusExecuted || accepted.Revision != pending.Revision+1 {
				t.Fatalf("normal photo approval: %s %d %v", accepted.Status, accepted.Revision, err)
			}
			if replay, err := operations.Approve(approver, pending.ID, pending.Revision); err != nil || replay.ID != accepted.ID || replay.Revision != accepted.Revision {
				t.Fatalf("lost response recovery: %+v %v", replay, err)
			}
			var exact bool
			if err := root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM media.assets a JOIN media.unused_delivery_photo_tombstones t ON t.asset_id=a.id
				WHERE a.id=$1 AND a.status='DELETED' AND a.version=4 AND t.change_id=$2)
				AND (SELECT count(*) FROM admin.operation_events WHERE correlation_id=$3 AND outcome='SUCCEEDED' AND reason='FOUR_EYES_APPROVED')=1`,
				governedCandidate, accepted.ID, cmd.CorrelationID).Scan(&exact); err != nil || !exact {
				t.Fatalf("exact atomic owner/audit receipt: %t %v", exact, err)
			}
			policyService.SetUnusedDeliveryPhotoTombstoneEnabled(false)
			registryService.SetUnusedDeliveryPhotoTombstoneEnabled(false)
			readScope := erasurepolicy.Scope{TenantID: tenant, IssuingCountry: "IN"}
			readGuard := func(ctx context.Context, tx pgx.Tx) error {
				return policyService.AuthorizeCountryErasureStatus(ctx, tx, approver)
			}
			if got, err := registryService.UnusedDeliveryPhotoTombstoneStatus(ctx, readScope, accepted.ID, readGuard); err != nil || got != "PROVIDER_PROOF_REQUIRED" {
				t.Fatalf("paused redacted status: %q %v", got, err)
			}
			if _, err := registryService.UnusedDeliveryPhotoTombstoneStatus(ctx, erasurepolicy.Scope{TenantID: uuid.NewString(), IssuingCountry: "IN"}, accepted.ID, func(context.Context, pgx.Tx) error { return nil }); !errors.Is(err, erasurepolicy.ErrJobNotFound) {
				t.Fatalf("foreign tenant receipt disclosed: %v", err)
			}
		})

		// These three migrations own the retained tombstone/reference history.
		// A later empty storage namespace may legitimately roll back on its own.
		for _, path := range []string{"ordering/000033_unused_delivery_photo_tombstone_reference", "commerce/000031_unused_delivery_photo_tombstone_reference", "media/000021_unused_delivery_photo_tombstones"} {
			raw, err := os.ReadFile(filepath.Join("../../migrations", path+".down.sql"))
			if err != nil {
				t.Fatal(err)
			}
			reverse, err := root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			_, downErr := reverse.Exec(ctx, string(raw))
			if rollbackErr := reverse.Rollback(ctx); rollbackErr != nil {
				t.Fatal(rollbackErr)
			}
			stateErr(downErr, "P4M01")
		}
	})
	t.Run("bound two-object erasure and protected recovery", func(t *testing.T) {
		qualifyBoundPhotoWorker(t, ctx, root, tenant, rider, task, product, customer, used)
	})
}
