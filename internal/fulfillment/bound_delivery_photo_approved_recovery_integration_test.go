//go:build integration && (linux || darwin)

package fulfillment_test

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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

// The fixture restores real Fulfillment/Ordering/Commerce provenance and real
// sealed Media uploads. Provider deletion is deliberately outside this gate.
func qualifyApprovedPhotoRecovery(t *testing.T, ctx context.Context, root *pgxpool.Pool, dump []byte,
	binding media.DeliveryPhotoStorageBinding, material photoRecoveryMaterial, asset string) {
	t.Helper()
	db := restorePhotoBackupForRecovery(t, ctx, root, dump, true)
	owner := integrationfixture.RuntimePool(t, ctx, db, "planext4u_media_owner")
	admin := integrationfixture.RuntimePool(t, ctx, db, "planext4u_admin_runtime")
	journalPath, storePath := copyPhotoRecoveryFixture(t, material.journalPath), copyPhotoRecoveryFixture(t, material.storePath)
	var journalID, journalDigest string
	if err := db.QueryRow(ctx, `SELECT journal_namespace_id::text,journal_descriptor_sha256 FROM media.bound_delivery_photo_erasure_namespaces WHERE namespace_id=$1`, binding.GenerationID).Scan(&journalID, &journalDigest); err != nil {
		t.Fatal(err)
	}
	journal, err := mediaerasurejournal.OpenDeliveryPhotoDirectory(ctx, journalPath, journalID, material.key)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	verificationKey := material.signer.Public().(ed25519.PublicKey)
	store, err := mediaerasurejournal.OpenCheckpointStore(ctx, storePath, journalID, journalDigest, verificationKey)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	head, ref, err := store.Latest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := journal.Reconcile(ctx, 64, head, ref, verificationKey)
	if err != nil || len(inventory.Assets) != 1 || len(inventory.Assets[0].Approvals) != 1 {
		t.Fatal("exact pending bundle inventory unavailable", err)
	}
	prior := inventory.Assets[0].Approvals[0].Pending
	fingerprint, _ := binding.Fingerprint()
	pin := mediaerasurejournal.RestorePin{RestoreID: uuid.NewString(), Scope: mediaerasurejournal.RestoreScope{TenantID: binding.TenantID.String(), Country: "IN", NamespaceID: binding.GenerationID.String(), NamespaceSHA256: fingerprint}, JournalID: journalID, JournalSHA256: journalDigest, Checkpoint: ref}
	plan, err := media.LoadBoundPhotoRestorePlan(ctx, pin, journal, store, verificationKey, 64)
	if err != nil {
		t.Fatal(err)
	}
	restorer, err := media.NewBoundPhotoRestorer(owner, plan)
	if err != nil {
		t.Fatal(err)
	}
	checkPin := func(ctx context.Context) error { return ctx.Err() }
	if result, err := restorer.Reconcile(ctx, nil, checkPin); err != nil || result.Status != "QUARANTINED" || result.LocalTombstones != 1 {
		t.Fatal("pending backup did not establish owner quarantine", result, err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	tenant, rider := pin.Scope.TenantID, prior.Pending.Anchor.Scope.SubjectID
	requester, approver, evidence := uuid.NewString(), uuid.NewString(), uuid.NewString()
	revision := prior.Pending.PolicyRevision + 1
	for _, subject := range []string{requester, approver} {
		exec(`INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at)VALUES($1,'IN',$2,ARRAY['SUPER_ADMIN'],1,clock_timestamp())`, tenant, subject)
	}
	for _, value := range []struct {
		kind, entity string
		revision     int64
		terms        any
	}{
		{"EVIDENCE", evidence, 1, map[string]any{}},
		{"POLICY", "account-erasure", revision, map[string]any{"catalog_fingerprint": erasurepolicy.CatalogFingerprint(), "rules": []any{map[string]any{"field_id": "media.private_assets", "trigger": "EFFECTIVE_ACCOUNT_DELETION", "decision": "ERASE", "retention_days": 0}}}},
	} {
		exec(`INSERT INTO configuration.erasure_registry_versions(tenant_id,jurisdiction,kind,entity_id,revision,active,subject_id,field_id,evidence_id,terms,change_id,fingerprint,action,issuing_country,requested_by,approved_by,created_at)
		 VALUES($1,'IN',$2,$3,$4,true,'','',$5,$6::jsonb,$7,repeat('c',64),'SYNTHETIC','IN',$8,$9,clock_timestamp())`, tenant, value.kind, value.entity, value.revision, evidence, value.terms, uuid.NewString(), requester, approver)
		exec(`INSERT INTO configuration.erasure_registry_heads(tenant_id,jurisdiction,kind,entity_id,revision)VALUES($1,'IN',$2,$3,$4)ON CONFLICT(tenant_id,jurisdiction,kind,entity_id) DO UPDATE SET revision=excluded.revision`, tenant, value.kind, value.entity, value.revision)
	}
	exec(`INSERT INTO media.bound_photo_restore_recovery_scopes(namespace_id,tenant_id,country,descriptor_sha256,journal_id,journal_descriptor_sha256)VALUES($1,$2,'IN',$3,$4,$5)`, binding.GenerationID, tenant, fingerprint, journalID, journalDigest)
	policy, err := adminpolicy.NewService(admin, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	policy.SetErasureRegistryEnabled(true)
	policy.SetCountryErasureEnabled(false, true)
	registry, err := erasurepolicy.NewService(admin)
	if err != nil {
		t.Fatal(err)
	}
	registry.SetCountryErasureEnabled(false, true)
	fallback, err := adminops.NewPostgresDomainExecutor(admin, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	executor, err := adminops.NewErasureExecutor(registry, policy, fallback, true, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	operations, err := adminops.NewPostgresService(admin, time.Now, executor)
	if err != nil {
		t.Fatal(err)
	}
	operations.SetAuthorizer(policy)
	actor := func(subject string) adminops.Principal {
		return adminops.Principal{TenantID: tenant, Country: "IN", SubjectID: subject, Roles: []string{adminpolicy.SuperAdmin}, AuthMethods: []string{"webauthn"}, AuthenticatedAt: time.Now().UTC()}
	}
	anchor, err := mediaerasurejournal.AnchorDigest(prior.Pending.Anchor)
	if err != nil {
		t.Fatal(err)
	}
	command := adminops.Command{Domain: adminops.DomainPolicy, Action: erasurepolicy.RecoverBoundDeliveryPhotos, TargetID: rider, Reason: "Synthetic exact India original and derived photo recovery", CorrelationID: uuid.NewString(), Payload: map[string]any{
		"jurisdiction": "IN", "expected_revision": revision, "evidence_id": evidence, "namespace_id": pin.Scope.NamespaceID, "descriptor_sha256": fingerprint,
		"restore_id": pin.RestoreID, "source_generation": ref.Generation, "source_checkpoint_sha256": ref.SHA256, "source_inventory_sha256": inventory.SHA256,
		"asset_id": asset, "anchor_sha256": anchor, "prior_pending_sha256": prior.SHA256,
	}}
	if _, err := operations.Submit(actor(requester), command); !errors.Is(err, adminops.ErrForbidden) {
		t.Fatal("photo recovery action was enabled by default", err)
	}
	policy.SetBoundDeliveryPhotoRestoreRecoveryEnabled(true)
	registry.SetBoundDeliveryPhotoRestoreRecoveryEnabled(true)
	if err := registry.Ready(ctx); err != nil {
		t.Fatal("Admin recovery owner API unavailable", err)
	}
	proposal, err := operations.Submit(actor(requester), command)
	if err != nil || proposal.Status != adminops.StatusPending {
		t.Fatal("governed recovery proposal failed", proposal, err)
	}
	if _, err := operations.Approve(actor(requester), proposal.ID, proposal.Revision); !errors.Is(err, adminops.ErrFourEyesRequired) {
		t.Fatal("self approval accepted", err)
	}
	if _, err := operations.Approve(actor(approver), proposal.ID, proposal.Revision); !errors.Is(err, adminops.ErrErasureExecutionBlocked) {
		t.Fatal("disabled namespace accepted recovery approval", err)
	}
	exec(`UPDATE media.bound_photo_restore_recovery_scopes SET enabled=true WHERE namespace_id=$1`, binding.GenerationID)
	approved, err := operations.Approve(actor(approver), proposal.ID, proposal.Revision)
	if err != nil || approved.Status != adminops.StatusExecuted {
		t.Fatal("independent current India approval failed", approved, err)
	}
	if replay, err := operations.Approve(actor(approver), proposal.ID, proposal.Revision); err != nil || replay.Revision != approved.Revision {
		t.Fatal("lost approval reply changed reservation", replay, err)
	}
	const role = "planext4u_media_bound_photo_restore_recovery_runtime"
	login, password := "photo_recovery_"+strings.ReplaceAll(uuid.NewString(), "-", ""), uuid.NewString()
	identifier := pgx.Identifier{login}.Sanitize()
	exec("CREATE ROLE " + identifier + " LOGIN NOINHERIT NOSUPERUSER NOCREATEROLE NOCREATEDB NOREPLICATION NOBYPASSRLS PASSWORD '" + password + "'")
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := db.Exec(cleanup, "DROP ROLE "+identifier); err != nil {
			t.Error("disposable recovery login cleanup", err)
		}
	})
	exec("GRANT " + role + " TO " + identifier)
	cfg := db.Config()
	cfg.ConnConfig.User, cfg.ConnConfig.Password = login, password
	cfg.MaxConns, cfg.MinConns = 1, 0
	cfg.AfterConnect = func(ctx context.Context, connection *pgx.Conn) error {
		_, err := connection.Exec(ctx, "SET ROLE "+role)
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	authority, err := media.NewPostgresPhotoRestoreRecovery(pool, pin, inventory.SHA256, uuid.MustParse(asset), approved.ID, time.Second)
	if err != nil || authority.Ready(ctx) != nil {
		t.Fatal("dedicated recovery login unavailable", err)
	}
	token := uuid.New()
	lease, err := authority.Claim(ctx, token)
	if err != nil {
		t.Fatal("exact recovery claim failed", err)
	}
	if _, err := authority.Claim(ctx, uuid.New()); !errors.Is(err, media.ErrVersionPurgeBlocked) {
		t.Fatal("competing recovery lease accepted", err)
	}
	retry, err := authority.Claim(ctx, token)
	if err != nil {
		t.Fatal("lost claim reply could not recover", err)
	}
	request, err := lease.PendingRequest(ctx)
	if err != nil || request.Candidate.Anchor != prior.Pending.Anchor || request.PriorPendingSHA256 != prior.SHA256 || request.Candidate.PolicyRevision != revision {
		t.Fatal("lease did not preserve exact two-object predecessor", request, err)
	}
	if again, err := retry.PendingRequest(ctx); err != nil || again != request {
		t.Fatal("claim retry changed receipt authority", err)
	}
	adoptCommand := qualifyApprovedPhotoRecoveryCommand(t, ctx, db, journalPath, storePath, material, verificationKey, pin, request, inventory.SHA256, login, password, token)
	exec(`UPDATE configuration.admin_role_bindings SET roles='{}' WHERE subject_id=$1`, approver)
	if _, err := lease.PendingRequest(ctx); !errors.Is(err, media.ErrVersionPurgeBlocked) {
		t.Fatal("revoked approver retained recovery authority", err)
	}
	exec(`UPDATE configuration.admin_role_bindings SET roles=ARRAY['SUPER_ADMIN'] WHERE subject_id=$1`, approver)
	if _, err := lease.PendingRequest(ctx); err != nil {
		t.Fatal("restored exact authority did not recover lease", err)
	}
	if status, err := restorer.Finish(ctx); err != nil || status != "QUARANTINED" {
		t.Fatal("fresh approval or lease released quarantine", status, err)
	}
	status := func(want string) {
		t.Helper()
		got, err := registry.BoundDeliveryPhotoRestoreRecoveryStatus(ctx, erasurepolicy.Scope{TenantID: tenant, IssuingCountry: "IN"}, approved.ID,
			func(ctx context.Context, tx pgx.Tx) error {
				return policy.AuthorizeCountryErasureStatus(ctx, tx, actor(requester))
			})
		if err != nil || got != want {
			t.Fatalf("current managed status=%s want=%s: %v", got, want, err)
		}
	}
	status("RUNNING")
	registry.SetBoundDeliveryPhotoRestoreRecoveryEnabled(false)
	registry.SetCountryErasureEnabled(false, false)
	status("RUNNING") // Pausing execution must not hide historical reservations.
	exec(`UPDATE media.bound_photo_restore_recovery_scopes SET enabled=false WHERE namespace_id=$1`, binding.GenerationID)
	status("BLOCKED")
	if _, err := lease.PendingRequest(ctx); !errors.Is(err, media.ErrVersionPurgeBlocked) {
		t.Fatal("paused recovery scope retained execution authority", err)
	}
	exec(`UPDATE media.bound_photo_restore_recovery_scopes SET enabled=true WHERE namespace_id=$1`, binding.GenerationID)
	protector, err := mediaerasurejournal.NewProtectionAuthority(journal, store, 64, material.signer)
	if err != nil {
		t.Fatal(err)
	}
	guard := &approvedPhotoRecoveryGuard{lease: lease, pin: pin, loseReply: true}
	if _, err := protector.RecoverPhotoPendingReceipt(ctx, request, guard); !errors.Is(err, media.ErrDependency) {
		t.Fatal("lost journal acknowledgement did not remain uncertain", err)
	}
	guard.loseReply = false
	successor, err := protector.RecoverPhotoPendingReceipt(ctx, request, guard)
	if err != nil || successor.Generation != pin.Checkpoint.Generation+1 || successor.SHA256 == pin.Checkpoint.SHA256 {
		t.Fatal("protected fresh receipt did not recover exact successor", successor, err)
	}
	if again, err := protector.RecoverPhotoPendingReceipt(ctx, request, guard); err != nil || again != successor {
		t.Fatal("repeated preparation changed signed successor", again, err)
	}
	readJournal, err := mediaerasurejournal.OpenDeliveryPhotoDirectory(ctx, journalPath, journalID, material.key)
	if err != nil {
		t.Fatal(err)
	}
	defer readJournal.Close()
	readStore, err := mediaerasurejournal.OpenCheckpointStore(ctx, storePath, journalID, journalDigest, verificationKey)
	if err != nil {
		t.Fatal(err)
	}
	defer readStore.Close()
	raw, err := json.Marshal(request.Candidate)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	providerRequest := media.PhotoBundleRecoveryRequest{RestoreID: pin.RestoreID, OriginalPendingSHA256: prior.SHA256, PendingSHA256: hex.EncodeToString(sum[:])}
	resolve := func(held context.Context, checked mediaerasurejournal.PhotoPendingRecoveryRequest, expected mediaerasurejournal.CheckpointRef) (mediaerasurejournal.PendingReceipt, mediaerasurejournal.PendingReceipt, error) {
		if checked != request || expected != successor {
			t.Fatal("provider resolver received changed recovery scope")
		}
		return readStore.ReadProtectedPhotoPendingRecovery(held, readJournal, 64, checked, expected, guard.CheckPhotoRecoveryPin)
	}
	calls := 0
	if err := lease.WithPhotoProviderRecoveryDatabaseAuthorization(ctx, providerRequest, successor, resolve, func(held context.Context, authorization media.PhotoRestoreRecoveryDatabaseAuthorization) error {
		calls++
		if authorization.OriginalPending != prior || authorization.Pending.Pending != request.Candidate || authorization.Asset.ID != asset ||
			authorization.Asset.State != media.StateDeleted || authorization.OriginalMetadata.SHA256 != prior.Pending.Anchor.ProviderSHA256 ||
			authorization.OriginalMetadata.SizeBytes != 9 || authorization.CheckDatabaseAuthority == nil {
			t.Fatal("provider phase lost two-object owner provenance")
		}
		return authorization.CheckDatabaseAuthority(held)
	}); err != nil || calls != 1 {
		t.Fatal("separate protected provider authorization failed", err, calls)
	}
	providerRequest.OriginalPendingSHA256 = strings.Repeat("f", 64)
	if err := lease.WithPhotoProviderRecoveryDatabaseAuthorization(ctx, providerRequest, successor, resolve, func(context.Context, media.PhotoRestoreRecoveryDatabaseAuthorization) error {
		t.Fatal("altered predecessor reached provider callback")
		return nil
	}); !errors.Is(err, media.ErrVersionPurgeBlocked) {
		t.Fatal("altered predecessor was authorized", err)
	}
	if _, err := media.LoadBoundPhotoRestorePlan(ctx, pin, readJournal, readStore, verificationKey, 64); err == nil {
		t.Fatal("reserved successor admitted ordinary restore serving")
	}
	nextID := uuid.NewString()
	observer := photoPendingRecoveryObserver(func(ctx context.Context, pending mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error) {
		if pending.Pending != request.Candidate {
			t.Fatal("verification observed another photo bundle")
		}
		var now time.Time
		if err := db.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
			t.Fatal(err)
		}
		return mediaerasurejournal.Verified{Lookup: pending.Pending.Lookup(), PendingSHA256: pending.SHA256, ObservedAt: now.UTC(), ProofSHA256: strings.Repeat("e", 64)}, nil
	})
	verifiedRef, err := protector.RecoverPhotoReservedVerifiedReceipt(ctx, request, successor, nextID, guard, observer)
	if err != nil {
		t.Fatal("protected photo verification failed", err)
	}
	nextPin := pin
	nextPin.RestoreID, nextPin.Checkpoint = nextID, verifiedRef
	if _, err := media.LoadBoundPhotoRestorePlan(ctx, nextPin, readJournal, readStore, verificationKey, 64); err == nil {
		t.Fatal("completion successor admitted ordinary serving")
	}
	staged, err := media.LoadBoundPhotoRecoveryReconciliationPlan(ctx, nextPin, readJournal, readStore, verificationKey, 64)
	if err != nil {
		t.Fatal("exact staged successor unavailable", err)
	}
	pinFile := filepath.Join(t.TempDir(), "independent-photo-successor")
	pinBody, err := json.Marshal(nextPin)
	if err != nil || os.WriteFile(pinFile, pinBody, 0600) != nil {
		t.Fatal("independent successor pin unavailable", err)
	}
	checkNext := func(ctx context.Context) error {
		current, err := mediaerasurejournal.ReadRestorePin(pinFile)
		if err != nil || current != nextPin {
			return media.ErrDependency
		}
		return ctx.Err()
	}
	completion, err := media.NewBoundPhotoRecoveryCompletion(owner, nextPin, checkNext)
	if err != nil {
		t.Fatal(err)
	}
	if err := protector.AdoptPhotoVerifiedRecoveryCompletion(ctx, nextPin, completion); err == nil {
		t.Fatal("completion adopted before current owner reconciliation")
	}
	nextOwner, err := media.NewBoundPhotoRestorer(owner, staged)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := nextOwner.Reconcile(ctx, nil, checkNext); err != nil || result.Status != "QUARANTINED" {
		t.Fatal("unobserved successor did not retain quarantine", result, err)
	}
	if err := protector.AdoptPhotoVerifiedRecoveryCompletion(ctx, nextPin, completion); err == nil {
		t.Fatal("local tombstone substituted for two-object provider reconciliation")
	}
	restoreObserver := photoRestoreObserver{verify: func(ctx context.Context, status mediaerasurejournal.Status) (string, time.Time, error) {
		if status.Pending.Pending != request.Candidate || status.Verified == nil {
			t.Fatal("successor reconciliation selected another signed receipt")
		}
		var now time.Time
		if err := db.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
			t.Fatal(err)
		}
		return strings.Repeat("f", 64), now.UTC(), nil
	}}
	if result, err := nextOwner.Reconcile(ctx, restoreObserver, checkNext); err != nil || result.Status != "RELEASED" || result.ProviderReconciled != 1 {
		t.Fatal("exact successor owner did not reconcile", result, err)
	}
	if _, err := readStore.PinnedLatest(ctx, nextPin); err == nil {
		t.Fatal("owner reconciliation bypassed independent completion adoption")
	}
	nextHead, err := readStore.PinnedRestoreLatest(ctx, nextPin)
	if err != nil {
		t.Fatal(err)
	}
	nextInventory, err := readJournal.Reconcile(ctx, 64, nextHead, nextPin.Checkpoint, verificationKey)
	if err != nil || len(nextInventory.Assets) != 1 || len(nextInventory.Assets[0].Approvals) != 2 || nextInventory.Assets[0].Approvals[1].Verified == nil {
		t.Fatal("completion verification inventory unavailable", err)
	}
	verifiedSHA := nextInventory.Assets[0].Approvals[1].Verified.SHA256
	assertCompletionBlocked := func(t *testing.T, guard *media.BoundPhotoRecoveryCompletion, inventory, verified string) {
		t.Helper()
		applied := false
		if err := guard.WithPhotoReconciledRecoverySuccessor(ctx, nextPin, inventory, verified, func(context.Context) error {
			applied = true
			return nil
		}); err == nil || applied {
			t.Fatal("invalid completion authority reached journal adoption", err, applied)
		}
	}
	t.Run("completion_rejects_other_inventory_and_receipt", func(t *testing.T) {
		assertCompletionBlocked(t, completion, strings.Repeat("0", 64), verifiedSHA)
		assertCompletionBlocked(t, completion, nextInventory.SHA256, strings.Repeat("0", 64))
	})
	t.Run("completion_requires_media_owner", func(t *testing.T) {
		wrongRole, err := media.NewBoundPhotoRecoveryCompletion(admin, nextPin, checkNext)
		if err != nil {
			t.Fatal(err)
		}
		assertCompletionBlocked(t, wrongRole, nextInventory.SHA256, verifiedSHA)
	})
	t.Run("completion_rechecks_independent_pin", func(t *testing.T) {
		otherPin := nextPin
		otherPin.RestoreID = uuid.NewString()
		body, err := json.Marshal(otherPin)
		if err != nil || os.WriteFile(pinFile, body, 0600) != nil {
			t.Fatal("replacement pin unavailable", err)
		}
		t.Cleanup(func() {
			if err := os.WriteFile(pinFile, pinBody, 0600); err != nil {
				t.Error(err)
			}
		})
		assertCompletionBlocked(t, completion, nextInventory.SHA256, verifiedSHA)
	})
	t.Run("completion_rechecks_held_database_connection", func(t *testing.T) {
		cfg := owner.Config()
		cfg.MaxConns = 1
		heldOwner, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer heldOwner.Close()
		var pid int
		if err := heldOwner.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		heldGuard, err := media.NewBoundPhotoRecoveryCompletion(heldOwner, nextPin, checkNext)
		if err != nil {
			t.Fatal(err)
		}
		entered := false
		err = heldGuard.WithPhotoReconciledRecoverySuccessor(ctx, nextPin, nextInventory.SHA256, verifiedSHA, func(held context.Context) error {
			entered = true
			var terminated bool
			if err := db.QueryRow(ctx, `SELECT pg_terminate_backend($1,5000)`, pid).Scan(&terminated); err != nil || !terminated {
				t.Fatal("held connection did not terminate", err)
			}
			if err := heldGuard.CheckPhotoRecoveryPin(held, nextPin); err == nil {
				t.Fatal("lost owner connection retained completion authority")
			}
			return media.ErrDependency
		})
		if err == nil || !entered {
			t.Fatal("completion connection-loss gate was not exercised", err, entered)
		}
	})
	if _, err := readStore.PinnedLatest(ctx, nextPin); err == nil {
		t.Fatal("blocked completion attempts cleared the journal fence")
	}
	ownerLogin, ownerPassword := "photo_completion_"+strings.ReplaceAll(uuid.NewString(), "-", ""), uuid.NewString()
	ownerIdentifier := pgx.Identifier{ownerLogin}.Sanitize()
	exec("CREATE ROLE " + ownerIdentifier + " LOGIN NOINHERIT NOSUPERUSER NOCREATEROLE NOCREATEDB NOREPLICATION NOBYPASSRLS PASSWORD '" + ownerPassword + "'")
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := db.Exec(cleanup, "DROP ROLE "+ownerIdentifier); err != nil {
			t.Error("disposable completion login cleanup", err)
		}
	})
	exec("GRANT planext4u_media_owner TO " + ownerIdentifier)
	adoptCommand(nextPin, journalPath, storePath, ownerLogin, ownerPassword)
	if err := protector.AdoptPhotoVerifiedRecoveryCompletion(ctx, nextPin, completion); err != nil {
		t.Fatal("exact independent API completion adoption failed", err)
	}
	if _, err := media.LoadBoundPhotoRestorePlan(ctx, nextPin, readJournal, readStore, verificationKey, 64); err != nil {
		t.Fatal("ordinary admission did not recover after exact completion adoption", err)
	}
}

