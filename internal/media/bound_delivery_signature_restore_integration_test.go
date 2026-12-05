//go:build integration

package media_test

import (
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
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

func TestPostgresBoundDeliverySignatureRestoreReappliesWithoutAuthority(t *testing.T) {
	const env = "BOUND_DELIVERY_SIGNATURE_RESTORE_DATABASE_TEST_URL"
	if dsn := os.Getenv(env); dsn != "" {
		target, err := url.Parse(dsn)
		if err != nil || target.Hostname() != "127.0.0.1" || !strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("bound signature restore requires a disposable local database")
		}
	}
	f := newExpiredErasureFixture(t, env)
	reapplyRecovery := f.removeBoundSignatureRestoreRecoveryForRehearsal()
	if err := f.mediaMigration(f.ctx, 16, false); err != nil {
		t.Fatalf("empty Media16 rollback: %v", err)
	}
	if err := f.mediaMigration(f.ctx, 16, true); err != nil {
		t.Fatalf("Media16 reinstall: %v", err)
	}
	reapplyRecovery()
	app := integrationfixture.RuntimePool(t, f.ctx, f.root, "planext4u_media_runtime")
	owner := integrationfixture.RuntimePool(t, f.ctx, f.root, "planext4u_media_owner")
	worker := integrationfixture.RuntimePool(t, f.ctx, f.root, "planext4u_media_bound_erasure_runtime")
	fulfillment := integrationfixture.RuntimePool(t, f.ctx, f.root, "planext4u_fulfillment_owner")
	ready := func(row pgx.Row, want bool) {
		t.Helper()
		var got bool
		if err := row.Scan(&got); err != nil || got != want {
			t.Fatalf("ready got %v want %v: %v", got, want, err)
		}
	}
	status := func(row pgx.Row, want string) {
		t.Helper()
		var got string
		if err := row.Scan(&got); err != nil || got != want {
			t.Fatalf("status got %q want %q: %v", got, want, err)
		}
	}
	mustDeny := func(err error, code string) {
		t.Helper()
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != code {
			t.Fatalf("SQLSTATE %s expected: %v", code, err)
		}
	}
	const scope = "SELECT media.bound_delivery_signature_restore_scope_available($1,$2)"
	const requires = "SELECT EXISTS(SELECT FROM media.bound_delivery_signature_restore_required_scopes())"
	ready(app.QueryRow(f.ctx, requires), false)
	const exact = "SELECT media.bound_delivery_signature_restore_checkpoint_ready($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)"
	const begin = "SELECT media.begin_bound_delivery_signature_restore($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)"
	const reapply = "SELECT media.reapply_bound_delivery_signature_restore_asset($1,$2,$3,$4,$5,$6,$7,$8)"
	const finish = "SELECT media.finish_bound_delivery_signature_restore($1,$2,$3,$4,$5)"
	const claim = "SELECT media.claim_bound_delivery_signature_erasure($1,$2,$3,$4,$5,1) IS NULL"
	const reference = "SELECT media.private_delivery_signature_reference_allowed($1,$2,$3,$4,$5)"
	digest := func(ch string) string { return strings.Repeat(ch, 64) }
	when := func() time.Time {
		t.Helper()
		var ts time.Time
		if err := f.root.QueryRow(f.ctx, "SELECT clock_timestamp()").Scan(&ts); err != nil {
			t.Fatal(err)
		}
		return ts
	}
	type cohort struct {
		country, ns, journal, asset, task string
		entry                             map[string]any
	}
	makeBound := func(c cohort, verified bool) cohort {
		t.Helper()
		c.asset = uuid.NewString()
		now := when()
		grant := []any{f.tenant, c.country, f.subject, c.task, c.asset, c.ns, digest("1")}
		ready(app.QueryRow(f.ctx, createSignatureOriginal, append(grant, "image/png", digest("3"), int64(1024), now.Add(-time.Minute), now.Add(3*time.Second))...), true)
		f.exec("UPDATE media.assets SET lifecycle_state='PENDING_SCAN',version=2,updated_at=clock_timestamp() WHERE id=$1", c.asset)
		ready(app.QueryRow(f.ctx, sealSignatureOriginal, append(grant, "provider/version==", digest("3"))...), true)
		var expires, retained time.Time
		if err := f.root.QueryRow(f.ctx, `SELECT a.upload_expires_at,greatest(a.updated_at,a.upload_expires_at,
             fulfillment.private_delivery_signature_unused_after($1,$2,$3,$4,$5))
             FROM media.assets a WHERE a.id=$5`, f.tenant, c.country, f.subject, c.task, c.asset).Scan(&expires, &retained); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for when().Before(retained.Add(25 * time.Millisecond)) {
			if time.Now().After(deadline) {
				t.Fatal("database did not pass the bounded signature retention boundary")
			}
			time.Sleep(20 * time.Millisecond)
		}
		observed := when()
		c.entry = map[string]any{"asset_id": c.asset, "owner_id": f.subject, "task_id": c.task,
			"original_change_id": "change-" + digest("4"), "retained_revision": 3, "tombstone_revision": 4,
			"provider_version_id": "provider/version==", "provider_checksum_sha256": digest("3"), "upload_expires_at": expires.UTC(),
			"last_retained_at": retained.UTC(), "anchor_sha256": digest("5"), "approval_change_id": "change-" + digest("6"),
			"policy_revision": int64(2), "evidence_id": uuid.NewString(), "catalog_sha256": digest("7"),
			"authorized_at": observed.UTC(), "cutoff_at": observed.UTC(), "pending_sha256": digest("8"), "verified_sha256": nil}
		if verified {
			c.entry["verified_sha256"] = digest("9")
		}
		return c
	}
	makeCohort := func(country string, verified bool) cohort {
		t.Helper()
		legacy := f.closedDeliverySignature(f.subject, country, false)
		c := cohort{country: country, ns: uuid.NewString(), journal: uuid.NewString(), task: legacy.ResourceID}
		f.exec("INSERT INTO media.delivery_signature_storage_namespaces(id,tenant_id,country,descriptor_sha256) VALUES($1,$2,$3,$4)", c.ns, f.tenant, country, digest("1"))
		f.exec("INSERT INTO media.bound_delivery_signature_erasure_namespaces(namespace_id,journal_namespace_id,journal_descriptor_sha256,enabled) VALUES($1,$2,$3,true)", c.ns, c.journal, digest("2"))
		return makeBound(c, verified)
	}
	head := func(c cohort, generation int64, checkpoint string) []any {
		return []any{f.tenant, c.country, c.ns, digest("1"), c.journal, digest("2"), generation, digest(checkpoint), digest("a")}
	}
	start := func(c cohort, generation int64, checkpoint, restoreID string) []any {
		t.Helper()
		data, err := json.Marshal([]map[string]any{c.entry})
		if err != nil {
			t.Fatal(err)
		}
		return append(head(c, generation, checkpoint), data, restoreID)
	}
	operation := func(c cohort, checkpoint, restoreID string) []any {
		return []any{f.tenant, c.country, c.ns, digest(checkpoint), restoreID}
	}

	t.Run("missing mapping stays quarantined", func(t *testing.T) {
		tenant, ns, journal, restoreID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
		args := []any{tenant, "IN", ns, digest("1"), journal, digest("2"), int64(1), digest("b"), digest("a")}
		ready(app.QueryRow(f.ctx, exact, append(append([]any{}, args...), restoreID)...), false)
		status(owner.QueryRow(f.ctx, begin, append(args, []byte("[]"), restoreID)...), "QUARANTINED")
		ready(app.QueryRow(f.ctx, requires), true)
		ready(app.QueryRow(f.ctx, scope, tenant, "IN"), false)
		ready(app.QueryRow(f.ctx, scope, tenant, "NG"), true)
		status(owner.QueryRow(f.ctx, finish, tenant, "IN", ns, digest("b"), restoreID), "QUARANTINED")
	})

	t.Run("ready row replayed without database job, release requires fresh provider proof", func(t *testing.T) {
		c := makeCohort("IN", true)
		restoreID := uuid.NewString()
		args := start(c, 2, "b", restoreID)
		exactArgs := append(head(c, 2, "b"), restoreID)
		operationArgs := operation(c, "b", restoreID)
		ready(worker.QueryRow(f.ctx, exact, exactArgs...), false)
		ready(app.QueryRow(f.ctx, scope, f.tenant, c.country), true)
		ready(fulfillment.QueryRow(f.ctx, reference, c.asset, f.tenant, c.country, f.subject, c.task), true)
		var denied string
		mustDeny(app.QueryRow(f.ctx, begin, args...).Scan(&denied), "42501")
		stale, err := fulfillment.BeginTx(f.ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
		if err != nil {
			t.Fatal(err)
		}
		defer stale.Rollback(f.ctx)
		var version string
		if err = stale.QueryRow(f.ctx, "SELECT current_setting('transaction_isolation')").Scan(&version); err != nil {
			t.Fatal(err)
		}
		status(owner.QueryRow(f.ctx, begin, args...), "QUARANTINED")
		ready(stale.QueryRow(f.ctx, reference, c.asset, f.tenant, c.country, f.subject, c.task), false)
		stale.Rollback(f.ctx)
		ready(app.QueryRow(f.ctx, scope, f.tenant, c.country), false)
		ready(fulfillment.QueryRow(f.ctx, reference, c.asset, f.tenant, c.country, f.subject, c.task), false)
		ready(worker.QueryRow(f.ctx, claim, f.tenant, c.country, c.ns, digest("1"), uuid.NewString()), true)
		mustDeny(app.QueryRow(f.ctx, readSignatureOriginal, f.tenant, c.country, f.subject, c.task, c.asset).Scan(&denied), "P4M01")
		status(owner.QueryRow(f.ctx, finish, operationArgs...), "QUARANTINED")
		status(owner.QueryRow(f.ctx, reapply, append(operationArgs, c.asset, digest("e"), when().Add(-time.Hour))...), "BLOCKED")
		status(owner.QueryRow(f.ctx, reapply, append(operationArgs, c.asset, nil, nil)...), "TOMBSTONED")
		ready(f.root.QueryRow(f.ctx, `SELECT EXISTS(SELECT FROM media.assets WHERE id=$1 AND status='DELETED' AND version=4)
             AND NOT EXISTS(SELECT FROM media.bound_delivery_signature_erasure_jobs WHERE asset_id=$1)
             AND NOT EXISTS(SELECT FROM admin.changes WHERE id=$2)`, c.asset, c.entry["original_change_id"]), true)
		status(owner.QueryRow(f.ctx, finish, operationArgs...), "QUARANTINED")
		status(owner.QueryRow(f.ctx, reapply, append(operationArgs, c.asset, digest("e"), when())...), "RECONCILED")
		status(owner.QueryRow(f.ctx, reapply, append(operationArgs, c.asset, digest("e"), when())...), "RECONCILED")
		status(owner.QueryRow(f.ctx, finish, operationArgs...), "RELEASED")
		ready(app.QueryRow(f.ctx, exact, exactArgs...), true)
		status(owner.QueryRow(f.ctx, begin, args...), "RELEASED")

		secondID := uuid.NewString()
		second := operation(c, "b", secondID)
		status(owner.QueryRow(f.ctx, begin, start(c, 1, "c", secondID)...), "BLOCKED")
		status(owner.QueryRow(f.ctx, begin, start(c, 2, "c", secondID)...), "BLOCKED")
		status(owner.QueryRow(f.ctx, begin, start(c, 2, "b", secondID)...), "QUARANTINED")
		ready(app.QueryRow(f.ctx, scope, f.tenant, c.country), false)
		ready(app.QueryRow(f.ctx, exact, exactArgs...), false)
		status(owner.QueryRow(f.ctx, finish, operationArgs...), "BLOCKED")
		status(owner.QueryRow(f.ctx, finish, second...), "QUARANTINED")
		status(owner.QueryRow(f.ctx, reapply, append(second, c.asset, digest("e"), when())...), "RECONCILED")
		status(owner.QueryRow(f.ctx, finish, second...), "RELEASED")
		ready(app.QueryRow(f.ctx, exact, append(head(c, 2, "b"), secondID)...), true)
		pending := makeBound(c, false)
		thirdID := uuid.NewString()
		third := operation(c, "d", thirdID)
		invalid := make(map[string]any, len(c.entry))
		for key, value := range c.entry {
			invalid[key] = value
		}
		invalid["provider_version_id"] = "conflicting-anchor-version"
		malformed, err := json.Marshal([]map[string]any{invalid, pending.entry})
		if err != nil {
			t.Fatal(err)
		}
		status(owner.QueryRow(f.ctx, begin, append(head(c, 3, "d"), malformed, thirdID)...), "BLOCKED")
		manifest, err := json.Marshal([]map[string]any{c.entry, pending.entry})
		if err != nil {
			t.Fatal(err)
		}
		status(owner.QueryRow(f.ctx, begin, append(head(c, 3, "d"), manifest, thirdID)...), "QUARANTINED")
		status(owner.QueryRow(f.ctx, reapply, append(third, c.asset, digest("e"), when())...), "RECONCILED")
		status(owner.QueryRow(f.ctx, reapply, append(third, pending.asset, nil, nil)...), "TOMBSTONED")
		status(owner.QueryRow(f.ctx, reapply, append(third, pending.asset, digest("e"), when())...), "BLOCKED")
		status(owner.QueryRow(f.ctx, finish, third...), "QUARANTINED")
		ready(app.QueryRow(f.ctx, scope, f.tenant, c.country), false)

		// A recovered VERIFIED receipt belongs to a separately pinned successor.
		// The old incident stays fenced, and prior observations cannot release the new one.
		pending.entry["verified_sha256"] = digest("f")
		successorManifest, err := json.Marshal([]map[string]any{c.entry, pending.entry})
		if err != nil {
			t.Fatal(err)
		}
		successorID := uuid.NewString()
		successor := operation(c, "e", successorID)
		status(owner.QueryRow(f.ctx, begin, append(head(c, 4, "e"), successorManifest, thirdID)...), "BLOCKED")
		status(owner.QueryRow(f.ctx, begin, append(head(c, 4, "e"), successorManifest, successorID)...), "QUARANTINED")
		status(owner.QueryRow(f.ctx, finish, third...), "BLOCKED")
		status(owner.QueryRow(f.ctx, finish, successor...), "QUARANTINED")
		status(owner.QueryRow(f.ctx, reapply, append(successor, c.asset, digest("e"), when())...), "RECONCILED")
		status(owner.QueryRow(f.ctx, finish, successor...), "QUARANTINED")
		status(owner.QueryRow(f.ctx, reapply, append(successor, pending.asset, digest("e"), when())...), "RECONCILED")
		status(owner.QueryRow(f.ctx, finish, successor...), "RELEASED")
		ready(app.QueryRow(f.ctx, exact, append(head(c, 4, "e"), successorID)...), true)
	})

	t.Run("pending and mismatch never release", func(t *testing.T) {
		c := makeCohort("NG", false)
		id := uuid.NewString()
		c.entry["provider_version_id"] = "wrong-provider-version"
		status(owner.QueryRow(f.ctx, begin, start(c, 1, "c", id)...), "QUARANTINED")
		status(owner.QueryRow(f.ctx, reapply, append(operation(c, "c", id), c.asset, nil, nil)...), "QUARANTINED")
		ready(f.root.QueryRow(f.ctx, "SELECT status='READY' AND version=3 FROM media.assets WHERE id=$1", c.asset), true)
		status(owner.QueryRow(f.ctx, finish, operation(c, "c", id)...), "QUARANTINED")
	})
	if err := f.mediaMigration(f.ctx, 16, false); err == nil || !strings.Contains(err.Error(), "restore checkpoints prevent downgrade") {
		t.Fatalf("recorded restore could be downgraded: %v", err)
	}
}
