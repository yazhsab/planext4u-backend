//go:build integration

package media_test

import (
	"context"
	"errors"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

type expiredErasureFixture struct {
	t                      *testing.T
	ctx                    context.Context
	root, admin            *pgxpool.Pool
	repo                   *media.PostgresRepository
	registry               *erasurepolicy.Service
	live                   *adminpolicy.Service
	ops                    *adminops.PostgresService
	requester, approver    adminops.Principal
	now                    time.Time
	tenant, subject, proof string
}

func newExpiredErasureFixture(t *testing.T, dsnEnv string) *expiredErasureFixture {
	t.Helper()
	ctx, root := integrationfixture.Database(t, dsnEnv)
	poolFor := func(role string) *pgxpool.Pool {
		t.Helper()
		config := root.Config()
		config.MaxConns, config.MinConns = 1, 0
		config.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
			_, err := conn.Exec(ctx, "SET ROLE "+role)
			return err
		}
		pool, err := pgxpool.NewWithConfig(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		return pool
	}
	f := &expiredErasureFixture{t: t, ctx: ctx, root: root, admin: poolFor("planext4u_admin_runtime"),
		tenant: uuid.NewString(), subject: uuid.NewString(), proof: uuid.NewString()}
	f.repo, _ = media.NewPostgresRepository(poolFor("planext4u_media_runtime"))
	if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&f.now); err != nil {
		t.Fatal(err)
	}
	newAdmin := func() adminops.Principal {
		p := adminops.Principal{TenantID: f.tenant, Country: "IN", SubjectID: uuid.NewString(), Roles: []string{adminpolicy.SuperAdmin},
			AuthMethods: []string{"webauthn"}, AuthenticatedAt: f.now}
		f.exec(`INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at)
			VALUES($1,'IN',$2,$3,1,clock_timestamp())`, f.tenant, p.SubjectID, p.Roles)
		return p
	}
	f.requester, f.approver = newAdmin(), newAdmin()
	clock := func() time.Time { return f.now }
	registry, _ := erasurepolicy.NewService(f.admin)
	f.registry = registry
	live, _ := adminpolicy.NewService(f.admin, clock)
	f.live = live
	registry.SetCountryErasureEnabled(false, true)
	live.SetErasureRegistryEnabled(true)
	live.SetCountryErasureEnabled(false, true)
	fallback, _ := adminops.NewPostgresDomainExecutor(f.admin, clock)
	owner, _ := adminops.NewErasureExecutor(registry, live, fallback, true, clock)
	router, _ := adminops.NewRoutingExecutor(fallback, map[adminops.Domain]adminops.Executor{adminops.DomainPolicy: owner})
	f.ops, _ = adminops.NewPostgresService(f.admin, clock, router)
	f.ops.SetAuthorizer(live)
	f.seedSubject(f.subject)
	f.apply(erasurepolicy.RegisterEvidence, f.proof, map[string]any{"jurisdiction": "IN", "expected_revision": 0,
		"reference": uuid.NewString(), "sha256": strings.Repeat("c", 64)})
	return f
}

func (f *expiredErasureFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.root.Exec(f.ctx, query, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *expiredErasureFixture) seedSubject(subject string) {
	f.t.Helper()
	f.exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)
		VALUES($1,$2,'synthetic',$1,clock_timestamp())`, subject, f.tenant)
	f.exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)
		VALUES($1,$2,'SCHEDULED',$3,$4)`, uuid.NewString(), subject, f.now.Add(-72*time.Hour), f.now.Add(-71*time.Hour))
}

func (f *expiredErasureFixture) apply(action, target string, payload map[string]any) adminops.Change {
	f.t.Helper()
	change := f.propose(action, target, payload)
	approved, err := f.ops.Approve(f.approver, change.ID, change.Revision)
	if err != nil || approved.Status != adminops.StatusExecuted {
		f.t.Fatalf("independent approval for %s failed: %v", action, err)
	}
	return approved
}

