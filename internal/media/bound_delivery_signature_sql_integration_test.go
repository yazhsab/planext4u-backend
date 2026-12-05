//go:build integration

package media_test

import (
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
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

func TestPostgresBoundDeliverySignatureSQLAuthority(t *testing.T) {
	const key = "BOUND_DELIVERY_SIGNATURE_SQL_DATABASE_TEST_URL"
	if dsn := os.Getenv(key); dsn != "" {
		target, err := url.Parse(dsn)
		if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") || !strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("bound signature authority requires a disposable local database")
		}
	}
	f := newExpiredErasureFixture(t, key)
	reapplyRecovery := f.removeBoundSignatureRestoreRecoveryForRehearsal()
	var restoreInstalled bool
	if err := f.root.QueryRow(f.ctx, `SELECT to_regclass('media.bound_delivery_signature_restore_sessions') IS NOT NULL`).Scan(&restoreInstalled); err != nil {
		t.Fatal(err)
	}
	if restoreInstalled {
		if err := f.mediaMigration(f.ctx, 16, false); err != nil {
			t.Fatalf("empty Media16 could not roll back: %v", err)
		}
	}
	if err := f.mediaMigration(f.ctx, 15, false); err != nil {
		t.Fatalf("empty rollback: %v", err)
	}
	if err := f.mediaMigration(f.ctx, 15, true); err != nil {
		t.Fatalf("empty reinstall: %v", err)
	}
	if restoreInstalled {
		if err := f.mediaMigration(f.ctx, 16, true); err != nil {
			t.Fatalf("empty Media16 could not reinstall: %v", err)
		}
	}
	reapplyRecovery()
	app := integrationfixture.RuntimePool(t, f.ctx, f.root, "planext4u_media_runtime")
	worker := integrationfixture.RuntimePool(t, f.ctx, f.root, "planext4u_media_bound_erasure_runtime")
	legacy := f.closedDeliverySignature(f.subject, "IN", false)
	ns, journal, asset := uuid.NewString(), uuid.NewString(), uuid.NewString()
	fingerprint, journalFingerprint, checksum := strings.Repeat("1", 64), strings.Repeat("2", 64), strings.Repeat("3", 64)
	args := []any{f.tenant, "IN", f.subject, legacy.ResourceID, asset, ns, fingerprint}
	assertBool := func(row pgx.Row, want bool) {
		t.Helper()
		var got bool
		if err := row.Scan(&got); err != nil || got != want {
			t.Fatalf("bool got %t want %t err=%v", got, want, err)
		}
	}
	assertStatus := func(change, want string) {
		t.Helper()
		var got string
		if err := f.admin.QueryRow(f.ctx, `SELECT media.bound_delivery_signature_erasure_status($1,'IN',$2)`, f.tenant, change).Scan(&got); err != nil || got != want {
			t.Fatalf("status got %q want %q err=%v", got, want, err)
		}
	}
	denied := func(err error) {
		t.Helper()
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "42501" {
			t.Fatalf("ACL must deny: %v", err)
		}
	}
	digest := func(body string) string { d := sha256.Sum256([]byte(body)); return hex.EncodeToString(d[:]) }
	f.exec(`INSERT INTO media.delivery_signature_storage_namespaces(id,tenant_id,country,descriptor_sha256) VALUES($1,$2,'IN',$3)`, ns, f.tenant, fingerprint)
	f.exec(`INSERT INTO media.bound_delivery_signature_erasure_namespaces(namespace_id,journal_namespace_id,journal_descriptor_sha256) VALUES($1,$2,$3)`, ns, journal, journalFingerprint)
	const ready = `SELECT media.bound_delivery_signature_erasure_ready($1,$2,$3,$4,$5,$6)`
	readyArgs := []any{f.tenant, "IN", ns, fingerprint, journal, journalFingerprint}
	assertBool(worker.QueryRow(f.ctx, ready, readyArgs...), false)
	f.exec(`UPDATE media.bound_delivery_signature_erasure_namespaces SET enabled=true WHERE namespace_id=$1`, ns)
	assertBool(worker.QueryRow(f.ctx, ready, readyArgs...), true)
	assertBool(worker.QueryRow(f.ctx, ready, f.tenant, "NG", ns, fingerprint, journal, journalFingerprint), false)
	var got bool
	denied(app.QueryRow(f.ctx, ready, readyArgs...).Scan(&got))
	_, err := worker.Exec(f.ctx, `SELECT id FROM media.assets LIMIT 1`)
	denied(err)
	_, err = worker.Exec(f.ctx, `SELECT asset_id FROM media.bound_delivery_signature_erasure_jobs LIMIT 1`)
	denied(err)
	var observed time.Time
	if err = f.root.QueryRow(f.ctx, `SELECT clock_timestamp()`).Scan(&observed); err != nil {
		t.Fatal(err)
	}
	created, expires := observed.Add(-time.Minute), observed.Add(2*time.Second)
	assertBool(app.QueryRow(f.ctx, createSignatureOriginal, append(args, "image/png", checksum, int64(1024), created, expires)...), true)
	f.exec(`UPDATE media.assets SET lifecycle_state='PENDING_SCAN',version=2,updated_at=clock_timestamp() WHERE id=$1`, asset)
	const provider = "test-version/ready=="
	assertBool(app.QueryRow(f.ctx, sealSignatureOriginal, append(args, provider, checksum)...), true)
	if time.Now().Before(expires.Add(time.Second)) {
		time.Sleep(time.Until(expires.Add(time.Second)) + 25*time.Millisecond)
	}
	f.policy(0, 0)
	const enqueue = `SELECT media.enqueue_bound_delivery_signature_erasure($1,'IN',$2,$3,$4,$5,$6,$7,$8)`
	const action = "ERASE_BOUND_DELIVERY_SIGNATURE_VERSIONS"
	approve := func(revision int, valid bool) string {
		t.Helper()
		id := "change-" + digest(uuid.NewString())
		correlation := uuid.NewString()
		payload := map[string]any{"jurisdiction": "IN", "expected_revision": revision, "evidence_id": f.proof, "namespace_id": ns, "descriptor_sha256": fingerprint}
		if !valid {
			payload["descriptor_sha256"] = journalFingerprint
		}
		command, _ := json.Marshal(map[string]any{"domain": "POLICY", "action": action, "target_id": f.subject, "correlation_id": correlation, "payload": payload})
		f.exec(`INSERT INTO admin.changes(id,revision,tenant_id,country,command,risk,status,requested_by,approved_by,created_at,updated_at)
            VALUES($1,2,$2,'IN',$3,'HIGH','EXECUTED',$4,$5,clock_timestamp(),clock_timestamp())`, id, f.tenant, command, f.requester.SubjectID, f.approver.SubjectID)
		f.exec(`INSERT INTO admin.operation_events(tenant_id,country,actor_id,action,target_id,outcome,reason,correlation_id,created_at)
            VALUES($1,'IN',$2,$3,$4,'SUCCEEDED','FOUR_EYES_APPROVED',$5,clock_timestamp())`, f.tenant, f.approver.SubjectID, "POLICY."+action, f.subject, correlation)
		return id
	}
	runEnqueue := func(id string, revision int, want string) {
		t.Helper()
		var status string
		if err := f.admin.QueryRow(f.ctx, enqueue, f.tenant, f.subject, id, revision, f.proof, erasurepolicy.CatalogFingerprint(), ns, fingerprint).Scan(&status); err != nil || status != want {
			t.Fatalf("enqueue status %q want %q: %v", status, want, err)
		}
	}
	runEnqueue(approve(1, false), 1, "BLOCKED")
	id := approve(1, true)
	runEnqueue(id, 1, "QUEUED")
	runEnqueue(id, 1, "QUEUED")
	assertStatus(id, "QUEUED")
	assertBool(f.root.QueryRow(f.ctx, `SELECT (SELECT status='DELETED' AND version=4 FROM media.assets WHERE id=$1)
        AND (SELECT status='READY' FROM media.assets WHERE id=$2)
        AND NOT EXISTS (SELECT 1 FROM media.unused_delivery_signature_erasure_jobs WHERE asset_id=$1)`, asset, legacy.ID), true)
	var oldClaim *string
	if err = app.QueryRow(f.ctx, `SELECT media.claim_unused_delivery_signature_erasure($1,1)::text`, uuid.NewString()).Scan(&oldClaim); err != nil || oldClaim != nil {
		t.Fatalf("legacy worker saw bound job: %v", err)
	}
	const claim = `SELECT media.claim_bound_delivery_signature_erasure($1,$2,$3,$4,$5,1)::text`
	token := uuid.NewString()
	var claimed *string
	denied(app.QueryRow(f.ctx, claim, f.tenant, "IN", ns, fingerprint, token).Scan(&claimed))
	if err = worker.QueryRow(f.ctx, claim, f.tenant, "IN", ns, fingerprint, token).Scan(&claimed); err != nil || claimed == nil || *claimed != asset {
		t.Fatalf("claim exact bound asset: %v", err)
	}
	assertStatus(id, "RUNNING")
	type auth struct {
		reservation, attempt, reservationHash, attemptHash, approval, version, checksum, journal, journalHash string
		authorized, cutoff                                                                                    time.Time
	}
	authorize := func(token string) (auth, error) {
		var a auth
		err := worker.QueryRow(f.ctx, `SELECT reservation_record,attempt_record,reservation_sha256,attempt_sha256,authority_change_id,
            provider_version_id,provider_checksum_sha256,journal_namespace_id::text,journal_descriptor_sha256,authorized_at,cutoff
            FROM media.authorize_bound_delivery_signature_erasure_job($1,$2,1)`, asset, token).
			Scan(&a.reservation, &a.attempt, &a.reservationHash, &a.attemptHash, &a.approval, &a.version, &a.checksum, &a.journal, &a.journalHash, &a.authorized, &a.cutoff)
		return a, err
	}
	first, err := authorize(token)
	if err != nil || first.version != provider || first.checksum != checksum || first.journal != journal || first.journalHash != journalFingerprint ||
		first.approval != id || first.reservationHash != digest(first.reservation) || first.attemptHash != digest(first.attempt) || !first.authorized.Equal(first.cutoff) {
		t.Fatalf("exact frozen authorization: %v", err)
	}
	secondRead, err := authorize(token)
	if err != nil || secondRead != first {
		t.Fatalf("attempt changed with same lease: %v", err)
	}
	const finish = `SELECT media.finish_bound_delivery_signature_erasure($1,$2,1,$3,$4,$5,$6,$7)`
	pendingReceipt, verifiedReceipt := strings.Repeat("a", 64), strings.Repeat("b", 64)
	assertBool(worker.QueryRow(f.ctx, finish, asset, token, "VERIFIED", id, first.attemptHash, pendingReceipt, nil), false)
	assertBool(worker.QueryRow(f.ctx, finish, asset, token, "VERIFIED", id, checksum, pendingReceipt, verifiedReceipt), false)
	f.policy(1, 0)
	assertBool(worker.QueryRow(f.ctx, finish, asset, token, "VERIFIED", id, first.attemptHash, pendingReceipt, verifiedReceipt), false)
	assertBool(worker.QueryRow(f.ctx, finish, asset, token, "BLOCKED", nil, nil, nil, nil), true)
	secondID := approve(2, true)
	runEnqueue(secondID, 2, "QUEUED")
	newToken := uuid.NewString()
	if err = worker.QueryRow(f.ctx, claim, f.tenant, "IN", ns, fingerprint, newToken).Scan(&claimed); err != nil || claimed == nil || *claimed != asset {
		t.Fatalf("renew bound asset: %v", err)
	}
	renewed, err := authorize(newToken)
	if err != nil || renewed.approval != secondID || renewed.attemptHash == first.attemptHash || renewed.reservationHash != first.reservationHash {
		t.Fatalf("renewal changed scope or did not change attempt: %v", err)
	}
	assertBool(worker.QueryRow(f.ctx, finish, asset, newToken, "VERIFIED", secondID, renewed.attemptHash, pendingReceipt, verifiedReceipt), true)
	assertStatus(id, "VERIFIED")
	assertStatus(secondID, "VERIFIED")
	assertBool(f.root.QueryRow(f.ctx, `SELECT count(*)=1 AND bool_and(verified_attempt_sha256=$2 AND pending_journal_receipt_sha256=$3
        AND verified_journal_receipt_sha256=$4) FROM media.bound_delivery_signature_erasure_jobs WHERE asset_id=$1`, asset, renewed.attemptHash, pendingReceipt, verifiedReceipt), true)
	if err := f.mediaMigration(f.ctx, 15, false); err == nil || !strings.Contains(err.Error(), "provenance prevents downgrade") {
		t.Fatalf("occupied downgrade unexpectedly allowed: %v", err)
	}
	if restoreInstalled {
		// Repeat on a distinct exact asset, with a real queued Media15 job in the restored snapshot.
		makeReadyBoundAsset := func() (string, time.Time) {
			t.Helper()
			id := uuid.NewString()
			grant := append(append([]any{}, args[:4]...), id, ns, fingerprint)
			var createdAt time.Time
			if err := f.root.QueryRow(f.ctx, "SELECT clock_timestamp()").Scan(&createdAt); err != nil {
				t.Fatal(err)
			}
			expires := createdAt.Add(2 * time.Second)
			assertBool(app.QueryRow(f.ctx, createSignatureOriginal, append(grant, "image/png", checksum, int64(1024),
				createdAt.Add(-time.Minute), expires)...), true)
			f.exec("UPDATE media.assets SET lifecycle_state='PENDING_SCAN',version=2,updated_at=clock_timestamp() WHERE id=$1", id)
			assertBool(app.QueryRow(f.ctx, sealSignatureOriginal, append(grant, provider, checksum)...), true)
			if wait := time.Until(expires.Add(1050 * time.Millisecond)); wait > 0 {
				time.Sleep(wait)
			}
			return id, expires
		}
		restored, newExpires := makeReadyBoundAsset()
		restoredRequest := approve(2, true)
		runEnqueue(restoredRequest, 2, "QUEUED")
		staleToken := uuid.NewString()
		if err := worker.QueryRow(f.ctx, claim, f.tenant, "IN", ns, fingerprint, staleToken).Scan(&claimed); err != nil || claimed == nil || *claimed != restored {
			t.Fatalf("exact restored job was not claimed before quarantine: %v", err)
		}
		var lastRetained time.Time
		if err := f.root.QueryRow(f.ctx, `SELECT last_retained_at,leased_at FROM media.bound_delivery_signature_erasure_jobs WHERE asset_id=$1`, restored).
			Scan(&lastRetained, &observed); err != nil {
			t.Fatal(err)
		}
		payload, err := json.Marshal([]map[string]any{{"asset_id": restored, "owner_id": f.subject, "task_id": legacy.ResourceID,
			"original_change_id": restoredRequest, "retained_revision": 3, "tombstone_revision": 4, "provider_version_id": provider,
			"provider_checksum_sha256": checksum, "upload_expires_at": newExpires.UTC(), "last_retained_at": lastRetained.UTC(),
			"anchor_sha256": strings.Repeat("c", 64), "approval_change_id": restoredRequest, "policy_revision": 2,
			"evidence_id": f.proof, "catalog_sha256": erasurepolicy.CatalogFingerprint(), "authorized_at": observed.UTC(),
			"cutoff_at": observed.UTC(), "pending_sha256": pendingReceipt, "verified_sha256": verifiedReceipt}})
		if err != nil {
			t.Fatal(err)
		}
		restoreID, checkpoint, inventory := uuid.NewString(), strings.Repeat("d", 64), strings.Repeat("e", 64)
		owner := integrationfixture.RuntimePool(t, f.ctx, f.root, "planext4u_media_owner")
		var restoreStatus string
		if err := owner.QueryRow(f.ctx, `SELECT media.begin_bound_delivery_signature_restore($1,'IN',$2,$3,$4,$5,1,$6,$7,$8,$9)`,
			f.tenant, ns, fingerprint, journal, journalFingerprint, checkpoint, inventory, payload, restoreID).Scan(&restoreStatus); err != nil || restoreStatus != "QUARANTINED" {
			t.Fatalf("begin durable quarantine: %q %v", restoreStatus, err)
		}
		if err := owner.QueryRow(f.ctx, `SELECT media.reapply_bound_delivery_signature_restore_asset($1,'IN',$2,$3,$4,$5,$6,clock_timestamp())`,
			f.tenant, ns, checkpoint, restoreID, restored, strings.Repeat("f", 64)).Scan(&restoreStatus); err != nil || restoreStatus != "RECONCILED" {
			t.Fatalf("reconcile existing exact v4 without replacing original approval: %q %v", restoreStatus, err)
		}
		if err := owner.QueryRow(f.ctx, `SELECT media.finish_bound_delivery_signature_restore($1,'IN',$2,$3,$4)`,
			f.tenant, ns, checkpoint, restoreID).Scan(&restoreStatus); err != nil || restoreStatus != "RELEASED" {
			t.Fatalf("release exact prior v4: %q %v", restoreStatus, err)
		}
		assertStatus(restoredRequest, "BLOCKED")
		assertBool(worker.QueryRow(f.ctx, `SELECT count(*)=0 FROM media.authorize_bound_delivery_signature_erasure_job($1,$2,1)`, restored, staleToken), true)
		f.exec(`UPDATE media.bound_delivery_signature_erasure_jobs SET leased_at=clock_timestamp()-interval '2 minutes',
			lease_until=clock_timestamp()-interval '30 seconds',next_attempt_at=clock_timestamp()-interval '1 minute' WHERE asset_id=$1`, restored)
		assertBool(worker.QueryRow(f.ctx, `SELECT media.claim_bound_delivery_signature_erasure($1,'IN',$2,$3,$4,1) IS NULL`,
			f.tenant, ns, fingerprint, uuid.NewString()), true)
		assertBool(f.root.QueryRow(f.ctx, `SELECT completed_at IS NULL AND lease_token=$2 FROM media.bound_delivery_signature_erasure_jobs WHERE asset_id=$1`,
			restored, staleToken), true)

		var priorJob string
		if err := f.root.QueryRow(f.ctx, `SELECT to_jsonb(j)::text FROM media.bound_delivery_signature_erasure_jobs j WHERE asset_id=$1`, restored).
			Scan(&priorJob); err != nil {
			t.Fatal(err)
		}
		later, _ := makeReadyBoundAsset()
		laterRequest := approve(2, true)
		runEnqueue(laterRequest, 2, "QUEUED")
		assertStatus(laterRequest, "QUEUED")
		assertStatus(restoredRequest, "BLOCKED")
		assertBool(f.root.QueryRow(f.ctx, `SELECT EXISTS (SELECT FROM media.bound_delivery_signature_erasure_jobs WHERE asset_id=$1 AND request_id=$2)
			AND EXISTS (SELECT FROM media.bound_delivery_signature_erasure_approvals WHERE change_id=$2 AND request_id=$2)
			AND EXISTS (SELECT FROM media.bound_delivery_signature_erasure_jobs j WHERE asset_id=$3 AND to_jsonb(j)::text=$4)`,
			later, laterRequest, restored, priorJob), true)
		if err := worker.QueryRow(f.ctx, claim, f.tenant, "IN", ns, fingerprint, uuid.NewString()).Scan(&claimed); err != nil || claimed == nil || *claimed != later {
			t.Fatalf("worker could not claim the fresh same-rider reservation: %v", err)
		}
	}
}
