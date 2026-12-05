//go:build integration

package fulfillment_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

func photoBackupEnvironment(pool *pgxpool.Pool, database string) []string {
	c := pool.Config().ConnConfig
	env := make([]string, 0, len(os.Environ())+6)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "PG") {
			env = append(env, entry)
		}
	}
	return append(env, "PGHOST="+c.Host, "PGPORT="+strconv.Itoa(int(c.Port)), "PGUSER="+c.User, "PGPASSWORD="+c.Password, "PGDATABASE="+database, "PGSSLMODE=disable")
}
func capturePhotoRestoreBackup(t *testing.T, ctx context.Context, root *pgxpool.Pool) []byte {
	t.Helper()
	c := root.Config().ConnConfig
	if (c.Host != "127.0.0.1" && c.Host != "localhost") || !strings.HasPrefix(c.Database, "p4u_authority_") {
		t.Fatal("photo backup requires isolated authority database")
	}
	command := exec.CommandContext(ctx, "pg_dump", "--format=custom", "--no-password")
	command.Env = photoBackupEnvironment(root, c.Database)
	var diagnostic bytes.Buffer
	command.Stderr = &diagnostic
	dump, err := command.Output()
	if err != nil {
		t.Fatalf("photo backup failed: %v %s", err, diagnostic.String())
	}
	if len(dump) == 0 || len(dump) > 32<<20 {
		t.Fatal("unexpected photo backup size")
	}
	t.Logf("Captured pre-erasure PostgreSQL archive: %d bytes", len(dump))
	return dump
}
func restorePhotoBackup(t *testing.T, ctx context.Context, root *pgxpool.Pool, dump []byte) *pgxpool.Pool {
	return restorePhotoBackupForRecovery(t, ctx, root, dump, false)
}

func restorePhotoBackupForRecovery(t *testing.T, ctx context.Context, root *pgxpool.Pool, dump []byte, approvedRecovery bool) *pgxpool.Pool {
	t.Helper()
	prefix := "p4u_authority_photo_restore_"
	if approvedRecovery {
		prefix = "p4u_media_restore_photo_"
	}
	name := prefix + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := root.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := root.Exec(cleanup, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH(FORCE)"); err != nil {
			t.Error("photo restore database cleanup failed", err)
		}
	})
	command := exec.CommandContext(ctx, "pg_restore", "--exit-on-error", "--no-password", "--dbname", name)
	command.Env = photoBackupEnvironment(root, name)
	command.Stdin = bytes.NewReader(dump)
	if diagnostic, err := command.CombinedOutput(); err != nil {
		t.Fatalf("photo backup restore failed: %v %s", err, diagnostic)
	}
	cfg := root.Config()
	cfg.ConnConfig.Database = name
	restored, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restored.Close)
	t.Log("Restored complete pre-erasure PostgreSQL archive into independently owned scratch database")
	return restored
}

type photoRestoreNoIO struct{ t *testing.T }

func (n photoRestoreNoIO) PresignPut(context.Context, string, media.ObjectMetadata, time.Time) (string, map[string]string, error) {
	n.t.Fatal("quarantined photo reached legacy presigner")
	return "", nil, media.ErrDependency
}
func (n photoRestoreNoIO) Present(context.Context, string, string, time.Time) (string, error) {
	n.t.Fatal("quarantined photo reached presentation signer")
	return "", media.ErrDependency
}
func (n photoRestoreNoIO) Inspect(context.Context, string) (media.ObjectMetadata, error) {
	n.t.Fatal("quarantined photo inspected legacy storage")
	return media.ObjectMetadata{}, media.ErrDependency
}
func (n photoRestoreNoIO) Delete(context.Context, string) error {
	n.t.Fatal("restore mutated provider storage")
	return media.ErrDependency
}
func (n photoRestoreNoIO) Scan(context.Context, string) (media.ScanResult, error) {
	n.t.Fatal("restore invoked legacy scanner")
	return media.ScanResult{}, media.ErrDependency
}

func (n photoRestoreNoIO) ProtectReceipt(context.Context, string, string, mediaerasurejournal.Lookup, string, string) error {
	n.t.Fatal("pre-restore approval reached checkpoint protection")
	return media.ErrDependency
}

