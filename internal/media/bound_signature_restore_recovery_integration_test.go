//go:build integration

package media_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

func TestPostgresBoundSignatureRestoreRecoveryAuthority(t *testing.T) {
	const env = "BOUND_SIGNATURE_RESTORE_RECOVERY_DATABASE_TEST_URL"
	if dsn := os.Getenv(env); dsn != "" {
		target, err := url.Parse(dsn)
		if err != nil || target.Hostname() != "127.0.0.1" || !strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("restore recovery authority requires a disposable local database")
		}
	}
	f := newExpiredErasureFixture(t, env)
	reapplyLeases := f.removeMediaMigrationForRehearsal(18, "media.bound_signature_restore_recovery_leases")
	defer reapplyLeases()
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	all, err := migrations.Discover(migrationRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrations.Validate(all); err != nil {
		t.Fatal(err)
	}
	var added []migrations.Migration
	for _, m := range all {
		if (m.Service == "platform" && m.Version == 22) || (m.Service == "admin" && m.Version == 9) || (m.Service == "media" && m.Version == 17) {
			added = append(added, m)
		}
	}
	if len(added) != 3 {
		t.Fatal("missing bound signature recovery authority migrations")
	}
	migrate := func(service string, up bool) error {
		t.Helper()
		connection, err := f.root.Acquire(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer connection.Release()
		runner, err := migrations.NewRunner(connection.Conn())
		if err != nil {
			t.Fatal(err)
		}
		if up {
			return runner.Up(f.ctx, added, service)
		}
		return runner.Down(f.ctx, added, service, 1)
	}
	for _, service := range []string{"media", "admin", "platform"} {
		if err := migrate(service, false); err != nil {
			t.Fatalf("empty rollback for %s: %v", service, err)
		}
	}
	for _, service := range []string{"platform", "admin", "media"} {
		if err := migrate(service, true); err != nil {
			t.Fatalf("empty reinstall for %s: %v", service, err)
		}
	}
	assertBool := func(row pgx.Row, want bool) {
		t.Helper()
		var got bool
		if err := row.Scan(&got); err != nil || got != want {
			t.Fatalf("got %t want %t: %v", got, want, err)
		}
	}
	assertState := func(row pgx.Row, want string) {
		t.Helper()
		var got string
		if err := row.Scan(&got); err != nil || got != want {
			t.Fatalf("state got %q want %q: %v", got, want, err)
		}
	}
	assertDenied := func(err error, code string) {
		t.Helper()
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != code {
			t.Fatalf("SQLSTATE %s required: %v", code, err)
		}
	}
	when := func() time.Time {
		t.Helper()
		var timestamp time.Time
		if err := f.root.QueryRow(f.ctx, "SELECT clock_timestamp()").Scan(&timestamp); err != nil {
			t.Fatal(err)
		}
		return timestamp.UTC()
	}
	sum := func(ch string) string { return strings.Repeat(ch, 64) }
	changeID := func() string {
		d := sha256.Sum256([]byte(uuid.NewString()))
		return "change-" + hex.EncodeToString(d[:])
	}

	const recoveryRole = "planext4u_media_bound_restore_recovery_runtime"
	app := integrationfixture.RuntimePool(t, f.ctx, f.root, "planext4u_media_runtime")
	owner := integrationfixture.RuntimePool(t, f.ctx, f.root, "planext4u_media_owner")
	oldWorker := integrationfixture.RuntimePool(t, f.ctx, f.root, "planext4u_media_bound_erasure_runtime")
	recovery := integrationfixture.RuntimePool(t, f.ctx, f.root, recoveryRole)
	assertBool(f.root.QueryRow(f.ctx, `SELECT EXISTS(SELECT FROM pg_roles WHERE rolname=$1::text AND NOT
        (rolcanlogin OR rolinherit OR rolsuper OR rolcreaterole OR rolcreatedb OR rolreplication OR rolbypassrls))
        AND NOT EXISTS(SELECT FROM pg_auth_members WHERE $1::text::regrole::oid IN (roleid,member,grantor))`, recoveryRole), true)
	assertBool(recovery.QueryRow(f.ctx, `SELECT current_user=$1 AND has_schema_privilege(current_user,'media','USAGE')
        AND NOT has_schema_privilege(current_user,'admin','USAGE')
        AND to_regprocedure('media.claim_bound_delivery_signature_restore_recovery(uuid,text,uuid,text,uuid,text,uuid,bigint,text,text,uuid,text,uuid,integer)') IS NULL`, recoveryRole), true)

	legacy := f.closedDeliverySignature(f.subject, "IN", false)
	ns, journal, asset, incident := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	descriptor, journalDigest, checksum := sum("1"), sum("2"), sum("3")
	anchor, pending, checkpoint, inventory := sum("4"), sum("5"), sum("6"), sum("7")
	const version = "test-provider/version=="
	f.exec("INSERT INTO media.delivery_signature_storage_namespaces(id,tenant_id,country,descriptor_sha256) VALUES($1,$2,'IN',$3)", ns, f.tenant, descriptor)
	f.exec("INSERT INTO media.bound_delivery_signature_erasure_namespaces(namespace_id,journal_namespace_id,journal_descriptor_sha256,enabled) VALUES($1,$2,$3,true)", ns, journal, journalDigest)
	grant := []any{f.tenant, "IN", f.subject, legacy.ResourceID, asset, ns, descriptor}
	created := when()
	expires := created.Add(2 * time.Second)
	assertBool(app.QueryRow(f.ctx, createSignatureOriginal, append(grant, "image/png", checksum, int64(1024), created.Add(-time.Minute), expires)...), true)
	f.exec("UPDATE media.assets SET lifecycle_state='PENDING_SCAN',version=2,updated_at=clock_timestamp() WHERE id=$1", asset)
	assertBool(app.QueryRow(f.ctx, sealSignatureOriginal, append(grant, version, checksum)...), true)
	if wait := time.Until(expires.Add(100 * time.Millisecond)); wait > 0 {
		time.Sleep(wait)
	}
	retained := when()
	priorChange := changeID()
	journalManifest, err := json.Marshal([]map[string]any{{"asset_id": asset, "owner_id": f.subject, "task_id": legacy.ResourceID,
		"original_change_id": priorChange, "retained_revision": 3, "tombstone_revision": 4, "provider_version_id": version,
		"provider_checksum_sha256": checksum, "upload_expires_at": expires, "last_retained_at": expires,
		"anchor_sha256": anchor, "approval_change_id": priorChange, "policy_revision": int64(1),
		"evidence_id": f.proof, "catalog_sha256": erasurepolicy.CatalogFingerprint(), "authorized_at": retained, "cutoff_at": retained,
		"pending_sha256": pending, "verified_sha256": nil}})
	if err != nil {
		t.Fatal(err)
	}
	f.policy(0, 0)
	oldRequestAt := when()
	const begin = "SELECT media.begin_bound_delivery_signature_restore($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)"
	const configured = "SELECT media.bound_signature_restore_recovery_incident_configured($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)"
	const reapply = "SELECT media.reapply_bound_delivery_signature_restore_asset($1,$2,$3,$4,$5,$6,NULL,NULL)"
	const enqueue = "SELECT media.enqueue_bound_delivery_signature_restore_recovery($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)"
	const status = "SELECT media.bound_delivery_signature_restore_recovery_status($1,$2,$3)"
	const action = erasurepolicy.RecoverBoundDeliverySignatures
	gen := int64(7)
	ref := []any{f.tenant, "IN", ns, descriptor, journal, journalDigest, gen, checkpoint, inventory}
	assertState(owner.QueryRow(f.ctx, begin, append(ref, journalManifest, incident)...), "QUARANTINED")
	f.exec(`INSERT INTO media.bound_signature_restore_recovery_scopes(namespace_id,tenant_id,country,descriptor_sha256,journal_id,journal_descriptor_sha256)
        VALUES($1,$2,'IN',$3,$4,$5)`, ns, f.tenant, descriptor, journal, journalDigest)
	configArgs := []any{f.tenant, "IN", ns, descriptor, journal, journalDigest, incident, gen, checkpoint, inventory}
	assertBool(recovery.QueryRow(f.ctx, configured, configArgs...), false)
	f.exec("UPDATE media.bound_signature_restore_recovery_scopes SET enabled=true WHERE namespace_id=$1", ns)
	assertBool(recovery.QueryRow(f.ctx, configured, configArgs...), true)
	assertBool(recovery.QueryRow(f.ctx, configured, f.tenant, "NG", ns, descriptor, journal, journalDigest, incident, gen, checkpoint, inventory), false)
	assertBool(recovery.QueryRow(f.ctx, configured, f.tenant, "IN", ns, descriptor, uuid.NewString(), journalDigest, incident, gen, checkpoint, inventory), false)

	type approvalOptions struct {
		revision           int64
		requestAt          time.Time
		sameActor, noAudit bool
		adjustPayload      func(map[string]any)
	}
	payloadFor := func(revision int64) map[string]any {
		return map[string]any{"jurisdiction": "IN", "expected_revision": revision, "evidence_id": f.proof,
			"namespace_id": ns, "descriptor_sha256": descriptor, "restore_id": incident, "source_generation": gen,
			"source_checkpoint_sha256": checkpoint, "source_inventory_sha256": inventory, "asset_id": asset, "anchor_sha256": anchor,
			"prior_pending_sha256": pending}
	}
	approve := func(options approvalOptions) string {
		t.Helper()
		id, correlation := changeID(), uuid.NewString()
		requestAt := options.requestAt
		if requestAt.IsZero() {
			requestAt = when()
		}
		approved := f.approver.SubjectID
		if options.sameActor {
			approved = f.requester.SubjectID
		}
		payload := payloadFor(options.revision)
		if options.adjustPayload != nil {
			options.adjustPayload(payload)
		}
		command, err := json.Marshal(map[string]any{"domain": "POLICY", "action": action, "target_id": f.subject, "correlation_id": correlation, "payload": payload})
		if err != nil {
			t.Fatal(err)
		}
		f.exec(`INSERT INTO admin.changes(id,revision,tenant_id,country,command,risk,status,requested_by,approved_by,created_at,updated_at)
            VALUES($1,2,$2,'IN',$3,'HIGH','EXECUTED',$4,$5,$6,clock_timestamp())`, id, f.tenant, command, f.requester.SubjectID, approved, requestAt)
		if !options.noAudit {
			f.exec(`INSERT INTO admin.operation_events(tenant_id,country,actor_id,action,target_id,outcome,reason,correlation_id,created_at)
                VALUES($1,'IN',$2,$3,$4,'SUCCEEDED','FOUR_EYES_APPROVED',$5,clock_timestamp())`, f.tenant, approved, "POLICY."+action, f.subject, correlation)
		}
		return id
	}
	args := func(id string, revision int64) []any {
		return []any{f.tenant, "IN", f.subject, id, revision, f.proof, erasurepolicy.CatalogFingerprint(), ns, descriptor, incident,
			gen, checkpoint, inventory, asset, anchor, pending}
	}
	check := func(id string, revision int64, want string) {
		t.Helper()
		assertState(f.admin.QueryRow(f.ctx, enqueue, args(id, revision)...), want)
	}
	check(approve(approvalOptions{revision: 1}), 1, "BLOCKED")
	f.policy(1, 0)
	correct := approve(approvalOptions{revision: 2})
	check(correct, 2, "BLOCKED") // A restored READY row must first pass exact local reapplication.
	assertState(owner.QueryRow(f.ctx, reapply, f.tenant, "IN", ns, checkpoint, incident, asset), "TOMBSTONED")
	check(approve(approvalOptions{revision: 1}), 1, "BLOCKED")
	check(approve(approvalOptions{revision: 2, sameActor: true}), 2, "BLOCKED")
	check(approve(approvalOptions{revision: 2, noAudit: true}), 2, "BLOCKED")
	check(approve(approvalOptions{revision: 2, requestAt: oldRequestAt}), 2, "BLOCKED")
	check(approve(approvalOptions{revision: 2, adjustPayload: func(payload map[string]any) { payload["prior_pending_sha256"] = sum("8") }}), 2, "BLOCKED")
	check(approve(approvalOptions{revision: 2, adjustPayload: func(payload map[string]any) { payload["asset_id"] = uuid.NewString() }}), 2, "BLOCKED")

	var denied string
	assertDenied(recovery.QueryRow(f.ctx, enqueue, args(correct, 2)...).Scan(&denied), "42501")
	assertDenied(oldWorker.QueryRow(f.ctx, enqueue, args(correct, 2)...).Scan(&denied), "42501")
	assertDenied(app.QueryRow(f.ctx, enqueue, args(correct, 2)...).Scan(&denied), "42501")
	assertDenied(recovery.QueryRow(f.ctx, status, f.tenant, "IN", correct).Scan(&denied), "42501")
	assertDenied(recovery.QueryRow(f.ctx, "SELECT reservation_record FROM media.bound_signature_restore_recovery_requests").Scan(&denied), "42501")
	assertDenied(recovery.QueryRow(f.ctx, "SELECT media.claim_bound_delivery_signature_erasure($1,'IN',$2,$3,$4,1)",
		f.tenant, ns, descriptor, uuid.NewString()).Scan(&denied), "42501")
	assertBool(oldWorker.QueryRow(f.ctx, "SELECT media.claim_bound_delivery_signature_erasure($1,'IN',$2,$3,$4,1) IS NULL",
		f.tenant, ns, descriptor, uuid.NewString()), true)

	// Submit the real routed Admin action after the restore incident exists.
	// Its proposal timestamp uses the application clock and the audit uses the DB clock.
	f.now = when()
	command := adminops.Command{Domain: adminops.DomainPolicy, Action: action, TargetID: f.subject,
		Reason: "Synthetic retained-original restore recovery", CorrelationID: "restore-recovery-" + uuid.NewString(),
		Payload: payloadFor(2)}
	if _, err := f.ops.Submit(f.requester, command); !errors.Is(err, adminops.ErrForbidden) {
		t.Fatalf("recovery action must be disabled by default: %v", err)
	}
	f.registry.SetBoundDeliverySignatureRestoreRecoveryEnabled(true)
	f.live.SetBoundDeliverySignatureRestoreRecoveryEnabled(true)
	if err := f.registry.Ready(f.ctx); err != nil {
		t.Fatalf("exact Admin role is missing recovery authority: %v", err)
	}
	fractional := command
	fractional.CorrelationID += "-fractional"
	fractional.Payload = payloadFor(2)
	fractional.Payload["source_generation"] = json.Number("9007199254740990.5")
	if _, err := f.ops.Submit(f.requester, fractional); !errors.Is(err, adminops.ErrInvalidRequest) {
		t.Fatalf("fractional generation was accepted after numeric rounding: %v", err)
	}
	proposal, err := f.ops.Submit(f.requester, command)
	if err != nil || proposal.Status != adminops.StatusPending || !strings.HasPrefix(proposal.ID, "change-") ||
		len(proposal.ID) != 71 {
		t.Fatalf("recovery action did not use the governed execution id: %v", err)
	}
	if _, err := f.ops.Approve(f.requester, proposal.ID, proposal.Revision); !errors.Is(err, adminops.ErrFourEyesRequired) {
		t.Fatalf("same-person approval got %v", err)
	}

	hold := uuid.NewString()
	f.apply(erasurepolicy.PlaceHold, hold, map[string]any{"jurisdiction": "IN", "expected_revision": 0, "subject_id": f.subject,
		"field_id": erasurepolicy.PrivateMediaField, "evidence_id": f.proof, "reason_code": "LEGAL_REVIEW"})
	check(correct, 2, "BLOCKED")
	if _, err := f.ops.Approve(f.approver, proposal.ID, proposal.Revision); !errors.Is(err, adminops.ErrErasureExecutionBlocked) {
		t.Fatalf("current hold should roll back routed approval: %v", err)
	}
	assertBool(f.root.QueryRow(f.ctx, `SELECT EXISTS (SELECT FROM admin.changes
		WHERE id=$1 AND status='PENDING_APPROVAL' AND revision=$2 AND approved_by IS NULL)
		AND NOT EXISTS (SELECT FROM admin.operation_events WHERE correlation_id=$3 AND reason='FOUR_EYES_APPROVED')
		AND NOT EXISTS (SELECT FROM media.bound_signature_restore_recovery_requests WHERE change_id=$1)`,
		proposal.ID, proposal.Revision, proposal.Command.CorrelationID), true)
	releaseEvidence := uuid.NewString()
	f.apply(erasurepolicy.RegisterEvidence, releaseEvidence, map[string]any{"jurisdiction": "IN", "expected_revision": 0,
		"reference": uuid.NewString(), "sha256": sum("a")})
	f.apply(erasurepolicy.ReleaseHold, hold, map[string]any{"jurisdiction": "IN", "expected_revision": 1, "evidence_id": releaseEvidence})
	locked, err := f.root.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer locked.Rollback(f.ctx)
	var lockedAsset string
	if err := locked.QueryRow(f.ctx, "SELECT id::text FROM media.assets WHERE id=$1 FOR UPDATE", asset).Scan(&lockedAsset); err != nil {
		t.Fatal(err)
	}
	check(correct, 2, "BLOCKED")
	if err := locked.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}

	approved, err := f.ops.Approve(f.approver, proposal.ID, proposal.Revision)
	if err != nil || approved.Status != adminops.StatusExecuted || approved.ApprovedBy != f.approver.SubjectID ||
		approved.Revision != proposal.Revision+1 {
		t.Fatalf("independent routed approval did not commit PREPARED: status=%q err=%v", approved.Status, err)
	}
	replayed, err := f.ops.Approve(f.approver, proposal.ID, proposal.Revision)
	if err != nil || replayed.ID != approved.ID || replayed.Revision != approved.Revision {
		t.Fatalf("routed approval acknowledgement replay changed its receipt: %v", err)
	}
	assertBool(f.root.QueryRow(f.ctx, `SELECT count(*)=1 FROM admin.operation_events
		WHERE correlation_id=$1 AND actor_id=$2 AND reason='FOUR_EYES_APPROVED'`,
		proposal.Command.CorrelationID, f.approver.SubjectID), true)
	correct = proposal.ID
	check(correct, 2, "PREPARED")
	check(correct, 2, "PREPARED")
	check(approve(approvalOptions{revision: 2}), 2, "BLOCKED")
	assertState(f.admin.QueryRow(f.ctx, status, f.tenant, "IN", correct), "PREPARED")
	guard := func(context.Context, pgx.Tx) error { return nil }
	bound := erasurepolicy.Scope{TenantID: f.tenant, IssuingCountry: "IN"}
	if state, err := f.registry.BoundDeliverySignatureRestoreRecoveryStatus(f.ctx, bound, correct, guard); err != nil || state != "PREPARED" {
		t.Fatalf("governed status did not expose the exact reservation: %v", err)
	}
	bound.IssuingCountry = "NG"
	if state, err := f.registry.BoundDeliverySignatureRestoreRecoveryStatus(f.ctx, bound, correct, guard); !errors.Is(err, erasurepolicy.ErrJobNotFound) || state != "" {
		t.Fatalf("governed status leaked the other country's reservation: %v", err)
	}
	var foreign *string
	if err := f.admin.QueryRow(f.ctx, status, f.tenant, "NG", correct).Scan(&foreign); err != nil || foreign != nil {
		t.Fatalf("status leaked: %v", err)
	}
	assertBool(f.root.QueryRow(f.ctx, `SELECT EXISTS(SELECT FROM media.bound_signature_restore_recovery_requests
        WHERE change_id=$1 AND asset_id=$2 AND reservation_sha256=encode(sha256(convert_to(reservation_record,'UTF8')),'hex')
            AND retention_cutoff<prepared_at)
        AND NOT EXISTS(SELECT FROM media.bound_delivery_signature_erasure_jobs WHERE asset_id=$2)
        AND NOT EXISTS(SELECT FROM admin.changes WHERE id=$3)
        AND EXISTS(SELECT FROM media.assets WHERE id=$2 AND status='DELETED' AND version=4)`, correct, asset, priorChange), true)
	_, err = f.root.Exec(f.ctx, "UPDATE media.bound_signature_restore_recovery_requests SET policy_revision=99 WHERE change_id=$1", correct)
	assertDenied(err, "P4M01")
	if err := migrate("media", false); err == nil || !strings.Contains(err.Error(), "authority prevents downgrade") {
		t.Fatalf("occupied rollback: %v", err)
	}
	if err := migrate("admin", false); err == nil || !strings.Contains(err.Error(), "prevents downgrade") &&
		!strings.Contains(err.Error(), "cannot discard") {
		t.Fatalf("approval rollback: %v", err)
	}

	f.exec("UPDATE media.bound_signature_restore_recovery_scopes SET enabled=false WHERE namespace_id=$1", ns)
	assertBool(recovery.QueryRow(f.ctx, configured, configArgs...), false)
	check(correct, 2, "BLOCKED")
	f.exec("UPDATE media.bound_signature_restore_recovery_scopes SET enabled=true WHERE namespace_id=$1", ns)
	assertState(owner.QueryRow(f.ctx, begin, f.tenant, "IN", ns, descriptor, journal, journalDigest, gen+1, sum("9"), sum("a"), journalManifest, uuid.NewString()), "QUARANTINED")
	assertBool(recovery.QueryRow(f.ctx, configured, configArgs...), false)
	check(correct, 2, "BLOCKED")
	assertState(f.admin.QueryRow(f.ctx, status, f.tenant, "IN", correct), "PREPARED")
}

// Earlier Media fixtures reverse their own empty migration before checking
// behavior. Remove this dependent schema around that isolated rehearsal.
func (f *expiredErasureFixture) removeBoundSignatureRestoreRecoveryForRehearsal() func() {
	f.t.Helper()
	reapplyLeases := f.removeMediaMigrationForRehearsal(18, "media.bound_signature_restore_recovery_leases")
	reapplyAuthority := f.removeMediaMigrationForRehearsal(17, "media.bound_signature_restore_recovery_requests")
	return func() {
		reapplyAuthority()
		reapplyLeases()
	}
}

func (f *expiredErasureFixture) removeMediaMigrationForRehearsal(version int64, table string) func() {
	f.t.Helper()
	var installed bool
	if err := f.root.QueryRow(f.ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&installed); err != nil {
		f.t.Fatal(err)
	}
	if !installed {
		return func() {}
	}
	if err := f.mediaMigration(f.ctx, version, false); err != nil {
		f.t.Fatalf("empty Media%d could not roll back: %v", version, err)
	}
	return func() {
		f.t.Helper()
		if err := f.mediaMigration(f.ctx, version, true); err != nil {
			f.t.Fatalf("empty Media%d could not reinstall: %v", version, err)
		}
	}
}
