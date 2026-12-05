//go:build integration

package media_test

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
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

func (f *expiredErasureFixture) enableUnusedSignatureErasure() {
	f.registry.SetUnusedDeliverySignatureErasureEnabled(true)
	f.live.SetUnusedDeliverySignatureErasureEnabled(true)
}

func (f *expiredErasureFixture) signatureStatus(id, want string) {
	f.t.Helper()
	var status string
	err := f.admin.QueryRow(f.ctx, `SELECT media.unused_delivery_signature_erasure_status($1,'IN',$2)`, f.tenant, id).Scan(&status)
	if err != nil || status != want {
		f.t.Fatalf("signature status %q, expected %q: %v", status, want, err)
	}
}

func (f *expiredErasureFixture) closedDeliverySignature(subject, country string, used bool) media.Asset {
	f.t.Helper()
	task, order, photo, signature := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	created, expires, deliveredAt := f.now.Add(-72*time.Hour), f.now.Add(-71*time.Hour), f.now.Add(-69*time.Hour)
	readyAt := created.Add(time.Minute)
	asset := media.Asset{
		ID: signature, TenantID: f.tenant, Country: country, OwnerID: subject, ResourceID: task,
		ObjectKey: "tenants/" + f.tenant + "/owners/" + subject + "/media/" + signature,
		Purpose:   media.PurposeDeliverySignature, ContentType: "image/png", SizeBytes: 9, SHA256: strings.Repeat("a", 64),
		State: media.StateReady, CreatedAt: created, UploadExpiresAt: expires, ReadyAt: &readyAt, Version: 3,
	}
	f.exec(`INSERT INTO media.assets(id,tenant_id,country,owner_id,object_key,content_type,size_bytes,checksum_sha256,
		status,classification,created_at,updated_at,purpose,lifecycle_state,upload_expires_at,ready_at,version,resource_id)
		VALUES($1,$2,$3,$4,$5,'image/png',9,repeat('a',64),'READY','CONFIDENTIAL',$6,$7,
			'DELIVERY_SIGNATURE','READY',$8,$7,3,$9)`, signature, f.tenant, country, subject, asset.ObjectKey, created, readyAt, expires, task)
	f.exec(`INSERT INTO media.upload_sessions(id,asset_id,expires_at,created_at,completed_at) VALUES($1,$1,$2,$3,$4)`, signature, expires, created, readyAt)
	f.exec(`INSERT INTO fulfillment.policies(tenant_id,country,version,offer_ttl_seconds,location_ttl_seconds,chat_after_delivery_seconds,
		settlement_cooling_seconds,commission_basis_points,tax_basis_points,updated_at)
		VALUES($1,$2,'synthetic-signature-erasure',60,60,60,0,0,0,$3) ON CONFLICT (tenant_id,country) DO NOTHING`, f.tenant, country, deliveredAt)
	otp := sha256.Sum256([]byte(`"123456"`))
	currency := "INR"
	if country == "NG" {
		currency = "NGN"
	}
	f.exec(`INSERT INTO fulfillment.delivery_tasks(id,tenant_id,country,order_id,order_type,region_id,territory_id,zone_id,
		revision,status,assigned_rider_identity_id,pickup,dropoff,distance_meters,earning_minor,currency,accepted_at,picked_up_at,delivery_otp_digest,updated_at)
		VALUES($1,$2,$3,$4,'PRODUCT','region','territory','600001',3,'PICKED_UP',$5,
		'{"label":"Synthetic pickup"}','{"label":"Synthetic dropoff"}',500,3000,$8,$6,$6,$7,$6)`,
		task, f.tenant, country, order, subject, deliveredAt.Add(-time.Minute), otp[:], currency)
	f.exec(`INSERT INTO fulfillment.conversations(id,tenant_id,country,order_id,participant_identity_ids,expires_at,blocked)
		VALUES($1,$2,$3,$4,$5,$6,false)`, uuid.NewString(), f.tenant, country, order, []string{uuid.NewString(), subject}, deliveredAt.Add(time.Hour))
	integrationfixture.ReadyDeliveryPhoto(f.t, f.ctx, f.root, f.tenant, country, subject, task, photo, deliveredAt)
	runtime := integrationfixture.RuntimePool(f.t, f.ctx, f.root, "planext4u_fulfillment_runtime")
	service, err := fulfillment.NewPostgresService(runtime, func() time.Time { return deliveredAt })
	if err != nil {
		f.t.Fatal(err)
	}
	service.SetMediaValidator(deliverySignatureFixtureEvidence{asset: asset, photo: photo})
	completion := fulfillment.CompletionRequest{OTP: "123456", BlurredPhotoAssetID: photo}
	if used {
		completion.SignatureAssetID = signature
	}
	actor := fulfillment.Actor{TenantID: f.tenant, Country: country, Subject: subject, Roles: []string{"RIDER"}}
	delivery, replayed, err := service.CompleteDelivery(actor, "delivery-signature-"+uuid.NewString(), task, 3, completion)
	if err != nil || replayed || delivery.Status != "DELIVERED" {
		f.t.Fatalf("complete signature fixture status=%q replay=%v err=%v", delivery.Status, replayed, err)
	}
	deliveredAt = deliveredAt.Add(time.Minute)
	sink := deliverySignatureFixtureSink(func(_ context.Context, event fulfillment.DeliveryEvent) error {
		if event.TaskID != task || event.RiderID != subject || event.Country != country || event.SignatureAssetID != completion.SignatureAssetID {
			f.t.Fatal("delivery event did not match the fixture")
		}
		return nil
	})
	if count, err := service.ProcessDeliveryEvents(f.ctx, sink, 1); err != nil || count != 1 {
		f.t.Fatalf("acknowledge fixture count=%d err=%v", count, err)
	}
	return asset
}

