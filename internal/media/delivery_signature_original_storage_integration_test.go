//go:build integration

package media_test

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
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

const (
	createSignatureOriginal = `SELECT media.create_delivery_signature_original_upload($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`
	sealSignatureOriginal   = `SELECT media.seal_delivery_signature_original_upload($1,$2,$3,$4,$5,$6,$7,$8,$9)`
	closeSignatureOriginal  = `SELECT media.close_delivery_signature_original_upload($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`
	readSignatureOriginal   = `SELECT namespace_id::text,descriptor_sha256,original_key,grant_created_at,grant_expires_at,
		provider_version_id,provider_checksum_sha256,sealed_at FROM media.read_delivery_signature_original_storage($1,$2,$3,$4,$5)`
	signatureNamespaceReady = `SELECT media.delivery_signature_original_namespace_ready($1,$2,$3,$4)`
	signatureScopeRequired  = `SELECT media.delivery_signature_original_scope_required($1,$2)`
)

func TestPostgresDeliverySignatureOriginalStorage(t *testing.T) {
	const key = "DELIVERY_SIGNATURE_ORIGINAL_STORAGE_DATABASE_TEST_URL"
	if dsn := os.Getenv(key); dsn != "" {
		target, err := url.Parse(dsn)
		if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") ||
			!strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("signature origin requires a disposable local authority database")
		}
	}
	f := newExpiredErasureFixture(t, key)
	f.enableUnusedSignatureErasure()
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
	var boundQueueInstalled bool
	if err := f.root.QueryRow(f.ctx, `SELECT to_regclass('media.bound_delivery_signature_erasure_jobs') IS NOT NULL`).Scan(&boundQueueInstalled); err != nil {
		t.Fatal(err)
	}
	if boundQueueInstalled {
		if err := f.mediaMigration(f.ctx, 15, false); err != nil {
			t.Fatalf("empty Media15 could not roll back: %v", err)
		}
	}
	if err := f.mediaMigration(f.ctx, 14, false); err != nil {
		t.Fatalf("empty Media14 could not roll back: %v", err)
	}
	if err := f.mediaMigration(f.ctx, 14, true); err != nil {
		t.Fatalf("empty Media14 could not reinstall: %v", err)
	}
	if boundQueueInstalled {
		if err := f.mediaMigration(f.ctx, 15, true); err != nil {
			t.Fatalf("empty Media15 could not reinstall: %v", err)
		}
	}
	if restoreInstalled {
		if err := f.mediaMigration(f.ctx, 16, true); err != nil {
			t.Fatalf("empty Media16 could not reinstall: %v", err)
		}
	}
	reapplyRecovery()
	runtime := integrationfixture.RuntimePool(t, f.ctx, f.root, "planext4u_media_runtime")
	owner := integrationfixture.RuntimePool(t, f.ctx, f.root, "planext4u_media_owner")
	legacy := f.closedDeliverySignature(f.subject, "IN", false)
	task, namespace, foreign := legacy.ResourceID, uuid.NewString(), uuid.NewString()
	digest, checksum := strings.Repeat("b", 64), strings.Repeat("c", 64)
	scope := func(asset string) []any { return []any{f.tenant, "IN", f.subject, task, asset} }
	authority := func(asset string) []any { return append(scope(asset), namespace, digest) }
	allowed := func(row pgx.Row, want bool) {
		t.Helper()
		var got bool
		if err := row.Scan(&got); err != nil || got != want {
			t.Fatalf("scope result %t, want %t: %v", got, want, err)
		}
	}
	code := func(err error, want string) {
		t.Helper()
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != want {
			t.Fatalf("SQLSTATE wanted %s: %v", want, err)
		}
	}
	type binding struct {
		namespace, descriptor, key string
		created, expires           time.Time
		version, checksum          *string
		sealed                     *time.Time
	}
	lookup := func(args ...any) (binding, error) {
		var b binding
		err := runtime.QueryRow(f.ctx, readSignatureOriginal, args...).Scan(&b.namespace, &b.descriptor, &b.key,
			&b.created, &b.expires, &b.version, &b.checksum, &b.sealed)
		return b, err
	}
	noBinding := func(args ...any) {
		t.Helper()
		if _, err := lookup(args...); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("unbound or foreign scope returned a binding: %v", err)
		}
	}
	allowed(runtime.QueryRow(f.ctx, signatureScopeRequired, f.tenant, "IN"), false)
	allowed(runtime.QueryRow(f.ctx, signatureNamespaceReady, f.tenant, "IN", namespace, digest), false)
	noBinding(scope(legacy.ID)...)
	const provision = `INSERT INTO media.delivery_signature_storage_namespaces(id,tenant_id,country,descriptor_sha256) VALUES($1,$2,$3,$4)`
	_, err := runtime.Exec(f.ctx, provision, namespace, f.tenant, "IN", digest)
	code(err, "42501")
	const oldGrant = `INSERT INTO media.assets(id,tenant_id,country,owner_id,resource_id,object_key,content_type,size_bytes,checksum_sha256,
		status,classification,purpose,lifecycle_state,created_at,updated_at,upload_expires_at,version)
		VALUES($1,$2,'IN',$3,$4,'tenants/'||$2::uuid::text||'/owners/'||$3::text||'/media/'||$1::uuid::text,
		'image/png',4096,repeat('c',64),'PENDING','CONFIDENTIAL','DELIVERY_SIGNATURE','PENDING_UPLOAD',now(),now(),now()+interval '10 minutes',1)`
	oldArgs := []any{uuid.NewString(), f.tenant, f.subject, task}
	oldWriter, err := runtime.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer oldWriter.Rollback(f.ctx)
	if _, err = oldWriter.Exec(f.ctx, oldGrant, oldArgs...); err != nil {
		t.Fatal(err)
	}
	_, err = owner.Exec(f.ctx, provision, namespace, f.tenant, "IN", digest)
	code(err, "P4M01")
	if err = oldWriter.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}
	provisioner, err := owner.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer provisioner.Rollback(f.ctx)
	if _, err = provisioner.Exec(f.ctx, provision, namespace, f.tenant, "IN", digest); err != nil {
		t.Fatal(err)
	}
	_, err = runtime.Exec(f.ctx, oldGrant, oldArgs...)
	code(err, "P4M01")
	if err = provisioner.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	_, err = runtime.Exec(f.ctx, oldGrant, oldArgs...)
	code(err, "P4M01")
	noBinding(scope(oldArgs[0].(string))...)
	allowed(runtime.QueryRow(f.ctx, `SELECT NOT EXISTS (SELECT 1 FROM media.assets WHERE id=$1)`, oldArgs[0]), true)
	allowed(runtime.QueryRow(f.ctx, signatureScopeRequired, f.tenant, "IN"), true)
	allowed(runtime.QueryRow(f.ctx, signatureScopeRequired, f.tenant, "NG"), false)
	allowed(runtime.QueryRow(f.ctx, signatureNamespaceReady, f.tenant, "IN", namespace, digest), true)
	allowed(runtime.QueryRow(f.ctx, signatureNamespaceReady, foreign, "IN", namespace, digest), false)
	allowed(runtime.QueryRow(f.ctx, signatureNamespaceReady, f.tenant, "IN", namespace, checksum), false)
	var inaccessible bool
	code(f.admin.QueryRow(f.ctx, signatureScopeRequired, f.tenant, "IN").Scan(&inaccessible), "42501")
	_, err = runtime.Exec(f.ctx, `SELECT * FROM media.delivery_signature_original_uploads LIMIT 1`)
	code(err, "42501")
	_, err = owner.Exec(f.ctx, `UPDATE media.delivery_signature_storage_namespaces SET descriptor_sha256=$2 WHERE id=$1`, namespace, checksum)
	code(err, "P4M01")

	var observed time.Time
	if err := f.root.QueryRow(f.ctx, `SELECT clock_timestamp()`).Scan(&observed); err != nil {
		t.Fatal(err)
	}
	// A grant close to its deadline can be sealed, then exercised by the
	// pre-existing legacy queue after the deadline without altering READY data.
	created, expires := observed.Add(-time.Minute), observed.Add(3*time.Second)
	assetID := uuid.NewString()
	createArgs := func(id, content string, size int64, from, until time.Time) []any {
		return append(authority(id), content, checksum, size, from, until)
	}
	create := func(id string, from, until time.Time) {
		t.Helper()
		allowed(runtime.QueryRow(f.ctx, createSignatureOriginal, createArgs(id, "image/png", 4096, from, until)...), true)
	}
	allowed(runtime.QueryRow(f.ctx, createSignatureOriginal, createArgs(legacy.ID, "image/png", 4096, created, expires)...), false)
	allowed(runtime.QueryRow(f.ctx, createSignatureOriginal, createArgs(assetID, "image/jpeg", 4096, created, expires)...), false)
	allowed(runtime.QueryRow(f.ctx, createSignatureOriginal, createArgs(assetID, "image/png", (1<<20)+1, created, expires)...), false)
	wrongNamespace := createArgs(assetID, "image/png", 4096, created, expires)
	wrongNamespace[5] = foreign
	allowed(runtime.QueryRow(f.ctx, createSignatureOriginal, wrongNamespace...), false)
	noBinding(scope(assetID)...)
	create(assetID, created, expires)
	create(assetID, created, expires)
	allowed(runtime.QueryRow(f.ctx, createSignatureOriginal, createArgs(assetID, "image/png", 4097, created, expires)...), false)
	for index, value := range map[int]any{0: foreign, 1: "NG", 2: foreign, 3: foreign, 4: foreign} {
		args := scope(assetID)
		args[index] = value
		noBinding(args...)
	}
	pending, err := lookup(scope(assetID)...)
	wantKey := "tenants/" + f.tenant + "/owners/" + f.subject + "/media/" + assetID
	if err != nil || pending.namespace != namespace || pending.descriptor != digest || pending.key != wantKey ||
		!pending.created.Equal(created) || !pending.expires.Equal(expires) || pending.version != nil || pending.checksum != nil || pending.sealed != nil {
		t.Fatalf("pending binding did not retain the exact grant: %v", err)
	}
	const queueCleanup = `INSERT INTO media.processing_jobs(asset_id,tenant_id,country,owner_id,next_attempt_at,created_at)
		VALUES($1,$2,'IN',$3,clock_timestamp(),clock_timestamp())`
	_, err = runtime.Exec(f.ctx, queueCleanup, assetID, f.tenant, f.subject)
	code(err, "P4M01")
	_, err = f.repo.QueueDeletion(f.ctx, f.tenant, f.subject, assetID)
	if !errors.Is(err, media.ErrRetained) {
		code(err, "P4M01")
	}
	_, err = runtime.Exec(f.ctx, `UPDATE media.assets SET lifecycle_state='DELETED',status='DELETED',version=2 WHERE id=$1`, assetID)
	code(err, "P4M01")
	_, err = runtime.Exec(f.ctx, `UPDATE media.upload_sessions SET expires_at=expires_at+interval '1 hour' WHERE id=$1`, assetID)
	code(err, "P4M01")
	_, err = runtime.Exec(f.ctx, `UPDATE media.assets SET lifecycle_state='REJECTED',status='QUARANTINED',version=2,rejected_code='UNSAFE_CONTENT' WHERE id=$1`, assetID)
	code(err, "P4M01")
	const versionID = "S3-opaque/version+id=="
	seal := append(authority(assetID), versionID, checksum)
	allowed(runtime.QueryRow(f.ctx, sealSignatureOriginal, seal...), false)
	asset, err := f.repo.Get(f.ctx, f.tenant, f.subject, assetID)
	if err != nil {
		t.Fatal(err)
	}
	asset.State, asset.Version = media.StatePendingScan, 2
	if err := f.repo.Update(f.ctx, asset, 1); err != nil {
		t.Fatalf("exact pending scan transition: %v", err)
	}
	_, err = runtime.Exec(f.ctx, `UPDATE media.assets SET lifecycle_state='READY',status='READY',version=3,ready_at=clock_timestamp() WHERE id=$1`, assetID)
	code(err, "P4M01")
	allowed(runtime.QueryRow(f.ctx, sealSignatureOriginal, append(authority(assetID), "null", checksum)...), false)
	allowed(runtime.QueryRow(f.ctx, sealSignatureOriginal, append(authority(assetID), versionID, digest)...), false)
	if lock, err := owner.Begin(f.ctx); err != nil {
		t.Fatal(err)
	} else {
		defer lock.Rollback(f.ctx)
		if _, err := lock.Exec(f.ctx, `SELECT 1 FROM media.assets WHERE id=$1 FOR UPDATE`, assetID); err != nil {
			t.Fatal(err)
		}
		allowed(runtime.QueryRow(f.ctx, sealSignatureOriginal, seal...), false)
		if err := lock.Rollback(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	allowed(runtime.QueryRow(f.ctx, sealSignatureOriginal, seal...), true)
	allowed(runtime.QueryRow(f.ctx, sealSignatureOriginal, seal...), true)
	allowed(runtime.QueryRow(f.ctx, sealSignatureOriginal, append(authority(assetID), "other-version", checksum)...), false)
	ready, err := lookup(scope(assetID)...)
	if err != nil || ready.version == nil || *ready.version != versionID || ready.checksum == nil || *ready.checksum != checksum || ready.sealed == nil {
		t.Fatalf("provider anchor was not atomically recorded: %v", err)
	}
	allowed(runtime.QueryRow(f.ctx, `SELECT EXISTS(SELECT 1 FROM media.assets a JOIN media.upload_sessions u ON u.id=a.id
		WHERE a.id=$1 AND a.lifecycle_state='READY' AND a.version=3 AND a.ready_at=$2 AND u.completed_at=$2)`, assetID, *ready.sealed), true)
	_, err = owner.Exec(f.ctx, `UPDATE media.delivery_signature_original_uploads SET provider_version_id='another' WHERE asset_id=$1`, assetID)
	code(err, "P4M01")

	var now time.Time
	if err := f.root.QueryRow(f.ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	rejected := uuid.NewString()
	create(rejected, now, now.Add(10*time.Minute))
	reject := append(authority(rejected), int64(1), "REJECTED", "UPLOAD_METADATA_MISMATCH")
	allowed(runtime.QueryRow(f.ctx, closeSignatureOriginal, append(authority(rejected), int64(1), "EXPIRED", nil)...), false)
	allowed(runtime.QueryRow(f.ctx, closeSignatureOriginal, append(authority(rejected), int64(2), "REJECTED", "UPLOAD_METADATA_MISMATCH")...), false)
	allowed(runtime.QueryRow(f.ctx, closeSignatureOriginal, reject...), true)
	allowed(runtime.QueryRow(f.ctx, closeSignatureOriginal, reject...), true)
	closed, err := lookup(scope(rejected)...)
	if err != nil || closed.version != nil || closed.sealed != nil || closed.key == "" {
		t.Fatalf("rejected binding could not be routed safely: %v", err)
	}
	allowed(runtime.QueryRow(f.ctx, sealSignatureOriginal, append(authority(rejected), versionID, checksum)...), false)
	_, err = runtime.Exec(f.ctx, queueCleanup, rejected, f.tenant, f.subject)
	code(err, "P4M01")

	expired := uuid.NewString()
	create(expired, created, expires)
	expire := append(authority(expired), int64(1), "EXPIRED", nil)
	allowed(runtime.QueryRow(f.ctx, closeSignatureOriginal, expire...), false)
	deadline := time.Now().Add(10 * time.Second)
	for {
		var expired bool
		if err := f.root.QueryRow(f.ctx, `SELECT clock_timestamp()>=$1`, expires).Scan(&expired); err != nil {
			t.Fatal(err)
		}
		if expired {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("database did not reach the bounded original-upload expiry")
		}
		time.Sleep(20 * time.Millisecond)
	}
	allowed(runtime.QueryRow(f.ctx, closeSignatureOriginal, expire...), true)
	if binding, err := lookup(scope(expired)...); err != nil || binding.version != nil || binding.sealed != nil {
		t.Fatalf("expired binding could not be routed safely: %v", err)
	}
	_, err = runtime.Exec(f.ctx, queueCleanup, expired, f.tenant, f.subject)
	code(err, "P4M01")
	var oldEligible *time.Time
	if err := owner.QueryRow(f.ctx, `SELECT media.lock_unused_ready_delivery_signature($1,$2,'IN',$3,$4)`, assetID, f.tenant, f.subject, task).Scan(&oldEligible); err != nil || oldEligible == nil {
		t.Fatalf("bound fixture could not exercise the legacy selection boundary: %v", err)
	}
	f.policy(0, 0)
	change := f.apply(erasurepolicy.EraseUnusedDeliverySignatures, f.subject, f.erasePayload(1))
	f.signatureStatus(change.ID, "QUEUED")
	allowed(f.root.QueryRow(f.ctx, `SELECT NOT EXISTS (SELECT 1 FROM media.unused_delivery_signature_erasure_jobs WHERE asset_id=$1)
		AND EXISTS (SELECT 1 FROM media.unused_delivery_signature_erasure_jobs WHERE asset_id=$2)`, assetID, legacy.ID), true)
	if err := f.mediaMigration(f.ctx, 14, false); err == nil || !strings.Contains(err.Error(), "cannot discard delivery signature storage provenance") {
		t.Fatalf("populated provenance allowed downgrade: %v", err)
	}
}
