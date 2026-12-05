//go:build integration

package media_test

import (
	"context"
	"errors"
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
)

type privateMediaPurgeFixture func(context.Context, media.Asset, time.Time) error

func (f privateMediaPurgeFixture) PurgeObjectVersions(ctx context.Context, asset media.Asset, cutoff time.Time) error {
	return f(ctx, asset, cutoff)
}

func TestPostgresPrivateMediaErasureWorkerScopeQuiescenceAndRecovery(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "PRIVATE_MEDIA_ERASURE_DATABASE_TEST_URL")
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	poolFor := func(role string) *pgxpool.Pool {
		t.Helper()
		cfg := root.Config()
		cfg.MaxConns, cfg.MinConns = 1, 0
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
			_, err := c.Exec(ctx, "SET ROLE "+role)
			return err
		}
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		return pool
	}
	adminPool := poolFor("planext4u_admin_runtime")
	mediaPool := poolFor("planext4u_media_runtime")
	repo, err := media.NewPostgresRepository(mediaPool)
	if err != nil {
		t.Fatal(err)
	}
	var now time.Time
	if err = root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	clock := func() time.Time { return now }
	tenant, foreignTenant, subject := uuid.NewString(), uuid.NewString(), uuid.NewString()
	makeAdmin := func() adminops.Principal {
		p := adminops.Principal{TenantID: tenant, Country: "IN", SubjectID: uuid.NewString(),
			Roles: []string{adminpolicy.SuperAdmin}, AuthMethods: []string{"webauthn"}, AuthenticatedAt: now}
		exec(`INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at)
			VALUES($1,'IN',$2,$3,1,clock_timestamp())`, tenant, p.SubjectID, p.Roles)
		return p
	}
	requester, approver := makeAdmin(), makeAdmin()
	registry, _ := erasurepolicy.NewService(adminPool)
	live, _ := adminpolicy.NewService(adminPool, clock)
	live.SetErasureRegistryEnabled(true)
	fallback, _ := adminops.NewPostgresDomainExecutor(adminPool, clock)
	owner, _ := adminops.NewErasureExecutor(registry, live, fallback, true, clock)
	router, _ := adminops.NewRoutingExecutor(fallback, map[adminops.Domain]adminops.Executor{adminops.DomainPolicy: owner})
	ops, _ := adminops.NewPostgresService(adminPool, clock, router)
	ops.SetAuthorizer(live)
	command := func(action, target string, payload map[string]any) adminops.Command {
		return adminops.Command{Domain: adminops.DomainPolicy, Action: action, TargetID: target,
			Reason: "Synthetic private media erasure gate", CorrelationID: "media-" + uuid.NewString(), Payload: payload}
	}
	submit := func(action, target string, payload map[string]any) adminops.Change {
		t.Helper()
		change, err := ops.Submit(requester, command(action, target, payload))
		if err != nil || change.Status != adminops.StatusPending {
			t.Fatalf("pending %s: %+v, %v", action, change, err)
		}
		return change
	}
	apply := func(action, target string, payload map[string]any) adminops.Change {
		t.Helper()
		change := submit(action, target, payload)
		result, err := ops.Approve(approver, change.ID, change.Revision)
		if err != nil || result.Status != adminops.StatusExecuted {
			t.Fatalf("approved %s: %+v, %v", action, result, err)
		}
		return result
	}
	seedSubject := func(subject string) {
		t.Helper()
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)
			VALUES($1,$2,'synthetic',$1,clock_timestamp())`, subject, tenant)
		exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)
			VALUES($1,$2,'SCHEDULED',$3,$4)`, uuid.NewString(), subject, now.Add(-2*time.Hour), now.Add(-time.Hour))
	}
	seedSubject(subject)
	makeAsset := func(tenant, country, owner string, created, expires time.Time) media.Asset {
		id := uuid.NewString()
		return media.Asset{ID: id, TenantID: tenant, Country: country, OwnerID: owner,
			ObjectKey: "tenants/" + tenant + "/owners/" + owner + "/media/" + id,
			Purpose:   media.PurposeIdentityDocument, ContentType: "image/png", SizeBytes: 32, SHA256: strings.Repeat("a", 64),
			State: media.StatePendingUpload, CreatedAt: created, UploadExpiresAt: expires, Version: 1}
	}
	insertAsset := func(a media.Asset) {
		t.Helper()
		if err := repo.Create(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	created, expires := now.Add(-48*time.Hour), now.Add(-2*time.Minute)
	asset := makeAsset(tenant, "IN", subject, created, expires)
	otherCountry := makeAsset(tenant, "NG", subject, created, expires)
	otherTenant := makeAsset(foreignTenant, "IN", subject, created, expires)
	ready := makeAsset(tenant, "IN", subject, created, expires)
	for _, row := range []media.Asset{asset, otherCountry, otherTenant, ready} {
		insertAsset(row)
	}
	ready.State, ready.ReadyAt, ready.Version = media.StateReady, &created, 2
	if err = repo.Update(ctx, ready, 1); err != nil {
		t.Fatal(err)
	}
	state := func(a media.Asset, want media.State) {
		t.Helper()
		var state media.State
		if err := root.QueryRow(ctx, `SELECT lifecycle_state FROM media.assets WHERE id=$1 AND tenant_id=$2 AND country=$3 AND owner_id=$4`,
			a.ID, a.TenantID, a.Country, a.OwnerID).Scan(&state); err != nil || state != want {
			t.Fatalf("asset scope state = %s, wanted %s: %v", state, want, err)
		}
	}
	evidence, holdEvidence, releaseEvidence := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, id := range []string{evidence, holdEvidence, releaseEvidence} {
		apply(erasurepolicy.RegisterEvidence, id, map[string]any{"jurisdiction": "IN", "expected_revision": 0,
			"reference": uuid.NewString(), "sha256": strings.Repeat("a", 64)})
	}
	days := 1
	apply(erasurepolicy.PublishPolicy, erasurepolicy.PolicyID, map[string]any{"jurisdiction": "IN", "expected_revision": 0,
		"evidence_id": evidence, "catalog_fingerprint": erasurepolicy.CatalogFingerprint(), "rules": []erasurepolicy.Rule{
			{FieldID: erasurepolicy.PrivateMediaField, Trigger: "EFFECTIVE_ACCOUNT_DELETION", Decision: "ERASE", RetentionDays: &days},
		}})
	erase := map[string]any{"jurisdiction": "IN", "expected_revision": 1, "evidence_id": evidence}
	if _, err = ops.Submit(requester, command(erasurepolicy.ErasePrivateMediaVersions, subject, erase)); !errors.Is(err, adminops.ErrForbidden) {
		t.Fatalf("default-disabled owner erasure allowed: %v", err)
	}
	registry.SetCountryErasureEnabled(false, true)
	live.SetCountryErasureEnabled(false, true)
	if err = registry.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	for _, blocked := range []string{"recent", "noncanonical", "worker-lease"} {
		blockedSubject := uuid.NewString()
		seedSubject(blockedSubject)
		row := makeAsset(tenant, "IN", blockedSubject, created, expires)
		if blocked == "recent" {
			row.CreatedAt = now.Add(-time.Hour)
		}
		insertAsset(row)
		switch blocked {
		case "noncanonical":
			exec(`UPDATE media.assets SET object_key=$2 WHERE id=$1`, row.ID, "tenants/neighbor/invalid")
		case "worker-lease":
			// Seed the legacy outstanding lease before the ready-document
			// fence. New writes of this inconsistent job are refused.
			var fenced bool
			if err := root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_trigger
				WHERE tgrelid='media.processing_jobs'::regclass
				  AND tgname='protect_ready_identity_document_processing')`).Scan(&fenced); err != nil {
				t.Fatal(err)
			}
			fixture := expiredErasureFixture{t: t, root: root, admin: adminPool}
			if fenced {
				if err := fixture.mediaMigration(ctx, 19, false); err != nil {
					t.Fatal(err)
				}
			}
			exec(`INSERT INTO media.processing_jobs(asset_id,tenant_id,country,owner_id,next_attempt_at,lease_token,lease_until,created_at)
				VALUES($1,$2,'IN',$3,clock_timestamp(),$4,clock_timestamp()+interval '1 minute',clock_timestamp())`,
				row.ID, tenant, blockedSubject, uuid.NewString())
			if fenced {
				if err := fixture.mediaMigration(ctx, 19, true); err != nil {
					t.Fatal(err)
				}
			}
		}
		c := submit(erasurepolicy.ErasePrivateMediaVersions, blockedSubject, erase)
		if _, err := ops.Approve(approver, c.ID, c.Revision); !errors.Is(err, adminops.ErrErasureExecutionBlocked) {
			t.Fatalf("ineligible %s reached queue: %v", blocked, err)
		}
		state(row, media.StatePendingUpload)
	}
	change := apply(erasurepolicy.ErasePrivateMediaVersions, subject, erase)
	statusFor := func(tenant, country, changeID, want string) {
		t.Helper()
		var value *string
		err := adminPool.QueryRow(ctx, `SELECT media.private_media_erasure_status($1,$2,$3)`, tenant, country, changeID).Scan(&value)
		if err != nil || (want == "" && value != nil) || (want != "" && (value == nil || *value != want)) {
			t.Fatalf("unexpected scoped job status, wanted %q: %v %v", want, value, err)
		}
	}
	status := func(tenant, country, want string) { statusFor(tenant, country, change.ID, want) }
	status(tenant, "IN", "QUEUED")
	status(tenant, "NG", "")
	status(foreignTenant, "IN", "")
	state(asset, media.StateDeleted)
	state(otherCountry, media.StatePendingUpload)
	state(otherTenant, media.StatePendingUpload)
	state(ready, media.StateReady)
	if _, err = repo.Get(ctx, tenant, subject, asset.ID); !errors.Is(err, media.ErrNotFound) {
		t.Fatalf("reserved asset visible: %v", err)
	}
	if _, err = repo.QueueDeletion(ctx, tenant, subject, asset.ID); err == nil {
		t.Fatal("legacy cleanup competed with the reserved job")
	}
	if err = repo.Create(ctx, makeAsset(tenant, "IN", subject, now, now.Add(time.Minute))); !errors.Is(err, media.ErrConflict) {
		t.Fatalf("erased scope could create a fresh ID document grant: %v", err)
	}
	insertAsset(makeAsset(tenant, "NG", subject, now, now.Add(time.Minute)))
	if _, err = mediaPool.Exec(ctx, `UPDATE media.assets SET lifecycle_state='PENDING_UPLOAD' WHERE id=$1`, asset.ID); err == nil {
		t.Fatal("runtime rewrote the owner tombstone")
	}
	if _, err = mediaPool.Exec(ctx, `UPDATE media.upload_sessions SET expires_at=clock_timestamp() WHERE asset_id=$1`, asset.ID); err == nil {
		t.Fatal("runtime rewrote the fenced upload grant")
	}
	if _, err = adminPool.Exec(ctx, `UPDATE media.private_media_erasure_jobs SET completed_at=clock_timestamp() WHERE asset_id=$1`, asset.ID); err == nil {
		t.Fatal("administrator has direct media job mutation privileges")
	}

	calls, deletions := 0, 0
	present, outage := true, false
	purger := privateMediaPurgeFixture(func(ctx context.Context, got media.Asset, cutoff time.Time) error {
		calls++
		if got.ID != asset.ID || got.ObjectKey != asset.ObjectKey || got.TenantID != tenant ||
			got.Country != "IN" || got.OwnerID != subject || got.State != media.StateDeleted || got.Version != 2 ||
			cutoff.Before(now.Add(-24*time.Hour-time.Second)) || cutoff.After(now.Add(-23*time.Hour)) {
			t.Fatalf("invalid owner-approved purge scope or cutoff: %+v, %v", got, cutoff)
		}
		tx, err := root.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx)
		var lock bool
		if err = tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1,0))`, "erasure-registry:"+tenant).Scan(&lock); err != nil || lock {
			t.Fatalf("provider write raced current registry authority: lock %v, error %v", lock, err)
		}
		if outage {
			return media.ErrDependency
		}
		if present {
			deletions++
			present = false
		}
		return nil
	})
	slowDrain, err := media.NewPrivateMediaErasureWorker(repo, purger, 5*time.Minute)
	if err != nil || slowDrain.Ready(ctx) != nil {
		t.Fatalf("restricted worker startup failed: %v", err)
	}
	worker, err := media.NewPrivateMediaErasureWorker(repo, purger, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	run := func(worker *media.PrivateMediaErasureWorker, wantClaim bool, wantErr error) {
		t.Helper()
		did, err := worker.RunOnce(ctx)
		if did != wantClaim || !errors.Is(err, wantErr) {
			t.Fatalf("worker result %v, %v; wanted %v, %v", did, err, wantClaim, wantErr)
		}
	}
	run(slowDrain, false, nil)
	if calls != 0 {
		t.Fatal("provider called before trusted upload drain")
	}
	hold := uuid.NewString()
	apply(erasurepolicy.PlaceHold, hold, map[string]any{"jurisdiction": "IN", "expected_revision": 0, "subject_id": subject,
		"field_id": "*", "evidence_id": holdEvidence, "reason_code": "LEGAL_REVIEW"})
	run(worker, true, nil)
	status(tenant, "IN", "BLOCKED")
	if calls != 0 {
		t.Fatal("current hold did not block provider")
	}
	apply(erasurepolicy.ReleaseHold, hold, map[string]any{"jurisdiction": "IN", "expected_revision": 1, "evidence_id": releaseEvidence})
	makeDue := func() {
		exec(`UPDATE media.private_media_erasure_jobs SET next_attempt_at=clock_timestamp() WHERE asset_id=$1`, asset.ID)
	}
	apply(erasurepolicy.PublishPolicy, erasurepolicy.PolicyID, map[string]any{"jurisdiction": "IN", "expected_revision": 1,
		"evidence_id": releaseEvidence, "catalog_fingerprint": erasurepolicy.CatalogFingerprint(), "rules": []erasurepolicy.Rule{
			{FieldID: erasurepolicy.PrivateMediaField, Trigger: "EFFECTIVE_ACCOUNT_DELETION", Decision: "ERASE", RetentionDays: &days},
		}})
	makeDue()
	run(worker, true, nil)
	status(tenant, "IN", "BLOCKED")
	if calls != 0 {
		t.Fatal("new policy revision did not fence the previously approved worker")
	}
	reapproval := apply(erasurepolicy.ErasePrivateMediaVersions, subject, map[string]any{
		"jurisdiction": "IN", "expected_revision": 2, "evidence_id": releaseEvidence,
	})
	statusFor(tenant, "IN", reapproval.ID, "QUEUED")
	statusFor(tenant, "NG", reapproval.ID, "")
	outage = true
	run(worker, true, media.ErrDependency)
	status(tenant, "IN", "RETRY")
	if !present || calls != 1 {
		t.Fatal("provider outage was treated as verified")
	}
	makeDue()
	outage = false
	exec(`CREATE FUNCTION media.test_private_media_receipt_failure() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.completed_at IS NOT NULL THEN RAISE EXCEPTION 'synthetic receipt failure'; END IF; RETURN NEW; END $$`)
	exec(`CREATE TRIGGER test_private_media_receipt_failure BEFORE UPDATE ON media.private_media_erasure_jobs
		FOR EACH ROW EXECUTE FUNCTION media.test_private_media_receipt_failure()`)
	run(worker, true, media.ErrDependency)
	status(tenant, "IN", "RUNNING")
	if present || calls != 2 || deletions != 1 {
		t.Fatal("provider receipt-failure fixture did not reach exact delete")
	}
	exec(`DROP TRIGGER test_private_media_receipt_failure ON media.private_media_erasure_jobs`)
	exec(`DROP FUNCTION media.test_private_media_receipt_failure()`)
	exec(`UPDATE media.private_media_erasure_jobs SET lease_until=clock_timestamp()-interval '1 second' WHERE asset_id=$1`, asset.ID)
	run(worker, true, nil)
	status(tenant, "IN", "VERIFIED")
	statusFor(tenant, "IN", reapproval.ID, "VERIFIED")
	run(worker, false, nil)
	if calls != 3 || deletions != 1 {
		t.Fatal("recovery failed to verify original exact key idempotently")
	}
	if _, err = root.Exec(ctx, `UPDATE media.private_media_erasure_jobs SET completed_at=clock_timestamp() WHERE asset_id=$1`, asset.ID); err == nil {
		t.Fatal("completion receipt was mutable")
	}
	var original, verification string
	if err = root.QueryRow(ctx, `SELECT change_id,verified_under_change_id FROM media.private_media_erasure_jobs WHERE asset_id=$1`, asset.ID).
		Scan(&original, &verification); err != nil || original != change.ID || verification != reapproval.ID {
		t.Fatalf("reapproval lost original or current receipt authority: %q, %q, %v", original, verification, err)
	}
	state(otherCountry, media.StatePendingUpload)
	state(otherTenant, media.StatePendingUpload)
	state(ready, media.StateReady)
}