type deliverySignatureFixtureEvidence struct {
	asset media.Asset
	photo string
}

func (v deliverySignatureFixtureEvidence) Validate(_ context.Context, tenant, country, owner, id string, purpose media.Purpose, resources ...string) error {
	if tenant != v.asset.TenantID || country != v.asset.Country || owner != v.asset.OwnerID || len(resources) != 1 || resources[0] != v.asset.ResourceID {
		return media.ErrNotFound
	}
	if purpose == media.PurposeDeliveryPhoto && id == v.photo || purpose == media.PurposeDeliverySignature && id == v.asset.ID {
		return nil
	}
	return media.ErrNotFound
}

type deliverySignatureFixtureSink func(context.Context, fulfillment.DeliveryEvent) error

func (f deliverySignatureFixtureSink) ApplyDelivery(ctx context.Context, event fulfillment.DeliveryEvent) error {
	return f(ctx, event)
}

func TestPostgresUnusedDeliverySignatureErasureChecksAuthorityAndRecovers(t *testing.T) {
	const databaseEnv = "UNUSED_DELIVERY_SIGNATURE_ERASURE_DATABASE_TEST_URL"
	if dsn := os.Getenv(databaseEnv); dsn != "" {
		target, err := url.Parse(dsn)
		if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") ||
			!strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("delivery signature erasure requires a disposable local authority database")
		}
	}
	f := newExpiredErasureFixture(t, databaseEnv)
	f.enableUnusedSignatureErasure()
	f.policy(0, 1)
	eligible := f.closedDeliverySignature(f.subject, "IN", false)
	retained := f.closedDeliverySignature(f.subject, "IN", true)
	otherCountry := f.closedDeliverySignature(f.subject, "NG", false)
	if err := f.registry.Ready(f.ctx); err != nil {
		t.Fatal(err)
	}

	tx, err := f.root.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	if _, err := tx.Exec(f.ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature:'||$1,0))`, eligible.ID); err != nil {
		t.Fatal(err)
	}
	contended := f.propose(erasurepolicy.EraseUnusedDeliverySignatures, f.subject, f.erasePayload(1))
	if _, err = f.ops.Approve(f.approver, contended.ID, contended.Revision); !errors.Is(err, adminops.ErrErasureExecutionBlocked) {
		t.Fatalf("source writer did not block admission: %v", err)
	}
	if err := tx.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}

	approved := f.apply(erasurepolicy.EraseUnusedDeliverySignatures, f.subject, f.erasePayload(1))
	f.signatureStatus(approved.ID, "QUEUED")
	if _, err = f.repo.Get(f.ctx, f.tenant, f.subject, eligible.ID); !errors.Is(err, media.ErrNotFound) {
		t.Fatal("approved unused signature remained visible")
	}
	for _, asset := range []media.Asset{retained, otherCountry} {
		got, err := f.repo.Get(f.ctx, asset.TenantID, asset.OwnerID, asset.ID)
		if err != nil || got.Version != 3 || got.State != media.StateReady {
			t.Fatalf("retained or out-of-scope signature was changed: %v", err)
		}
	}
	if _, err := f.root.Exec(f.ctx, `UPDATE media.upload_sessions SET completed_at=clock_timestamp() WHERE asset_id=$1`, eligible.ID); err == nil {
		t.Fatal("reserved upload evidence could be changed")
	}

	legacy, err := media.NewReadyIdentityDocumentErasureWorker(f.repo, privateMediaPurgeFixture(func(context.Context, media.Asset, time.Time) error {
		t.Fatal("identity worker reached a signature")
		return nil
	}), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := legacy.RunOnce(f.ctx); claimed || err != nil {
		t.Fatalf("legacy claim=%v err=%v", claimed, err)
	}

	calls := 0
	worker, err := media.NewUnusedDeliverySignatureErasureWorker(f.repo, privateMediaPurgeFixture(func(_ context.Context, got media.Asset, cutoff time.Time) error {
		calls++
		if got.ID != eligible.ID || got.ResourceID != eligible.ResourceID || got.ObjectKey != eligible.ObjectKey ||
			got.State != media.StateDeleted || got.Version != 4 || got.ReadyAt == nil ||
			!got.ReadyAt.Equal(*eligible.ReadyAt) || cutoff.Before(eligible.UploadExpiresAt) || cutoff.After(time.Now().Add(-23*time.Hour)) {
			t.Fatal("provider received different scope or cutoff")
		}
		if calls == 1 {
			return media.ErrDependency
		}
		return nil
	}), time.Second)
	if err != nil || worker.Ready(f.ctx) != nil {
		t.Fatalf("signature worker unavailable: %v", err)
	}
	if claimed, err := worker.RunOnce(f.ctx); !claimed || !errors.Is(err, media.ErrDependency) || calls != 1 {
		t.Fatalf("lost provider acknowledgment claim=%v calls=%d err=%v", claimed, calls, err)
	}
	f.signatureStatus(approved.ID, "RETRY")

	f.policy(1, 1)
	f.exec(`UPDATE media.unused_delivery_signature_erasure_jobs SET next_attempt_at=clock_timestamp() WHERE asset_id=$1`, eligible.ID)
	if claimed, err := worker.RunOnce(f.ctx); !claimed || err != nil || calls != 1 {
		t.Fatalf("superseded policy claim=%v calls=%d err=%v", claimed, calls, err)
	}
	f.signatureStatus(approved.ID, "BLOCKED")
	reapproval := f.apply(erasurepolicy.EraseUnusedDeliverySignatures, f.subject, f.erasePayload(2))
	if claimed, err := worker.RunOnce(f.ctx); !claimed || err != nil || calls != 2 {
		t.Fatalf("new approval claim=%v calls=%d err=%v", claimed, calls, err)
	}
	f.signatureStatus(approved.ID, "VERIFIED")
	f.signatureStatus(reapproval.ID, "VERIFIED")
	if claimed, err := worker.RunOnce(f.ctx); claimed || err != nil || calls != 2 {
		t.Fatalf("verified receipt replayed claim=%v calls=%d err=%v", claimed, calls, err)
	}
	if err := f.mediaMigration(f.ctx, 13, false); err == nil || !strings.Contains(err.Error(), "history prevents downgrade") {
		t.Fatalf("irreversible job history could be dropped: %v", err)
	}
}