type photoRestoreObserver struct {
	verify func(context.Context, mediaerasurejournal.Status) (string, time.Time, error)
}

func (v photoRestoreObserver) VerifyPhotoBundleRestore(ctx context.Context, status mediaerasurejournal.Status) (string, time.Time, error) {
	return v.verify(ctx, status)
}

func qualifyBoundPhotoRestore(t *testing.T, ctx context.Context, root *pgxpool.Pool, dump []byte, binding media.DeliveryPhotoStorageBinding, journal *mediaerasurejournal.Directory, store *mediaerasurejournal.CheckpointStore, key ed25519.PublicKey, asset, rider, used string) {
	t.Helper()
	restored := restorePhotoBackup(t, ctx, root, dump)
	owner := integrationfixture.RuntimePool(t, ctx, restored, "planext4u_media_owner")
	runtime := integrationfixture.RuntimePool(t, ctx, restored, "planext4u_media_runtime")
	worker := integrationfixture.RuntimePool(t, ctx, restored, "planext4u_media_bound_photo_erasure_runtime")
	_, ref, err := store.Latest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint, _ := binding.Fingerprint()
	pin := mediaerasurejournal.RestorePin{RestoreID: uuid.NewString(), Scope: mediaerasurejournal.RestoreScope{TenantID: binding.TenantID.String(), Country: "IN", NamespaceID: binding.GenerationID.String(), NamespaceSHA256: fingerprint}, JournalID: journal.JournalID(), JournalSHA256: strings.Repeat("d", 64), Checkpoint: ref}
	pinFile := filepath.Join(t.TempDir(), "photo-incident.json")
	writePin := func(value mediaerasurejournal.RestorePin) {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pinFile, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writePin(pin)
	checkPin := func(context.Context) error {
		current, err := mediaerasurejournal.ReadRestorePin(pinFile)
		if err != nil || current != pin {
			return media.ErrDependency
		}
		return nil
	}
	plan, err := media.LoadBoundPhotoRestorePlan(ctx, pin, journal, store, key, 64)
	if err != nil {
		t.Fatal("authenticated photo plan", err)
	}
	restorer, err := media.NewBoundPhotoRestorer(owner, plan)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := media.NewPostgresRepository(runtime)
	if err != nil || repo.PhotoRestoreAuthorityReady(ctx) != nil {
		t.Fatal("restored photo authority", err)
	}
	noIO := photoRestoreNoIO{t}
	service, err := media.NewService(repo, noIO, noIO, noIO, time.Minute, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Get(ctx, binding.TenantID.String(), rider, asset); !errors.Is(err, media.ErrDependency) {
		t.Fatal("old READY photo was admitted without independent restore checkpoint", err)
	}
	var revision int64
	if err := restored.QueryRow(ctx, `SELECT version FROM media.assets WHERE id=$1 AND status='READY'`, asset).Scan(&revision); err != nil || revision != 3 {
		t.Fatal("backup did not contain original READY3", revision, err)
	}
	wrong := pin
	wrong.Scope.Country = "NG"
	if _, err := media.LoadBoundPhotoRestorePlan(ctx, wrong, journal, store, key, 64); !errors.Is(err, media.ErrInvalidRequest) {
		t.Fatal("foreign photo restore admitted", err)
	}
	wrong = pin
	wrong.Scope.TenantID = uuid.NewString()
	if _, err := media.LoadBoundPhotoRestorePlan(ctx, wrong, journal, store, key, 64); err == nil {
		t.Fatal("same namespace accepted foreign tenant")
	}
	unknownTx, err := runtime.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		t.Fatal(err)
	}
	var unknownAllowed bool
	unknownErr := unknownTx.QueryRow(ctx, `SELECT media.bound_delivery_photo_restore_scope_available($1,'IN')`, uuid.New()).Scan(&unknownAllowed)
	unknownRollback := unknownTx.Rollback(ctx)
	if unknownErr != nil || unknownRollback != nil || unknownAllowed {
		t.Fatal("missing scope sentinel admitted a stale snapshot", unknownErr, unknownRollback)
	}
	staleTx, err := runtime.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		t.Fatal(err)
	}
	var oldCount int
	if err := staleTx.QueryRow(ctx, `SELECT count(*) FROM media.assets`).Scan(&oldCount); err != nil {
		_ = staleTx.Rollback(ctx)
		t.Fatal(err)
	}
	state, beginErr := restorer.Begin(ctx)
	var staleAllowed bool
	staleErr := staleTx.QueryRow(ctx, `SELECT media.bound_delivery_photo_restore_scope_available($1,'IN')`, binding.TenantID).Scan(&staleAllowed)
	rollbackErr := staleTx.Rollback(ctx)
	if beginErr != nil || state != "QUARANTINED" || staleErr != nil || rollbackErr != nil || staleAllowed {
		t.Fatal("photo quarantine or stale-snapshot fence failed", state, beginErr, staleErr, rollbackErr, staleAllowed)
	}
	if state, err := restorer.Begin(ctx); err != nil || state != "QUARANTINED" {
		t.Fatal("quarantine exact retry changed incident", state, err)
	}
	var available bool
	if err := runtime.QueryRow(ctx, `SELECT media.bound_delivery_photo_restore_scope_available($1,'IN')`, binding.TenantID).Scan(&available); err != nil || available {
		t.Fatal("quarantine scope available", err)
	}
	var ready bool
	if err := worker.QueryRow(ctx, `SELECT media.bound_delivery_photo_erasure_ready($1,'IN',$2,$3,$4,$5)`, binding.TenantID, binding.GenerationID, fingerprint, journal.JournalID(), pin.JournalSHA256).Scan(&ready); err != nil || ready {
		t.Fatal("ordinary photo erasure bypassed restore quarantine", err)
	}
	var allowed bool
	if err := integrationfixture.RuntimePool(t, ctx, restored, "planext4u_ordering_owner").QueryRow(ctx, `SELECT media.untombstoned_delivery_photo_reference($1)`, asset).Scan(&allowed); err != nil || allowed {
		t.Fatal("quarantined photo accepted a historical reference", err)
	}
	readerTx, err := runtime.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var inspecting bool
	readErr := readerTx.QueryRow(ctx, `SELECT media.bound_delivery_photo_restore_scope_available($1,'IN')`, binding.TenantID).Scan(&inspecting)
	blockedState, blockedErr := restorer.Reapply(ctx, asset, "", time.Time{})
	rollbackErr = readerTx.Rollback(ctx)
	if readErr != nil || inspecting || blockedErr != nil || blockedState != "BLOCKED" || rollbackErr != nil {
		t.Fatal("photo replay did not share the exact scope fence", readErr, blockedState, blockedErr, rollbackErr)
	}
	if _, err := runtime.Exec(ctx, `UPDATE media.assets SET updated_at=updated_at WHERE id=$1`, used); err == nil {
		t.Fatal("ordinary photo mutation bypassed quarantine")
	}
	if _, err := restored.Exec(ctx, `ALTER TABLE media.processing_jobs DISABLE TRIGGER a_bound_photo_restore_access`); err != nil {
		t.Fatal(err)
	}
	authorityErr := repo.PhotoRestoreAuthorityReady(ctx)
	guardedState, guardedErr := restorer.Reapply(ctx, asset, "", time.Time{})
	_, repairErr := restored.Exec(ctx, `ALTER TABLE media.processing_jobs ENABLE ALWAYS TRIGGER a_bound_photo_restore_access`)
	if authorityErr == nil || guardedErr != nil || guardedState != "BLOCKED" || repairErr != nil {
		t.Fatal("missing restore guard was admitted", authorityErr, guardedState, guardedErr, repairErr)
	}
	if _, err := restored.Exec(ctx, `UPDATE media.bound_delivery_photo_erasure_namespaces SET enabled=false WHERE namespace_id=$1`, binding.GenerationID); err != nil {
		t.Fatal("quarantine could not pause erasure", err)
	}
	required, err := repo.PhotoRestoreRequiredScopes(ctx)
	if err != nil || len(required) != 1 || required[0].NamespaceID != binding.GenerationID {
		t.Fatal("paused namespace hid restore requirement", required, err)
	}
	result, err := restorer.Reconcile(ctx, nil, checkPin)
	if err != nil || result.Status != "QUARANTINED" || result.LocalTombstones != 1 || result.ProviderReconciled != 0 {
		t.Fatalf("logical-only replay: %+v %v", result, err)
	}
	var exact bool
	if err := restored.QueryRow(ctx, `SELECT a.status='DELETED' AND a.version=4 AND a.object_key=b.original_key||'/private-v1/'||b.grant_checksum_sha256 AND a.checksum_sha256=b.derived_checksum_sha256 AND b.original_version_id='original-bound-photo-version' AND b.derived_version_id='derived-bound-photo-version' FROM media.assets a JOIN media.delivery_photo_uploads b ON b.asset_id=a.id WHERE a.id=$1`, asset).Scan(&exact); err != nil || !exact {
		t.Fatal("replay altered immutable bundle provenance", err)
	}
	if state, err := restorer.Finish(ctx); err != nil || state != "QUARANTINED" {
		t.Fatal("logical replay released without provider observation", state, err)
	}
	stale := time.Now().UTC().Add(-time.Hour)
	if state, err := restorer.Reapply(ctx, asset, strings.Repeat("e", 64), stale); err != nil || state != "BLOCKED" {
		t.Fatal("stale provider proof accepted", state, err)
	}
	denied := photoRestoreObserver{verify: func(context.Context, mediaerasurejournal.Status) (string, time.Time, error) {
		return "", time.Time{}, media.ErrVersionPurgeBlocked
	}}
	if result, err := restorer.Reconcile(ctx, denied, checkPin); err != nil || result.Status != "QUARANTINED" {
		t.Fatal("unverified storage bundle released", result, err)
	}
	rotated := pin
	rotated.RestoreID = uuid.NewString()
	writePin(rotated)
	if _, err := restorer.Reconcile(ctx, nil, checkPin); !errors.Is(err, media.ErrDependency) {
		t.Fatal("rotated independent incident ignored", err)
	}
	writePin(pin)
	calls := 0
	observer := photoRestoreObserver{verify: func(ctx context.Context, status mediaerasurejournal.Status) (string, time.Time, error) {
		calls++
		a := status.Pending.Pending.Anchor
		if status.Verified == nil || a.Cohort != mediaerasurejournal.CohortUnusedDeliveryPhoto || a.Scope.AssetID != asset || a.ProviderVersionID != "original-bound-photo-version" || a.PhotoBundle.DerivedVersionID != "derived-bound-photo-version" {
			t.Fatal("restore observer did not receive both exact versions")
		}
		var now time.Time
		if err := restored.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
			t.Fatal(err)
		}
		return strings.Repeat("f", 64), now, nil
	}}
	result, err = restorer.Reconcile(ctx, observer, checkPin)
	if err != nil || result.Status != "RELEASED" || result.ProviderReconciled != 1 || calls != 1 {
		t.Fatalf("fresh two-object release: %+v %v calls=%d", result, err, calls)
	}
	checkpoint := plan.Checkpoint()
	repo.SetPhotoRestoreCheckpoints([]media.PhotoRestoreCheckpoint{checkpoint})
	repo.SetPhotoRestorePinGuard(checkPin)
	if err := repo.PhotoRestoreCheckpointReady(ctx, checkpoint); err != nil {
		t.Fatal("owner release not admitted", err)
	}
	if _, err := service.Get(ctx, binding.TenantID.String(), rider, asset); !errors.Is(err, media.ErrNotFound) {
		t.Fatal("restored erased photo became readable", err)
	}
	got, err := service.Get(ctx, binding.TenantID.String(), rider, used)
	if err != nil || got.State != media.StateReady || got.Version != 3 {
		t.Fatal("retained used photo was changed or not admitted", got.State, got.Version, err)
	}
	wrongCheckpoint := checkpoint
	wrongCheckpoint.RestoreID = uuid.New()
	repo.SetPhotoRestoreCheckpoints([]media.PhotoRestoreCheckpoint{wrongCheckpoint})
	if _, err := service.Get(ctx, binding.TenantID.String(), rider, used); !errors.Is(err, media.ErrDependency) {
		t.Fatal("different incident admitted restored source", err)
	}
	repo.SetPhotoRestoreCheckpoints([]media.PhotoRestoreCheckpoint{checkpoint})
	writePin(rotated)
	if _, err := service.Get(ctx, binding.TenantID.String(), rider, used); !errors.Is(err, media.ErrDependency) {
		t.Fatal("active read ignored independent pin rotation", err)
	}
	writePin(pin)
	// Restore history remains immutable even when ordinary triggers are bypassed.
	tx, err := restored.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, `SET LOCAL session_replication_role=replica; DELETE FROM media.bound_delivery_photo_restore_items`)
	rollbackErr = tx.Rollback(ctx)
	if err == nil || rollbackErr != nil {
		t.Fatal("replica writer removed restore history", err, rollbackErr)
	}
	// A distinct authenticated empty projection with missing namespace mapping
	// remains a durable quarantine, including when the asset count is zero.
	missing := pin
	missing.Scope.NamespaceID = uuid.NewString()
	missing.RestoreID = uuid.NewString()
	emptyPlan, err := media.LoadBoundPhotoRestorePlan(ctx, missing, journal, store, key, 64)
	if err != nil {
		t.Fatal(err)
	}
	empty, err := media.NewBoundPhotoRestorer(owner, emptyPlan)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := empty.Begin(ctx); err != nil || state != "QUARANTINED" {
		t.Fatal("unmapped namespace did not quarantine", state, err)
	}
	if state, err := empty.Finish(ctx); err != nil || state != "QUARANTINED" {
		t.Fatal("unmapped empty namespace released", state, err)
	}
	if _, err := service.Get(ctx, binding.TenantID.String(), rider, used); !errors.Is(err, media.ErrDependency) {
		t.Fatal("unmapped scope quarantine was hidden", err)
	}
}

