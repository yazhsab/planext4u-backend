//go:build integration

package fulfillment_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

type boundPhotoTestPurger struct {
	run func(context.Context, media.Asset, mediaerasurejournal.Lookup, string, time.Time) (string, error)
}

func (p boundPhotoTestPurger) PurgePhotoBundle(ctx context.Context, a media.Asset, l mediaerasurejournal.Lookup, d string, c time.Time) (string, error) {
	return p.run(ctx, a, l, d, c)
}

type boundPhotoTestProtector struct {
	authority    *mediaerasurejournal.ProtectionAuthority
	failPending  bool
	failVerified bool
}

func (p *boundPhotoTestProtector) ProtectReceipt(ctx context.Context, journal, descriptor string, l mediaerasurejournal.Lookup, pending, verified string) error {
	if verified == "" && p.failPending {
		p.failPending = false
		return media.ErrDependency
	}
	if verified != "" && p.failVerified {
		p.failVerified = false
		return media.ErrDependency
	}
	return p.authority.ProtectReceipt(ctx, journal, descriptor, l, pending, verified)
}

// Runs after the actual restricted Product delivery, outbox acknowledgment and
// customer confirmation in the parent gate. Only provider observations are
// synthetic here; upload, logical reservation and physical owner authority use
// their production SQL functions and restricted roles.
func qualifyBoundPhotoWorker(t *testing.T, ctx context.Context, root *pgxpool.Pool, tenant, rider, task, product, customer, used string) {
	t.Helper()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	changeID := func() string { return "change-" + strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "") }
	binding := media.DeliveryPhotoStorageBinding{GenerationID: uuid.New(), TenantID: uuid.MustParse(tenant), Country: "IN", Partition: "aws", AccountID: "123456789012", Region: "ap-south-1",
		OriginalBucket: "p4u-bound-photo-original", ProcessedBucket: "p4u-bound-photo-processed", KeyPrefix: "tenants/" + tenant + "/owners/", UploadRoleARN: "arn:aws:iam::123456789012:role/photo-upload", ProcessorRoleARN: "arn:aws:iam::123456789012:role/photo-process", ErasureRoleARN: "arn:aws:iam::123456789012:role/photo-erasure"}
	fingerprint, err := binding.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	asset, reservation, physical := uuid.NewString(), changeID(), changeID()
	requester, approver, evidence := uuid.NewString(), uuid.NewString(), uuid.NewString()
	const descriptor = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	journalID := uuid.New()
	exec(`INSERT INTO media.delivery_photo_storage_namespaces(id,tenant_id,country,descriptor_sha256,provisioned_at) VALUES($1,$2,'IN',$3,clock_timestamp()-interval '5 minutes')`, binding.GenerationID, tenant, fingerprint)
	exec(`INSERT INTO media.bound_delivery_photo_erasure_namespaces(namespace_id,journal_namespace_id,journal_descriptor_sha256,enabled)VALUES($1,$2,$3,true)`, binding.GenerationID, journalID, descriptor)
	app := integrationfixture.RuntimePool(t, ctx, root, "planext4u_media_runtime")
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	owner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_media_owner")
	runtime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_media_bound_photo_erasure_runtime")
	args := []any{tenant, "IN", rider, task, asset, binding.GenerationID, fingerprint}
	assertTrue := func(row pgx.Row) {
		t.Helper()
		var ok bool
		if err := row.Scan(&ok); err != nil || !ok {
			t.Fatalf("bound photo command=%t: %v", ok, err)
		}
	}
	var now time.Time
	if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	expires := now.Add(time.Second)
	assertTrue(app.QueryRow(ctx, `SELECT media.create_delivery_photo_upload($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, append(args, "image/png", strings.Repeat("a", 64), 9, now.Add(-time.Minute), expires)...))
	assertTrue(app.QueryRow(ctx, `SELECT media.queue_delivery_photo_upload($1,$2,$3,$4,$5,$6,$7,$8)`, append(args, "original-bound-photo-version")...))
	repo, err := media.NewPostgresRepository(app)
	if err != nil {
		t.Fatal(err)
	}
	var job media.ProcessingJob
	for limit := time.Now().Add(time.Second); ; {
		var found bool
		job, found, err = repo.ClaimProcessing(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if found {
			break
		}
		if time.Now().After(limit) {
			t.Fatal("photo job not claimable")
		}
		time.Sleep(10 * time.Millisecond)
	}
	assertTrue(app.QueryRow(ctx, `SELECT media.finish_delivery_photo_upload($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`, append(args, job.Token, "original-bound-photo-version", "derived-bound-photo-version", strings.Repeat("b", 64), "image/png", 9)...))
	if _, err := root.Exec(ctx, `SELECT pg_sleep(greatest(0,extract(epoch FROM $1::timestamptz-clock_timestamp()))+1.05)`, expires); err != nil {
		t.Fatal(err)
	}
	backup := capturePhotoRestoreBackup(t, ctx, root)
	catalog := erasurepolicy.CatalogFingerprint()
	registry := func(kind, entity string, revision int, terms any) {
		t.Helper()
		exec(`INSERT INTO configuration.erasure_registry_versions(tenant_id,jurisdiction,kind,entity_id,revision,active,subject_id,field_id,evidence_id,terms,change_id,fingerprint,action,issuing_country,requested_by,approved_by,created_at)
   VALUES($1,'IN',$2,$3,$4,true,'','',$5,$6::jsonb,$7,repeat('c',64),'SYNTHETIC','IN',$8,$9,clock_timestamp())`, tenant, kind, entity, revision, evidence, terms, uuid.NewString(), requester, approver)
		exec(`INSERT INTO configuration.erasure_registry_heads(tenant_id,jurisdiction,kind,entity_id,revision)VALUES($1,'IN',$2,$3,$4)ON CONFLICT(tenant_id,jurisdiction,kind,entity_id) DO UPDATE SET revision=excluded.revision`, tenant, kind, entity, revision)
	}
	registry("EVIDENCE", evidence, 1, map[string]any{})
	registry("POLICY", "account-erasure", 3, map[string]any{"catalog_fingerprint": catalog, "rules": []any{map[string]any{"field_id": "media.private_assets", "trigger": "EFFECTIVE_ACCOUNT_DELETION", "decision": "ERASE", "retention_days": 0}}})
	for _, subject := range []string{requester, approver} {
		exec(`INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at)VALUES($1,'IN',$2,ARRAY['SUPER_ADMIN'],1,clock_timestamp())`, tenant, subject)
	}
	approve := func(change, action string, payload map[string]any) {
		t.Helper()
		correlation := uuid.NewString()
		command := map[string]any{"domain": "POLICY", "action": action, "target_id": rider, "correlation_id": correlation, "payload": payload}
		exec(`INSERT INTO admin.changes(id,revision,tenant_id,country,command,risk,status,requested_by,approved_by,created_at,updated_at)VALUES($1,2,$2,'IN',$3::jsonb,'HIGH','EXECUTED',$4,$5,clock_timestamp(),clock_timestamp())`, change, tenant, command, requester, approver)
		exec(`INSERT INTO admin.operation_events(tenant_id,country,actor_id,action,target_id,outcome,reason,correlation_id,created_at)VALUES($1,'IN',$2,$3,$4,'SUCCEEDED','FOUR_EYES_APPROVED',$5,clock_timestamp())`, tenant, approver, "POLICY."+action, rider, correlation)
	}
	payload := map[string]any{"jurisdiction": "IN", "expected_revision": 3, "evidence_id": evidence, "task_id": task, "order_id": product, "customer_id": customer, "used_photo_id": used, "asset_id": asset, "expected_asset_revision": 3}
	approve(reservation, "RESERVE_UNUSED_DELIVERY_PHOTO_TOMBSTONE", payload)
	var logical string
	if err := owner.QueryRow(ctx, `SELECT media.reserve_unused_delivery_photo_tombstone($1,'IN',$2,$3,3,$4,$5,$6,$7,$8,$9,$10,3)`, tenant, rider, reservation, evidence, catalog, task, product, customer, used, asset).Scan(&logical); err != nil || logical != "PROVIDER_PROOF_REQUIRED" {
		t.Fatalf("bound logical reservation %q: %v", logical, err)
	}
	payload["expected_asset_revision"], payload["namespace_id"], payload["descriptor_sha256"], payload["reservation_change_id"] = 4, binding.GenerationID.String(), fingerprint, reservation
	clock := func() time.Time { return time.Now().UTC() }
	policyService, err := adminpolicy.NewService(admin, clock)
	if err != nil {
		t.Fatal(err)
	}
	policyService.SetErasureRegistryEnabled(true)
	policyService.SetCountryErasureEnabled(false, true)
	policyService.SetUnusedDeliveryPhotoTombstoneEnabled(true)
	registryService, err := erasurepolicy.NewService(admin)
	if err != nil {
		t.Fatal(err)
	}
	registryService.SetCountryErasureEnabled(false, true)
	registryService.SetUnusedDeliveryPhotoTombstoneEnabled(true)
	fallback, err := adminops.NewPostgresDomainExecutor(admin, clock)
	if err != nil {
		t.Fatal(err)
	}
	executor, err := adminops.NewErasureExecutor(registryService, policyService, fallback, true, clock)
	if err != nil {
		t.Fatal(err)
	}
	operations, err := adminops.NewPostgresService(admin, clock, executor)
	if err != nil {
		t.Fatal(err)
	}
	operations.SetAuthorizer(policyService)
	actor := func(subject string) adminops.Principal {
		return adminops.Principal{TenantID: tenant, Country: "IN", SubjectID: subject, Roles: []string{adminpolicy.SuperAdmin}, AuthMethods: []string{"webauthn"}, AuthenticatedAt: clock()}
	}
	requestActor, approveActor := actor(requester), actor(approver)
	command := adminops.Command{Domain: adminops.DomainPolicy, Action: erasurepolicy.EraseBoundDeliveryPhotos, TargetID: rider, CorrelationID: "bound-photo-" + uuid.NewString(), Reason: "Reviewed India unused photo storage and original reservation", Payload: payload}
	if _, err := operations.Submit(requestActor, command); !errors.Is(err, adminops.ErrForbidden) {
		t.Fatalf("logical flag enabled physical action: %v", err)
	}
	policyService.SetBoundDeliveryPhotoErasureEnabled(true)
	registryService.SetBoundDeliveryPhotoErasureEnabled(true)
	registryService.SetCountryErasureEnabled(false, false)
	if err := registryService.Ready(ctx); !errors.Is(err, erasurepolicy.ErrInvalid) {
		t.Fatal("physical photo child flag bypassed private-media parent", err)
	}
	registryService.SetCountryErasureEnabled(false, true)
	if err := registryService.Ready(ctx); err != nil {
		t.Fatal("physical photo startup readiness", err)
	}
	pending, err := operations.Submit(requestActor, command)
	if err != nil || pending.Status != adminops.StatusPending || pending.Risk != adminops.RiskHigh {
		t.Fatalf("physical proposal: %+v %v", pending, err)
	}
	physical = pending.ID
	if again, err := operations.Submit(requestActor, command); err != nil || again.ID != physical || again.Revision != pending.Revision {
		t.Fatal("proposal recovery changed request", err)
	}
	unchanged := func() {
		t.Helper()
		var ok bool
		if err := root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM admin.changes WHERE id=$1 AND status='PENDING_APPROVAL' AND revision=$2)
            AND NOT EXISTS(SELECT 1 FROM media.bound_delivery_photo_erasure_requests WHERE asset_id=$3)
            AND NOT EXISTS(SELECT 1 FROM admin.operation_events WHERE correlation_id=$4 AND outcome='SUCCEEDED' AND reason='FOUR_EYES_APPROVED')`, physical, pending.Revision, asset, command.CorrelationID).Scan(&ok); err != nil || !ok {
			t.Fatal("failed approval leaked owner/audit state", err)
		}
	}
	if _, err := operations.Approve(requestActor, physical, pending.Revision); !errors.Is(err, adminops.ErrFourEyesRequired) {
		t.Fatal("self approval accepted", err)
	}
	stale := approveActor
	stale.AuthenticatedAt = clock().Add(-10 * time.Minute)
	if _, err := operations.Approve(stale, physical, pending.Revision); !errors.Is(err, adminops.ErrFreshMFARequired) {
		t.Fatal("stale MFA accepted", err)
	}
	for _, subject := range []string{requester, approver} {
		exec(`UPDATE configuration.admin_role_bindings SET roles='{}' WHERE subject_id=$1`, subject)
		if _, err := operations.Approve(approveActor, physical, pending.Revision); !errors.Is(err, adminops.ErrForbidden) {
			t.Fatal("revoked administrator approved", subject, err)
		}
		unchanged()
		exec(`UPDATE configuration.admin_role_bindings SET roles=ARRAY['SUPER_ADMIN'] WHERE subject_id=$1`, subject)
	}
	policyService.SetBoundDeliveryPhotoErasureEnabled(false)
	if _, err := operations.Approve(approveActor, physical, pending.Revision); !errors.Is(err, adminops.ErrForbidden) {
		t.Fatal("paused action approved", err)
	}
	unchanged()
	policyService.SetBoundDeliveryPhotoErasureEnabled(true)
	exec(`UPDATE media.bound_delivery_photo_erasure_namespaces SET enabled=false WHERE namespace_id=$1`, binding.GenerationID)
	if _, err := operations.Approve(approveActor, physical, pending.Revision); !errors.Is(err, adminops.ErrErasureExecutionBlocked) {
		t.Fatal("paused namespace approved", err)
	}
	unchanged()
	exec(`UPDATE media.bound_delivery_photo_erasure_namespaces SET enabled=true WHERE namespace_id=$1`, binding.GenerationID)
	exec(`REVOKE EXECUTE ON FUNCTION media.enqueue_bound_delivery_photo_erasure(uuid,text,text,text,bigint,uuid,text,uuid,text,uuid,uuid,uuid,uuid,uuid,bigint,text) FROM planext4u_admin_runtime`)
	if _, err := operations.Approve(approveActor, physical, pending.Revision); !errors.Is(err, adminops.ErrExecutionFailed) {
		t.Fatal("owner failure was accepted", err)
	}
	unchanged()
	exec(`GRANT EXECUTE ON FUNCTION media.enqueue_bound_delivery_photo_erasure(uuid,text,text,text,bigint,uuid,text,uuid,text,uuid,uuid,uuid,uuid,uuid,bigint,text) TO planext4u_admin_runtime`)
	accepted, err := operations.Approve(approveActor, physical, pending.Revision)
	if err != nil || accepted.Status != adminops.StatusExecuted || accepted.Revision != pending.Revision+1 {
		t.Fatalf("physical independent approval: %+v %v", accepted, err)
	}
	if again, err := operations.Approve(approveActor, physical, pending.Revision); err != nil || again.ID != physical || again.Revision != accepted.Revision {
		t.Fatal("lost approval reply changed receipt", err)
	}
	var exact bool
	if err := root.QueryRow(ctx, `SELECT (SELECT count(*) FROM admin.operation_events WHERE correlation_id=$1 AND outcome='SUCCEEDED' AND reason='FOUR_EYES_APPROVED')=1
        AND (SELECT count(*) FROM media.bound_delivery_photo_erasure_requests WHERE asset_id=$2 AND change_id=$3)=1`, command.CorrelationID, asset, physical).Scan(&exact); err != nil || !exact {
		t.Fatal("approval did not atomically commit one audit and request", err)
	}
	enqueueArgs := []any{tenant, "IN", rider, physical, 3, evidence, catalog, binding.GenerationID, fingerprint, task, product, customer, used, asset, 4, reservation}
	const enqueue = `SELECT media.enqueue_bound_delivery_photo_erasure($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`
	status := func(row pgx.Row, want string) {
		t.Helper()
		var got string
		if err := row.Scan(&got); err != nil || got != want {
			t.Fatalf("physical status=%q want=%q: %v", got, want, err)
		}
	}
	exec(`UPDATE configuration.admin_role_bindings SET roles='{}' WHERE subject_id=$1`, requester)
	status(admin.QueryRow(ctx, enqueue, enqueueArgs...), "BLOCKED")
	exec(`UPDATE configuration.admin_role_bindings SET roles=ARRAY['SUPER_ADMIN'] WHERE subject_id=$1`, requester)
	mismatch := append([]any(nil), enqueueArgs...)
	mismatch[8] = strings.Repeat("e", 64)
	status(admin.QueryRow(ctx, enqueue, mismatch...), "BLOCKED")
	for _, mismatch := range []struct {
		index int
		value any
	}{
		{0, uuid.NewString()}, {1, "NG"}, {2, uuid.NewString()}, {3, changeID()}, {4, 2}, {5, uuid.NewString()},
		{6, strings.Repeat("f", 64)}, {7, uuid.New()}, {9, uuid.NewString()}, {10, uuid.NewString()}, {11, uuid.NewString()},
		{12, asset}, {13, used}, {14, 3}, {15, changeID()},
	} {
		args := append([]any(nil), enqueueArgs...)
		args[mismatch.index] = mismatch.value
		status(admin.QueryRow(ctx, enqueue, args...), "BLOCKED")
	}
	status(admin.QueryRow(ctx, enqueue, enqueueArgs...), "QUEUED")
	status(admin.QueryRow(ctx, enqueue, enqueueArgs...), "QUEUED")
	queuedBackup := capturePhotoRestoreBackup(t, ctx, root)
	for _, pool := range []*pgxpool.Pool{app, admin, runtime} {
		var count int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM media.bound_delivery_photo_erasure_jobs`).Scan(&count); err == nil {
			t.Fatal("runtime read private job table")
		}
	}
	privateDir := func() string {
		p := t.TempDir()
		if err := os.Chmod(p, 0700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	path, key := privateDir(), bytes.Repeat([]byte{8}, 32)
	if err := mediaerasurejournal.ProvisionDeliveryPhotoDirectory(ctx, path, journalID.String(), key); err != nil {
		t.Fatal(err)
	}
	journal, err := mediaerasurejournal.OpenDeliveryPhotoDirectory(ctx, path, journalID.String(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	signer := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32))
	checkpointPath := privateDir()
	if err := mediaerasurejournal.ProvisionCheckpointStore(ctx, checkpointPath, descriptor, journal, 64, signer); err != nil {
		t.Fatal(err)
	}
	store, err := mediaerasurejournal.OpenCheckpointStore(ctx, checkpointPath, journalID.String(), descriptor, signer.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	authority, err := mediaerasurejournal.NewProtectionAuthority(journal, store, 64, signer)
	if err != nil {
		t.Fatal(err)
	}
	protector := &boundPhotoTestProtector{authority: authority}
	calls := 0
	loseReply := true
	purger := boundPhotoTestPurger{run: func(ctx context.Context, a media.Asset, lookup mediaerasurejournal.Lookup, pending string, cutoff time.Time) (string, error) {
		calls++
		receipt, err := journal.Read(ctx, lookup)
		if err != nil || !receipt.Pending.Valid() || receipt.Pending.SHA256 != pending {
			t.Fatal("provider lacked exact pending receipt", err)
		}
		p := receipt.Pending.Pending
		if p.Anchor.Cohort != mediaerasurejournal.CohortUnusedDeliveryPhoto || p.Anchor.OriginalChangeID != reservation || p.Anchor.PhotoBundle.OrderID != product || p.Anchor.PhotoBundle.CustomerID != customer || p.Anchor.PhotoBundle.UsedPhotoID != used || p.Anchor.ProviderVersionID != "original-bound-photo-version" || p.Anchor.PhotoBundle.DerivedVersionID != "derived-bound-photo-version" || a.ID != asset || a.State != media.StateDeleted || a.Version != 4 || a.PrivateProcessingVersion != media.PrivateProcessingVersion || p.CutoffAt.Before(cutoff) {
			t.Fatal("worker lost exact photo bundle ownership")
		}
		if err := authority.ProtectReceipt(ctx, journalID.String(), descriptor, lookup, pending, ""); err != nil {
			t.Fatal("pending checkpoint unavailable", err)
		}
		// Both administrators' current assignments stay locked through provider IO.
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(ctx, `SET LOCAL lock_timeout='100ms'`)
		if err == nil {
			_, err = tx.Exec(ctx, `UPDATE configuration.admin_role_bindings SET roles='{}' WHERE subject_id=$1`, requester)
		}
		rollbackErr := tx.Rollback(ctx)
		if rollbackErr != nil || err == nil {
			t.Fatal("current requester authority was not locked", err, rollbackErr)
		}
		if loseReply {
			loseReply = false
			return "", media.ErrDependency
		}
		return strings.Repeat("e", 64), nil
	}}
	worker, err := media.NewBoundPhotoErasureWorker(runtime, binding, journalID, descriptor, journal, protector, purger, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.Ready(ctx); err != nil {
		t.Fatal("bound worker not ready", err)
	}
	wrongRole, err := media.NewBoundPhotoErasureWorker(app, binding, journalID, descriptor, journal, protector, purger, time.Second)
	if err != nil || wrongRole.Ready(ctx) == nil {
		t.Fatal("general Media runtime acquired destructive worker authority", err)
	}
	readStatus := func(want string) {
		t.Helper()
		status(admin.QueryRow(ctx, `SELECT media.bound_delivery_photo_erasure_status($1,'IN',$2)`, tenant, physical), want)
	}
	protector.failPending = true
	if worked, err := worker.RunOnce(ctx); !worked || !errors.Is(err, media.ErrDependency) {
		t.Fatalf("unprotected pending receipt: %t %v", worked, err)
	}
	if calls != 0 {
		t.Fatal("unprotected pending receipt reached provider")
	}
	readStatus("RETRY")
	exec(`UPDATE media.bound_delivery_photo_erasure_jobs SET next_attempt_at=clock_timestamp()-interval '1 second' WHERE asset_id=$1`, asset)
	if worked, err := worker.RunOnce(ctx); !worked || !errors.Is(err, media.ErrDependency) {
		t.Fatalf("lost provider reply: %t %v", worked, err)
	}
	readStatus("RETRY")
	t.Run("pending receipt backup remains quarantined", func(t *testing.T) {
		qualifyPendingBoundPhotoRestore(t, ctx, root, backup, binding, journal, store, signer.Public().(ed25519.PublicKey), asset)
	})
	t.Run("lost photo verification receipt recovers under restored quarantine", func(t *testing.T) {
		qualifyReadOnlyPhotoRecovery(t, ctx, root, backup, binding, photoRecoveryMaterial{path, checkpointPath, key, signer}, asset)
	})
	t.Run("fresh India photo recovery requires current approval and exact lease", func(t *testing.T) {
		qualifyApprovedPhotoRecovery(t, ctx, root, backup, binding, photoRecoveryMaterial{path, checkpointPath, key, signer}, asset)
	})
	exec(`UPDATE media.bound_delivery_photo_erasure_jobs SET next_attempt_at=clock_timestamp()-interval '1 second' WHERE asset_id=$1`, asset)
	exec(`UPDATE configuration.admin_role_bindings SET roles='{}' WHERE subject_id=$1`, approver)
	if worked, err := worker.RunOnce(ctx); !worked || err != nil {
		t.Fatalf("revoked authority attempt: %t %v", worked, err)
	}
	if calls != 1 {
		t.Fatal("revoked approver reached provider")
	}
	readStatus("BLOCKED")
	exec(`UPDATE configuration.admin_role_bindings SET roles=ARRAY['SUPER_ADMIN'] WHERE subject_id=$1`, approver)
	exec(`UPDATE media.bound_delivery_photo_erasure_jobs SET next_attempt_at=clock_timestamp()-interval '1 second' WHERE asset_id=$1`, asset)
	protector.failVerified = true
	if worked, err := worker.RunOnce(ctx); !worked || !errors.Is(err, media.ErrDependency) {
		t.Fatalf("lost verified protection: %t %v", worked, err)
	}
	readStatus("RETRY")
	exec(`UPDATE media.bound_delivery_photo_erasure_jobs SET next_attempt_at=clock_timestamp()-interval '1 second' WHERE asset_id=$1`, asset)
	if worked, err := worker.RunOnce(ctx); !worked || err != nil {
		t.Fatalf("exact recovery: %t %v", worked, err)
	}
	readStatus("VERIFIED")
	registryService.SetBoundDeliveryPhotoErasureEnabled(false)
	registryService.SetCountryErasureEnabled(false, false)
	policyService.SetBoundDeliveryPhotoErasureEnabled(false)
	if got, err := registryService.BoundDeliveryPhotoErasureStatus(ctx, erasurepolicy.Scope{TenantID: tenant, IssuingCountry: "IN"}, physical, func(ctx context.Context, tx pgx.Tx) error {
		return policyService.AuthorizeCountryErasureStatus(ctx, tx, approveActor)
	}); err != nil || got != "VERIFIED" {
		t.Fatalf("paused physical receipt: %q %v", got, err)
	}
	if calls != 3 {
		t.Fatalf("provider attempts=%d", calls)
	}
	if worked, err := worker.RunOnce(ctx); worked || err != nil {
		t.Fatal("verified job ran again", worked, err)
	}
	exec(`UPDATE media.bound_delivery_photo_erasure_namespaces SET enabled=false WHERE namespace_id=$1`, binding.GenerationID)
	readStatus("VERIFIED")
	if worker.Ready(ctx) == nil {
		t.Fatal("paused worker remained ready")
	}
	if _, err := owner.Exec(ctx, `UPDATE media.bound_delivery_photo_erasure_jobs SET completed_at=NULL,last_status='RETRY' WHERE asset_id=$1`, asset); err == nil {
		t.Fatal("verified history rewound")
	}
	t.Run("real backup restore cannot resurrect photo bundle", func(t *testing.T) {
		qualifyBoundPhotoRestore(t, ctx, root, backup, binding, journal, store, signer.Public().(ed25519.PublicKey), asset, rider, used)
	})
	t.Run("pre-restore physical approval cannot resume", func(t *testing.T) {
		qualifyQueuedBoundPhotoRestore(t, ctx, root, queuedBackup, binding, journal, store, signer.Public().(ed25519.PublicKey), asset, rider, physical)
	})
	// A completed historical receipt stays immutable, but current quarantine
	// must be visible instead of presenting the old completion as admission.
	_, currentRef, err := store.Latest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	currentPin := mediaerasurejournal.RestorePin{RestoreID: uuid.NewString(), Scope: mediaerasurejournal.RestoreScope{TenantID: binding.TenantID.String(), Country: "IN", NamespaceID: binding.GenerationID.String(), NamespaceSHA256: fingerprint}, JournalID: journal.JournalID(), JournalSHA256: descriptor, Checkpoint: currentRef}
	currentPlan, err := media.LoadBoundPhotoRestorePlan(ctx, currentPin, journal, store, signer.Public().(ed25519.PublicKey), 64)
	if err != nil {
		t.Fatal(err)
	}
	currentRestore, err := media.NewBoundPhotoRestorer(owner, currentPlan)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := currentRestore.Begin(ctx); err != nil || state != "QUARANTINED" {
		t.Fatal("completed receipt restore quarantine", state, err)
	}
	readStatus("BLOCKED")
	currentObserver := photoRestoreObserver{verify: func(ctx context.Context, _ mediaerasurejournal.Status) (string, time.Time, error) {
		var at time.Time
		err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&at)
		return strings.Repeat("f", 64), at, err
	}}
	if result, err := currentRestore.Reconcile(ctx, currentObserver, func(ctx context.Context) error { _, err := store.PinnedLatest(ctx, currentPin); return err }); err != nil || result.Status != "RELEASED" {
		t.Fatal("completed receipt reconciliation", result, err)
	}
	readStatus("VERIFIED")
}