type approvedPhotoRecoveryCheckKey struct{}

type approvedPhotoRecoveryGuard struct {
	lease     *media.PhotoRestoreRecoveryLease
	pin       mediaerasurejournal.RestorePin
	loseReply bool
}

func (g *approvedPhotoRecoveryGuard) CheckPhotoRecoveryPin(ctx context.Context, pin mediaerasurejournal.RestorePin) error {
	if pin != g.pin {
		return mediaerasurejournal.ErrCheckpointMismatch
	}
	if check, ok := ctx.Value(approvedPhotoRecoveryCheckKey{}).(func(context.Context) error); ok {
		return check(ctx)
	}
	return ctx.Err()
}

func (g *approvedPhotoRecoveryGuard) WithPhotoPendingRecoveryAuthorization(ctx context.Context, request mediaerasurejournal.PhotoPendingRecoveryRequest, inventory string, apply func(context.Context) error) error {
	return g.lease.WithPhotoPendingRecoveryDatabaseAuthorization(ctx, request, inventory, func(held context.Context, check func(context.Context) error) error {
		if err := check(held); err != nil {
			return err
		}
		if err := apply(context.WithValue(held, approvedPhotoRecoveryCheckKey{}, check)); err != nil {
			return err
		}
		if g.loseReply {
			return media.ErrDependency
		}
		return check(held)
	})
}