func qualifyPendingBoundPhotoRestore(t *testing.T, ctx context.Context, root *pgxpool.Pool, dump []byte, binding media.DeliveryPhotoStorageBinding, journal *mediaerasurejournal.Directory, store *mediaerasurejournal.CheckpointStore, key ed25519.PublicKey, asset string) {
	t.Helper()
	restored := restorePhotoBackup(t, ctx, root, dump)
	owner := integrationfixture.RuntimePool(t, ctx, restored, "planext4u_media_owner")
	_, ref, err := store.Latest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint, _ := binding.Fingerprint()
	pin := mediaerasurejournal.RestorePin{RestoreID: uuid.NewString(), Scope: mediaerasurejournal.RestoreScope{TenantID: binding.TenantID.String(), Country: "IN", NamespaceID: binding.GenerationID.String(), NamespaceSHA256: fingerprint}, JournalID: journal.JournalID(), JournalSHA256: strings.Repeat("d", 64), Checkpoint: ref}
	plan, err := media.LoadBoundPhotoRestorePlan(ctx, pin, journal, store, key, 64)
	if err != nil {
		t.Fatal(err)
	}
	restorer, err := media.NewBoundPhotoRestorer(owner, plan)
	if err != nil {
		t.Fatal(err)
	}
	observer := photoRestoreObserver{verify: func(context.Context, mediaerasurejournal.Status) (string, time.Time, error) {
		t.Fatal("pending journal receipt was treated as verified provider authority")
		return "", time.Time{}, media.ErrDependency
	}}
	result, err := restorer.Reconcile(ctx, observer, func(ctx context.Context) error { _, err := store.PinnedLatest(ctx, pin); return err })
	if err != nil || result.Status != "QUARANTINED" || result.Pending != 1 || result.LocalTombstones != 1 || result.ProviderReconciled != 0 {
		t.Fatalf("pending photo restore: %+v %v", result, err)
	}
	if state, err := restorer.Finish(ctx); err != nil || state != "QUARANTINED" {
		t.Fatal("pending receipt released restored namespace", state, err)
	}
	var erased bool
	if err := restored.QueryRow(ctx, `SELECT status='DELETED' AND lifecycle_state='DELETED' AND version=4 FROM media.assets WHERE id=$1`, asset).Scan(&erased); err != nil || !erased {
		t.Fatal("pending restore did not reapply logical tombstone", err)
	}
}