func (f *expiredErasureFixture) propose(action, target string, payload map[string]any) adminops.Change {
	f.t.Helper()
	change, err := f.ops.Submit(f.requester, adminops.Command{Domain: adminops.DomainPolicy, Action: action, TargetID: target,
		Reason: "Synthetic first-expiration document erasure", CorrelationID: "expired-media-" + uuid.NewString(), Payload: payload})
	if err != nil || change.Status != adminops.StatusPending {
		f.t.Fatalf("proposal for %s failed: %v", action, err)
	}
	return change
}

func (f *expiredErasureFixture) policy(revision, days int) {
	f.t.Helper()
	f.apply(erasurepolicy.PublishPolicy, erasurepolicy.PolicyID, map[string]any{"jurisdiction": "IN", "expected_revision": revision,
		"evidence_id": f.proof, "catalog_fingerprint": erasurepolicy.CatalogFingerprint(), "rules": []erasurepolicy.Rule{
			{FieldID: erasurepolicy.PrivateMediaField, Trigger: "EFFECTIVE_ACCOUNT_DELETION", Decision: "ERASE", RetentionDays: &days},
		}})
}

func (f *expiredErasureFixture) erasePayload(revision int) map[string]any {
	return map[string]any{"jurisdiction": "IN", "expected_revision": revision, "evidence_id": f.proof}
}

func (f *expiredErasureFixture) asset(subject, country string) media.Asset {
	f.t.Helper()
	id := uuid.NewString()
	a := media.Asset{ID: id, TenantID: f.tenant, Country: country, OwnerID: subject, Purpose: media.PurposeIdentityDocument,
		ObjectKey:   "tenants/" + f.tenant + "/owners/" + subject + "/media/" + id,
		ContentType: "image/png", SizeBytes: 32, SHA256: strings.Repeat("a", 64), State: media.StatePendingUpload, Version: 1,
		CreatedAt: f.now.Add(-72 * time.Hour), UploadExpiresAt: f.now.Add(-71 * time.Hour)}
	if err := f.repo.Create(f.ctx, a); err != nil {
		f.t.Fatal(err)
	}
	return a
}

func (f *expiredErasureFixture) transition(a media.Asset, next media.State) media.Asset {
	f.t.Helper()
	version := a.Version
	a.State, a.Version = next, version+1
	switch next {
	case media.StateRejected:
		a.RejectedCode = "UPLOAD_METADATA_MISMATCH"
	case media.StateReady:
		a.ReadyAt = &f.now
	}
	if err := f.repo.Update(f.ctx, a, version); err != nil {
		f.t.Fatal(err)
	}
	return a
}

func (f *expiredErasureFixture) status(id, want string) {
	f.t.Helper()
	var status string
	if err := f.admin.QueryRow(f.ctx, `SELECT media.private_media_erasure_status($1,'IN',$2)`, f.tenant, id).
		Scan(&status); err != nil || status != want {
		f.t.Fatalf("owner status %q, expected %q: %v", status, want, err)
	}
}

func (f *expiredErasureFixture) mediaMigration(ctx context.Context, version int64, upgrade bool) error {
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	all, err := migrations.Discover(migrationRoot)
	if err != nil {
		return err
	}
	var selected []migrations.Migration
	for _, item := range all {
		if item.Service == "media" && item.Version == version {
			selected = append(selected, item)
		}
	}
	if len(selected) != 1 {
		return errors.New("missing targeted media migration")
	}
	conn, err := f.root.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	runner, err := migrations.NewRunner(conn.Conn())
	if err != nil {
		return err
	}
	defer f.admin.Reset()
	if upgrade {
		return runner.Up(ctx, selected, "media")
	}
	return runner.Down(ctx, selected, "media", 1)
}

func (f *expiredErasureFixture) verifyNewRoundAfterVersionNine() {
	f.t.Helper()
	if err := f.mediaMigration(f.ctx, 11, false); err != nil {
		f.t.Fatalf("could not remove unused ready-document expansion from migration 10 fixture: %v", err)
	}
	subject := uuid.NewString()
	f.seedSubject(subject)
	initial := f.asset(subject, "IN")
	expired := f.transition(f.asset(subject, "IN"), media.StateExpired)
	// Hold the same shared lock as enqueue and verify the downgrade waits.
	guard, err := f.root.Begin(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer guard.Rollback(f.ctx)
	if _, err = guard.Exec(f.ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended('media-private-erasure-schema-v10',0))`); err != nil {
		f.t.Fatal(err)
	}
	wait, cancel := context.WithTimeout(f.ctx, 150*time.Millisecond)
	err = f.mediaMigration(wait, 10, false)
	if err == nil || wait.Err() != context.DeadlineExceeded {
		cancel()
		f.t.Fatalf("rollback did not wait for an in-progress enqueue: %v", err)
	}
	cancel()
	if err = guard.Rollback(f.ctx); err != nil {
		f.t.Fatal(err)
	}
	if err = f.mediaMigration(f.ctx, 10, false); err != nil {
		f.t.Fatalf("unused migration could not roll back: %v", err)
	}
	want := initial
	worker, err := media.NewPrivateMediaErasureWorker(f.repo,
		privateMediaPurgeFixture(func(_ context.Context, got media.Asset, _ time.Time) error {
			if got.ID != want.ID || got.Version != want.Version+1 {
				f.t.Fatal("earlier or later round widened its exact key set")
			}
			return nil
		}), time.Second)
	if err != nil {
		f.t.Fatal(err)
	}
	first := f.apply(erasurepolicy.ErasePrivateMediaVersions, subject, f.erasePayload(1))
	if did, err := worker.RunOnce(f.ctx); !did || err != nil {
		f.t.Fatalf("migration-9 round did not verify: %t %v", did, err)
	}
	f.status(first.ID, "VERIFIED")
	if current, err := f.repo.Get(f.ctx, f.tenant, subject, expired.ID); err != nil || current.State != media.StateExpired {
		f.t.Fatal("migration 9 did not leave the unapproved expired upload intact")
	}
	if err = f.mediaMigration(f.ctx, 10, true); err != nil {
		f.t.Fatalf("migration 10 could not upgrade an existing round: %v", err)
	}
	var repeated string
	if err = f.admin.QueryRow(f.ctx, `SELECT media.enqueue_private_media_erasure($1,'IN',$2,$3,1,$4,$5)`,
		f.tenant, subject, first.ID, f.proof, erasurepolicy.CatalogFingerprint()).Scan(&repeated); err != nil || repeated != "QUEUED" {
		f.t.Fatalf("exact earlier enqueue acknowledgement did not recover: %q %v", repeated, err)
	}
	if current, err := f.repo.Get(f.ctx, f.tenant, subject, expired.ID); err != nil || current.State != media.StateExpired {
		f.t.Fatal("earlier approval replay widened its original job set")
	}
	want = expired
	second := f.apply(erasurepolicy.ErasePrivateMediaVersions, subject, f.erasePayload(1))
	if second.ID == first.ID {
		f.t.Fatal("later round reused the earlier approval")
	}
	if did, err := worker.RunOnce(f.ctx); !did || err != nil {
		f.t.Fatalf("later independent round did not verify: %t %v", did, err)
	}
	f.status(first.ID, "VERIFIED")
	f.status(second.ID, "VERIFIED")
	if err = f.mediaMigration(f.ctx, 10, false); err == nil || !strings.Contains(err.Error(), "cannot discard expired identity document erasure authority") {
		f.t.Fatalf("rollback did not preserve committed owner authority: %v", err)
	}
}

func TestPostgresExpiredIdentityDocumentErasure(t *testing.T) {
	f := newExpiredErasureFixture(t, "PRIVATE_MEDIA_EXPIRED_ERASURE_DATABASE_TEST_URL")
	f.policy(0, 0)
	f.verifyNewRoundAfterVersionNine()
	eligible := f.transition(f.asset(f.subject, "IN"), media.StateExpired)
	pending := f.asset(f.subject, "IN")
	rejected := f.transition(f.asset(f.subject, "IN"), media.StateRejected)
	scanned := f.transition(f.asset(f.subject, "IN"), media.StatePendingScan)
	laterExpiry := f.transition(scanned, media.StateExpired)
	ready := f.transition(f.asset(f.subject, "IN"), media.StateReady)
	foreign := f.transition(f.asset(f.subject, "NG"), media.StateExpired)

	badSubject := uuid.NewString()
	f.seedSubject(badSubject)
	malformed := f.transition(f.asset(badSubject, "IN"), media.StateExpired)
	f.exec(`UPDATE media.upload_sessions SET completed_at=expires_at-interval '1 second' WHERE asset_id=$1`, malformed.ID)
	change := f.propose(erasurepolicy.ErasePrivateMediaVersions, badSubject, f.erasePayload(1))
	if _, err := f.ops.Approve(f.approver, change.ID, change.Revision); !errors.Is(err, adminops.ErrErasureExecutionBlocked) {
		t.Fatalf("malformed expiry evidence was accepted: %v", err)
	}
	approval := f.apply(erasurepolicy.ErasePrivateMediaVersions, f.subject, f.erasePayload(1))
	f.status(approval.ID, "QUEUED")
	for _, asset := range []media.Asset{eligible, pending} {
		if _, err := f.repo.Get(f.ctx, f.tenant, f.subject, asset.ID); !errors.Is(err, media.ErrNotFound) {
			t.Fatalf("eligible original was not tombstoned: %v", err)
		}
	}
	var completed time.Time
	if err := f.root.QueryRow(f.ctx, `SELECT completed_at FROM media.upload_sessions WHERE asset_id=$1`, eligible.ID).Scan(&completed); err != nil || !completed.Equal(eligible.UploadExpiresAt.Truncate(time.Microsecond)) {
		t.Fatalf("expired grant evidence changed: %v", err)
	}
	for _, asset := range []media.Asset{malformed, rejected, laterExpiry, ready, foreign} {
		current, err := f.repo.Get(f.ctx, f.tenant, asset.OwnerID, asset.ID)
		if err != nil || current.State != asset.State || current.Version != asset.Version {
			t.Fatalf("unproved or foreign asset changed: %v", err)
		}
	}
	want := map[string]media.Asset{eligible.ID: eligible, pending.ID: pending}
	purger := privateMediaPurgeFixture(func(_ context.Context, asset media.Asset, _ time.Time) error {
		original, found := want[asset.ID]
		if !found || asset.ObjectKey != original.ObjectKey || asset.Version != original.Version+1 || asset.State != media.StateDeleted {
			t.Fatal("provider saw an unapproved asset or wrong receipt revision")
		}
		delete(want, asset.ID)
		return nil
	})
	worker, err := media.NewPrivateMediaErasureWorker(f.repo, purger, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if claimed, err := worker.RunOnce(f.ctx); !claimed || err != nil {
			t.Fatalf("mixed initial/expired batch did not verify: %t %v", claimed, err)
		}
	}
	if len(want) != 0 {
		t.Fatal("worker skipped an eligible original")
	}
	f.status(approval.ID, "VERIFIED")
}

type expiredFixtureScanner struct{ t *testing.T }

func (s expiredFixtureScanner) Scan(context.Context, string) (media.ScanResult, error) {
	s.t.Fatal("first expiration must precede scanner admission")
	return media.ScanResult{}, media.ErrDependency
}

func TestPostgresExpiredIdentityDocumentErasureAgainstLocalMinIO(t *testing.T) {
	const dbEnv = "PRIVATE_MEDIA_EXPIRED_ERASURE_MINIO_DATABASE_TEST_URL"
	dsn, endpoint := os.Getenv(dbEnv), os.Getenv("MEDIA_VERSION_PURGE_TEST_ENDPOINT")
	if dsn == "" || endpoint == "" {
		t.Skip("disposable PostgreSQL and loopback MinIO fixture were not set")
	}
	db, err := url.Parse(dsn)
	if err != nil || db.Hostname() != "127.0.0.1" ||
		!regexp.MustCompile(`^/p4u_media_expired_s3_[a-f0-9]{32}$`).MatchString(db.Path) || endpoint != "http://127.0.0.1:9000" {
		t.Fatal("expired media provider test requires its own disposable database and loopback MinIO")
	}
	f := newExpiredErasureFixture(t, dbEnv)
	asset := f.asset(f.subject, "IN")
	neighbor := asset.ObjectKey + "-neighbor"
	client, bucket := newOwnerPurgeScratchBucket(t, f.ctx, endpoint, asset.ObjectKey, neighbor)
	adapter, err := media.NewS3Adapter(client, bucket, time.Now)
	if err != nil || adapter.VersionPurgeReady(f.ctx) != nil {
		t.Fatalf("isolated version purge unavailable: %v", err)
	}
	service, err := media.NewService(f.repo, adapter, adapter, expiredFixtureScanner{t: t}, time.Minute, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = service.Complete(f.ctx, f.tenant, f.subject, asset.ID); !errors.Is(err, media.ErrExpired) {
		t.Fatalf("normal first-expiry transition failed: %v", err)
	}
	// Model an old source row while actual MinIO versions are created now.
	// The current versions must fail a one-day provider cutoff independently.
	f.exec(`UPDATE media.assets SET updated_at=$2 WHERE id=$1`, asset.ID, f.now.Add(-70*time.Hour))
	put := func(key, value string) {
		t.Helper()
		out, err := client.PutObject(f.ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: strings.NewReader(value)})
		if err != nil || out == nil || aws.ToString(out.VersionId) == "" {
			t.Fatal("scratch provider upload did not create a version")
		}
	}
	put(asset.ObjectKey, "synthetic older version")
	put(asset.ObjectKey, "synthetic newer version")
	put(neighbor, "synthetic neighboring object")
	if out, err := client.DeleteObject(f.ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(asset.ObjectKey)}); err != nil || out == nil || !aws.ToBool(out.DeleteMarker) {
		t.Fatal("scratch provider did not create a marker")
	}
	f.policy(0, 1)
	approval := f.apply(erasurepolicy.ErasePrivateMediaVersions, f.subject, f.erasePayload(1))
	worker, err := media.NewPrivateMediaErasureWorker(f.repo, adapter, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := worker.RunOnce(f.ctx); !claimed || err != nil {
		t.Fatalf("retention job could not reach blocked state: %t %v", claimed, err)
	}
	f.status(approval.ID, "BLOCKED")
	observed, err := adapter.InventoryObjectVersions(f.ctx, asset)
	if err != nil || observed.State != media.VersionInventoryComplete || len(observed.Entries) != 3 {
		t.Fatal("retention-denied worker changed real provider versions")
	}
	var latest time.Time
	for _, entry := range observed.Entries {
		if !entry.DeleteMarker && entry.LastModified.After(latest) {
			latest = entry.LastModified
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var dbNow time.Time
		if err = f.root.QueryRow(f.ctx, `SELECT clock_timestamp()`).Scan(&dbNow); err != nil {
			t.Fatal(err)
		}
		if latest.Before(dbNow) && latest.Before(time.Now()) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("disposable database and provider clocks are too far apart")
		}
		time.Sleep(25 * time.Millisecond)
	}
	f.policy(1, 0)
	reapproval := f.apply(erasurepolicy.ErasePrivateMediaVersions, f.subject, f.erasePayload(2))
	if claimed, err := worker.RunOnce(f.ctx); !claimed || err != nil {
		t.Fatalf("approved expired document was not purged: %t %v", claimed, err)
	}
	f.status(reapproval.ID, "VERIFIED")
	list, err := client.ListObjectVersions(f.ctx, &s3.ListObjectVersionsInput{Bucket: aws.String(bucket), Prefix: aws.String(asset.ObjectKey)})
	if err != nil || list == nil || aws.ToBool(list.IsTruncated) || len(list.DeleteMarkers) != 0 ||
		len(list.Versions) != 1 || aws.ToString(list.Versions[0].Key) != neighbor {
		t.Fatal("real purge did not erase both exact versions and marker while preserving neighbor")
	}
	t.Log("real provider kept both data versions and marker under retention, then removed the exact expired key after independent reapproval")
}