func qualifyQueuedBoundPhotoRestore(t *testing.T, ctx context.Context, root *pgxpool.Pool, dump []byte, binding media.DeliveryPhotoStorageBinding, journal *mediaerasurejournal.Directory, store *mediaerasurejournal.CheckpointStore, key ed25519.PublicKey, asset, rider, change string) {
	t.Helper()
	restored := restorePhotoBackup(t, ctx, root, dump)
	owner := integrationfixture.RuntimePool(t, ctx, restored, "planext4u_media_owner")
	runtime := integrationfixture.RuntimePool(t, ctx, restored, "planext4u_media_bound_photo_erasure_runtime")
	admin := integrationfixture.RuntimePool(t, ctx, restored, "planext4u_admin_runtime")
	_, ref, err := store.Latest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint, _ := binding.Fingerprint()
	pin := mediaerasurejournal.RestorePin{RestoreID: uuid.NewString(), Scope: mediaerasurejournal.RestoreScope{TenantID: binding.TenantID.String(), Country: "IN", NamespaceID: binding.GenerationID.String(), NamespaceSHA256: fingerprint}, JournalID: journal.JournalID(), JournalSHA256: strings.Repeat("d", 64), Checkpoint: ref}
	plan, err := media.LoadBoundPhotoRestorePlan(ctx, pin, journal, store, key, 64)
	if err != nil {
		t.Fatal(err)
	}
	restorer, err := media.NewBoundPhotoRestorer(owner, plan)
	if err != nil {
		t.Fatal(err)
	}
	observer := photoRestoreObserver{verify: func(ctx context.Context, _ mediaerasurejournal.Status) (string, time.Time, error) {
		var at time.Time
		err := restored.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&at)
		return strings.Repeat("f", 64), at, err
	}}
	result, err := restorer.Reconcile(ctx, observer, func(ctx context.Context) error { _, err := store.PinnedLatest(ctx, pin); return err })
	if err != nil || result.Status != "RELEASED" {
		t.Fatal("queued backup could not reconcile exact verified bundle", result, err)
	}
	var status string
	if err := admin.QueryRow(ctx, `SELECT media.bound_delivery_photo_erasure_status($1,'IN',$2)`, binding.TenantID, change).Scan(&status); err != nil || status != "BLOCKED" {
		t.Fatal("restored incomplete job was presented as normal work", status, err)
	}
	purger := boundPhotoTestPurger{run: func(context.Context, media.Asset, mediaerasurejournal.Lookup, string, time.Time) (string, error) {
		t.Fatal("pre-restore approval resumed provider deletion")
		return "", media.ErrDependency
	}}
	worker, err := media.NewBoundPhotoErasureWorker(runtime, binding, uuid.MustParse(journal.JournalID()), pin.JournalSHA256, journal, photoRestoreNoIO{t}, purger, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if worked, err := worker.RunOnce(ctx); err != nil || worked {
		t.Fatal("ordinary worker reclaimed restore history", worked, err)
	}
	// Emulate a lease already captured by an older claimer. Authorization still
	// refuses the asset even after the namespace itself has been reconciled.
	token := uuid.New()
	if _, err := owner.Exec(ctx, `UPDATE media.bound_delivery_photo_erasure_jobs SET lease_token=$2,leased_at=clock_timestamp(),lease_until=clock_timestamp()+interval '90 seconds',lease_drain_seconds=1,attempts=attempts+1 WHERE asset_id=$1`, asset, token); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := runtime.QueryRow(ctx, `SELECT count(*) FROM media.authorize_bound_delivery_photo_erasure_job($1,$2,1)`, asset, token).Scan(&count); err != nil || count != 0 {
		t.Fatal("captured old lease bypassed restore history", count, err)
	}
	statusRow, err := journal.Read(ctx, mediaerasurejournal.Lookup{Scope: mediaerasurejournal.Scope{TenantID: binding.TenantID.String(), Country: "IN", SubjectID: rider, AssetID: asset, NamespaceID: binding.GenerationID.String()}, ApprovalChangeID: change})
	if err != nil {
		t.Fatal(err)
	}
	pending := statusRow.Pending.Pending
	a := pending.Anchor
	if err := admin.QueryRow(ctx, `SELECT media.enqueue_bound_delivery_photo_erasure($1,'IN',$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,4,$14)`, binding.TenantID, rider, change, pending.PolicyRevision, pending.EvidenceID, pending.CatalogSHA256, binding.GenerationID, fingerprint, a.ResourceID, a.PhotoBundle.OrderID, a.PhotoBundle.CustomerID, a.PhotoBundle.UsedPhotoID, asset, a.OriginalChangeID).Scan(&status); err != nil || status != "BLOCKED" {
		t.Fatal("ordinary action bypassed pinned recovery", status, err)
	}
}
