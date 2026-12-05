//go:build integration

package media_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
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
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

func TestPostgresBoundSignatureRestoreRecoveryExecution(t *testing.T) {
	const env = "BOUND_SIGNATURE_RESTORE_RECOVERY_EXECUTION_DATABASE_TEST_URL"
	if dsn := os.Getenv(env); dsn != "" {
		target, err := url.Parse(dsn)
		if err != nil || target.Hostname() != "127.0.0.1" || !strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("restore recovery authority requires a disposable local database")
		}
	}
	f := newExpiredErasureFixture(t, env)
	if err := f.mediaMigration(f.ctx, 18, false); err != nil {
		t.Fatalf("empty Media18 rollback: %v", err)
	}
	if err := f.mediaMigration(f.ctx, 18, true); err != nil {
		t.Fatalf("empty Media18 reinstall: %v", err)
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
        AND has_function_privilege(current_user,
            'media.claim_bound_delivery_signature_restore_recovery(uuid,text,uuid,text,uuid,text,uuid,bigint,text,text,uuid,text,uuid,integer)', 'EXECUTE')
        AND has_function_privilege(current_user,'media.authorize_bound_delivery_signature_restore_recovery(text,uuid,integer)','EXECUTE')
        AND to_regprocedure('media.finish_bound_delivery_signature_restore_recovery(text,uuid,integer,text,text,text,text,bigint,text)') IS NULL`, recoveryRole), true)

	legacy := f.closedDeliverySignature(f.subject, "IN", false)
	ns, journal, asset, incident := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	descriptor, journalDigest, checksum := sum("1"), sum("2"), sum("3")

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
	journalAnchor := mediaerasurejournal.Anchor{
		Scope:  mediaerasurejournal.Scope{TenantID: f.tenant, Country: "IN", SubjectID: f.subject, AssetID: asset, NamespaceID: ns},
		Cohort: mediaerasurejournal.CohortUnusedDeliverySignature, ResourceID: legacy.ResourceID, OriginalChangeID: priorChange,
		RetainedRevision: 3, TombstoneRevision: 4, NamespaceSHA256: descriptor, ProviderVersionID: version,
		ProviderSHA256: checksum, LastRetainedAt: expires.UTC(), UploadExpiresAt: expires.UTC(),
	}
	anchor, err := mediaerasurejournal.AnchorDigest(journalAnchor)
	if err != nil {
		t.Fatal(err)
	}
	pendingReceipt := func(p mediaerasurejournal.Pending) mediaerasurejournal.PendingReceipt {
		t.Helper()
		payload, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		hash := sha256.Sum256(payload)
		r := mediaerasurejournal.PendingReceipt{Pending: p, SHA256: hex.EncodeToString(hash[:])}
		if !r.Valid() {
			t.Fatal("fixture produced invalid canonical pending receipt")
		}
		return r
	}
	priorReceipt := pendingReceipt(mediaerasurejournal.Pending{Anchor: journalAnchor, ApprovalChangeID: priorChange, PolicyRevision: 1,
		EvidenceID: f.proof, CatalogSHA256: erasurepolicy.CatalogFingerprint(), AuthorizedAt: retained.UTC(), CutoffAt: retained.UTC()})
	pending := priorReceipt.SHA256
	const inventoryBound = 32
	journalPath, checkpointPath := t.TempDir(), t.TempDir()
	for _, path := range []string{journalPath, checkpointPath} {
		if err := os.Chmod(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	verificationKey, signer, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := mediaerasurejournal.ProvisionDirectory(f.ctx, journalPath, journal, key); err != nil {
		t.Fatal(err)
	}
	mounted, err := mediaerasurejournal.OpenDirectory(f.ctx, journalPath, journal, key)
	if err != nil {
		t.Fatal(err)
	}
	defer mounted.Close()
	if actual, err := mounted.AppendPending(f.ctx, priorReceipt.Pending); err != nil || actual != priorReceipt {
		t.Fatalf("write old exact Pending fixture: %v", err)
	}
	if err := mediaerasurejournal.ProvisionCheckpointStore(f.ctx, checkpointPath, journalDigest, mounted, inventoryBound, signer); err != nil {
		t.Fatal(err)
	}
	store, err := mediaerasurejournal.OpenCheckpointStore(f.ctx, checkpointPath, journal, journalDigest, verificationKey)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	predecessor, predecessorRef, err := store.Latest(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	checkpoint, inventory := predecessorRef.SHA256, predecessor.Checkpoint.InventorySHA256
	signerAuthority, err := mediaerasurejournal.NewProtectionAuthority(mounted, store, inventoryBound, signer)
	if err != nil {
		t.Fatal(err)
	}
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
	const begin = "SELECT media.begin_bound_delivery_signature_restore($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)"
	const configured = "SELECT media.bound_signature_restore_recovery_incident_configured($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)"
	const reapply = "SELECT media.reapply_bound_delivery_signature_restore_asset($1,$2,$3,$4,$5,$6,NULL,NULL)"
	gen := int64(predecessorRef.Generation)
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

	f.policy(1, 0)
	assertState(owner.QueryRow(f.ctx, reapply, f.tenant, "IN", ns, checkpoint, incident, asset), "TOMBSTONED")
	f.registry.SetBoundDeliverySignatureRestoreRecoveryEnabled(true)
	f.live.SetBoundDeliverySignatureRestoreRecoveryEnabled(true)
	f.now = when()
	approved := f.apply(erasurepolicy.RecoverBoundDeliverySignatures, f.subject, map[string]any{
		"jurisdiction": "IN", "expected_revision": 2, "evidence_id": f.proof,
		"namespace_id": ns, "descriptor_sha256": descriptor, "restore_id": incident, "source_generation": gen,
		"source_checkpoint_sha256": checkpoint, "source_inventory_sha256": inventory, "asset_id": asset, "anchor_sha256": anchor,
		"prior_pending_sha256": pending,
	})
	correct := approved.ID
	assertState(f.admin.QueryRow(f.ctx, "SELECT media.bound_delivery_signature_restore_recovery_status($1,'IN',$2)", f.tenant, correct), "PREPARED")
	releaseEvidence := uuid.NewString()
	f.apply(erasurepolicy.RegisterEvidence, releaseEvidence, map[string]any{"jurisdiction": "IN", "expected_revision": 0,
		"reference": uuid.NewString(), "sha256": sum("a")})

	var denied string
	const claim = "SELECT media.claim_bound_delivery_signature_restore_recovery($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)"
	const auth = "SELECT count(*)=1 FROM media.authorize_bound_delivery_signature_restore_recovery($1,$2,$3)"
	claimArgs := func(assetID, token string, drain int) []any {
		return []any{f.tenant, "IN", ns, descriptor, journal, journalDigest, incident, gen, checkpoint, inventory, assetID, correct, token, drain}
	}
	expectClaim := func(args []any, want string) {
		t.Helper()
		var got *string
		err := recovery.QueryRow(f.ctx, claim, args...).Scan(&got)
		if err != nil || want == "" && got != nil || want != "" && (got == nil || *got != want) {
			t.Fatalf("exact lease claim expected %q: %v", want, err)
		}
	}
	if wait := time.Until(expires.Add(1050 * time.Millisecond)); wait > 0 {
		time.Sleep(wait)
	}
	firstToken := uuid.NewString()
	expectClaim(claimArgs(uuid.NewString(), firstToken, 1), "")
	wrongJournal := claimArgs(asset, firstToken, 1)
	wrongJournal[4] = uuid.NewString()
	expectClaim(wrongJournal, "")
	expectClaim(claimArgs(asset, firstToken, 86400), "")
	assertDenied(oldWorker.QueryRow(f.ctx, claim, claimArgs(asset, firstToken, 1)...).Scan(&denied), "42501")
	assertDenied(f.admin.QueryRow(f.ctx, claim, claimArgs(asset, firstToken, 1)...).Scan(&denied), "42501")
	assertDenied(app.QueryRow(f.ctx, auth, correct, firstToken, 1).Scan(&denied), "42501")
	assertDenied(recovery.QueryRow(f.ctx, "SELECT token FROM media.bound_signature_restore_recovery_leases").Scan(&denied), "42501")
	expectClaim(claimArgs(asset, firstToken, 1), correct)
	expectClaim(claimArgs(asset, firstToken, 1), correct)
	expectClaim(claimArgs(asset, uuid.NewString(), 1), "")
	assertBool(recovery.QueryRow(f.ctx, auth, correct, uuid.NewString(), 1), false)
	assertBool(recovery.QueryRow(f.ctx, auth, correct, firstToken, 2), false)

	pin := mediaerasurejournal.RestorePin{RestoreID: incident, Scope: mediaerasurejournal.RestoreScope{
		TenantID: f.tenant, Country: "IN", NamespaceID: ns, NamespaceSHA256: descriptor,
	}, JournalID: journal, JournalSHA256: journalDigest, Checkpoint: mediaerasurejournal.CheckpointRef{Generation: uint64(gen), SHA256: checkpoint}}
	// Connect as the actual least-privilege login, not through SET ROLE on the test superuser.
	login, password := "test_recovery_"+strings.ReplaceAll(uuid.NewString(), "-", ""), uuid.NewString()
	loginIdentifier := pgx.Identifier{login}.Sanitize()
	f.exec("CREATE ROLE " + loginIdentifier + " LOGIN NOINHERIT NOSUPERUSER NOCREATEROLE NOCREATEDB NOREPLICATION NOBYPASSRLS PASSWORD '" + password + "'")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(f.ctx), 5*time.Second)
		defer cancel()
		if _, err := f.root.Exec(ctx, "DROP ROLE "+loginIdentifier); err != nil {
			t.Error("drop disposable recovery login:", err)
		}
	})
	f.exec("GRANT " + recoveryRole + " TO " + loginIdentifier)
	loginConfig := f.root.Config()
	loginConfig.ConnConfig.User, loginConfig.ConnConfig.Password = login, password
	loginConfig.MaxConns, loginConfig.MinConns = 1, 0
	loginConfig.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE "+recoveryRole)
		return err
	}
	authenticated, err := pgxpool.NewWithConfig(f.ctx, loginConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer authenticated.Close()
	authority, err := media.NewPostgresSignatureRestoreRecovery(authenticated, pin, inventory, uuid.MustParse(asset), correct, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := authority.Ready(f.ctx); err != nil {
		t.Fatalf("dedicated role startup: %v", err)
	}
	for _, foreignPool := range []struct {
		role  string
		ready func(context.Context) error
	}{
		{role: "owner login with SET ROLE", ready: func(ctx context.Context) error {
			foreign, err := media.NewPostgresSignatureRestoreRecovery(recovery, pin, inventory, uuid.MustParse(asset), correct, time.Second)
			if err != nil {
				return err
			}
			return foreign.Ready(ctx)
		}},
		{role: "legacy worker", ready: func(ctx context.Context) error {
			foreign, err := media.NewPostgresSignatureRestoreRecovery(oldWorker, pin, inventory, uuid.MustParse(asset), correct, time.Second)
			if err != nil {
				return err
			}
			return foreign.Ready(ctx)
		}},
		{role: "admin", ready: func(ctx context.Context) error {
			foreign, err := media.NewPostgresSignatureRestoreRecovery(f.admin, pin, inventory, uuid.MustParse(asset), correct, time.Second)
			if err != nil {
				return err
			}
			return foreign.Ready(ctx)
		}},
	} {
		if err := foreignPool.ready(f.ctx); !errors.Is(err, media.ErrDependency) {
			t.Fatalf("%s accepted for adapter startup: %v", foreignPool.role, err)
		}
	}
	f.exec("GRANT SELECT ON media.bound_signature_restore_recovery_leases TO " + recoveryRole)
	readyErr := authority.Ready(f.ctx)
	f.exec("REVOKE SELECT ON media.bound_signature_restore_recovery_leases FROM " + recoveryRole)
	if !errors.Is(readyErr, media.ErrDependency) {
		t.Fatalf("excess table grant accepted: %v", readyErr)
	}
	goLease, err := authority.Claim(f.ctx, uuid.MustParse(firstToken))
	if err != nil {
		t.Fatalf("recover acknowledged first claim: %v", err)
	}
	goRequest, err := goLease.PendingRequest(f.ctx)
	if err != nil {
		t.Fatalf("canonical Pending from SQL: %v", err)
	}
	if goRequest.Pin != pin || goRequest.PriorLookup != priorReceipt.Pending.Lookup() ||
		goRequest.PriorPendingSHA256 != pending || goRequest.Candidate.Anchor != journalAnchor ||
		goRequest.Candidate.ApprovalChangeID != correct || goRequest.Candidate.PolicyRevision != 2 ||
		!goRequest.Candidate.AuthorizedAt.After(retained) || goRequest.Candidate.CutoffAt.After(retained) {
		t.Fatal("canonical Pending does not match exact immutable incident and approval")
	}
	requireAssetLock := func() {
		t.Helper()
		assertBool(f.root.QueryRow(f.ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-signature:'||$1::text,0))", asset), false)
	}
	neverApply := func(context.Context, func(context.Context) error) error {
		t.Fatal("unauthorized journal callback")
		return nil
	}
	altered := goRequest
	altered.Candidate.CutoffAt = altered.Candidate.CutoffAt.Add(time.Microsecond)
	if err := goLease.WithPendingRecoveryDatabaseAuthorization(f.ctx, altered, inventory, neverApply); !errors.Is(err, media.ErrVersionPurgeBlocked) {
		t.Fatalf("changed journal request: %v", err)
	}
	if err := goLease.WithPendingRecoveryDatabaseAuthorization(f.ctx, goRequest, sum("8"), neverApply); !errors.Is(err, media.ErrInvalidRequest) {
		t.Fatalf("changed journal inventory: %v", err)
	}
	casMarker := errors.New("synthetic journal callback returned an acknowledgement error")
	var journalCheck func(context.Context) error
	if err := goLease.WithPendingRecoveryDatabaseAuthorization(f.ctx, goRequest, inventory, func(held context.Context, check func(context.Context) error) error {
		requireAssetLock()
		if _, err := goLease.PendingRequest(held); !errors.Is(err, media.ErrInvalidRequest) {
			t.Fatalf("nested lookup: %v", err)
		}
		if err := check(held); err != nil {
			t.Fatal(err)
		}
		journalCheck = check
		return casMarker
	}); !errors.Is(err, casMarker) {
		t.Fatalf("callback error propagated: %v", err)
	}
	if err := journalCheck(f.ctx); !errors.Is(err, media.ErrVersionPurgeBlocked) {
		t.Fatalf("escaped journal database authority remained usable: %v", err)
	}
	assertBool(f.root.QueryRow(f.ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-signature:'||$1::text,0))", asset), true)
	if err := goLease.WithPendingRecoveryDatabaseAuthorization(f.ctx, goRequest, inventory, func(held context.Context, check func(context.Context) error) error {
		requireAssetLock()
		var pid int32
		if err := f.root.QueryRow(f.ctx, `SELECT pid FROM pg_stat_activity
			WHERE usename=$1 AND datname=current_database() AND state='idle in transaction'`, login).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		assertBool(f.root.QueryRow(f.ctx, "SELECT pg_terminate_backend($1,5000)", pid), true)
		return check(held)
	}); !errors.Is(err, media.ErrDependency) {
		t.Fatalf("disconnected journal session remained authorized: %v", err)
	}
	assertBool(f.root.QueryRow(f.ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-signature:'||$1::text,0))", asset), true)

	currentReceipt := pendingReceipt(goRequest.Candidate)
	checkPin := func(ctx context.Context, checked mediaerasurejournal.RestorePin) error {
		if checked != pin {
			return mediaerasurejournal.ErrCheckpointMismatch
		}
		return ctx.Err()
	}
	loseAcknowledgement := true
	guard := restoreRecoveryDBTestGuard{pin: checkPin, with: func(ctx context.Context, request mediaerasurejournal.PendingRecoveryRequest, digest string, apply func(context.Context) error) error {
		return goLease.WithPendingRecoveryDatabaseAuthorization(ctx, request, digest, func(held context.Context, check func(context.Context) error) error {
			requireAssetLock()
			if err := check(held); err != nil {
				return err
			}
			if err := apply(held); err != nil || !loseAcknowledgement {
				return err
			}
			return casMarker
		})
	}}
	if ref, err := signerAuthority.RecoverPendingReceipt(f.ctx, goRequest, guard); !errors.Is(err, casMarker) || ref != (mediaerasurejournal.CheckpointRef{}) {
		t.Fatalf("lost ack after actual protected journal CAS: %v", err)
	}
	loseAcknowledgement = false
	successor, err := signerAuthority.RecoverPendingReceipt(f.ctx, goRequest, guard)
	if err != nil || successor.Generation != uint64(gen)+1 || successor.SHA256 == checkpoint {
		t.Fatalf("exact protected successor after lost ack: %v", err)
	}
	readStore, err := mediaerasurejournal.OpenCheckpointStore(f.ctx, checkpointPath, journal, journalDigest, verificationKey)
	if err != nil {
		t.Fatal(err)
	}
	defer readStore.Close()
	readJournal, err := mediaerasurejournal.OpenDirectory(f.ctx, journalPath, journal, key)
	if err != nil {
		t.Fatal(err)
	}
	defer readJournal.Close()
	brokerRequest := media.SignatureOriginalRecoveryRequest{RestoreID: incident, OriginalPendingSHA256: pending, PendingSHA256: currentReceipt.SHA256}
	resolve := func(held context.Context, request mediaerasurejournal.PendingRecoveryRequest, head mediaerasurejournal.CheckpointRef) (mediaerasurejournal.PendingReceipt, mediaerasurejournal.PendingReceipt, error) {
		requireAssetLock()
		if request != goRequest || head != successor {
			t.Fatal("read-only resolver received wrong reservation or signed successor")
		}
		if err := authority.Ready(held); !errors.Is(err, media.ErrInvalidRequest) {
			t.Fatalf("nested readiness: %v", err)
		}
		return readStore.ReadProtectedPendingRecovery(held, readJournal, inventoryBound, request, head, checkPin)
	}
	neverProvider := func(context.Context, media.SignatureRestoreRecoveryDatabaseAuthorization) error {
		t.Fatal("unauthorized provider callback")
		return nil
	}
	wrong := brokerRequest
	wrong.PendingSHA256 = sum("9")
	if err := goLease.WithProviderRecoveryDatabaseAuthorization(f.ctx, wrong, successor, resolve, neverProvider); !errors.Is(err, media.ErrVersionPurgeBlocked) {
		t.Fatalf("wrong current pending digest: %v", err)
	}
	if err := goLease.WithProviderRecoveryDatabaseAuthorization(f.ctx, brokerRequest, pin.Checkpoint, resolve, neverProvider); !errors.Is(err, media.ErrInvalidRequest) {
		t.Fatalf("pinned predecessor accepted as successor: %v", err)
	}
	if err := goLease.WithProviderRecoveryDatabaseAuthorization(f.ctx, brokerRequest, successor,
		func(context.Context, mediaerasurejournal.PendingRecoveryRequest, mediaerasurejournal.CheckpointRef) (mediaerasurejournal.PendingReceipt, mediaerasurejournal.PendingReceipt, error) {
			return currentReceipt, priorReceipt, nil
		}, neverProvider); !errors.Is(err, media.ErrVersionPurgeBlocked) {
		t.Fatalf("swapped dual pending: %v", err)
	}
	var oldCheck func(context.Context) error
	var usedAttemptSHA string
	var usedLeaseUntil time.Time
	if err := goLease.WithProviderRecoveryDatabaseAuthorization(f.ctx, brokerRequest, successor, resolve, func(held context.Context, auth media.SignatureRestoreRecoveryDatabaseAuthorization) error {
		requireAssetLock()
		if auth.Pin != pin || auth.OriginalPending != priorReceipt || auth.Pending != currentReceipt ||
			auth.Cutoff.After(goRequest.Candidate.CutoffAt) || auth.Cutoff.Before(journalAnchor.LastRetainedAt) {
			t.Fatal("provider database authorization scope widened")
		}
		if err := auth.CheckDatabaseAuthority(held); err != nil {
			t.Fatal(err)
		}
		if err := auth.CheckDatabaseAuthority(held); err != nil {
			t.Fatal(err)
		}
		oldCheck = auth.CheckDatabaseAuthority
		usedAttemptSHA, usedLeaseUntil = auth.AttemptSHA256, auth.LeaseUntil
		return nil
	}); err != nil {
		t.Fatalf("exact provider DB callback: %v", err)
	}
	if err := oldCheck(f.ctx); !errors.Is(err, media.ErrVersionPurgeBlocked) {
		t.Fatalf("escaped DB authority remained usable: %v", err)
	}
	assertBool(f.root.QueryRow(f.ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-signature:'||$1::text,0))", asset), true)

	// Approval evidence and held policy are checked again after the claim.
	f.exec("UPDATE admin.changes SET status='REJECTED' WHERE id=$1", correct)
	assertBool(recovery.QueryRow(f.ctx, auth, correct, firstToken, 1), false)
	f.exec("UPDATE admin.changes SET status='EXECUTED' WHERE id=$1", correct)
	executionHold := uuid.NewString()
	f.apply(erasurepolicy.PlaceHold, executionHold, map[string]any{"jurisdiction": "IN", "expected_revision": 0, "subject_id": f.subject,
		"field_id": erasurepolicy.PrivateMediaField, "evidence_id": f.proof, "reason_code": "LEGAL_REVIEW"})
	assertBool(recovery.QueryRow(f.ctx, auth, correct, firstToken, 1), false)
	f.apply(erasurepolicy.ReleaseHold, executionHold, map[string]any{"jurisdiction": "IN", "expected_revision": 1, "evidence_id": releaseEvidence})

	type attempt struct {
		pendingAt, pendingCutoff, authorizedAt, cutoff, until time.Time
		reservation, attempt                                  string
	}
	readAttempt := func(tx pgx.Tx, token string) attempt {
		t.Helper()
		var a attempt
		err := tx.QueryRow(f.ctx, `SELECT pending_authorized_at,pending_cutoff,authorized_at,cutoff,lease_until,reservation_sha256,attempt_sha256
			FROM media.authorize_bound_delivery_signature_restore_recovery($1,$2,1)
			WHERE asset_id=$3 AND tenant_id=$4 AND country='IN' AND owner_id=$5 AND task_id=$6 AND asset_version=4
			  AND namespace_id=$7 AND descriptor_sha256=$8 AND journal_namespace_id=$9 AND journal_descriptor_sha256=$10
			  AND restore_id=$11 AND source_generation=$12 AND source_checkpoint_sha256=$13 AND source_inventory_sha256=$14
			  AND provider_version_id=$15 AND provider_checksum_sha256=$16 AND original_change_id=$17 AND prior_approval_change_id=$17
			  AND prior_policy_revision=1 AND prior_pending_sha256=$18 AND anchor_sha256=$19 AND authority_change_id=$1
			  AND policy_revision=2 AND evidence_id=$20 AND catalog_fingerprint=$21
			  AND reservation_sha256=encode(sha256(convert_to(reservation_record,'UTF8')),'hex')
			  AND attempt_sha256=encode(sha256(convert_to(attempt_record,'UTF8')),'hex')`,
			correct, token, asset, f.tenant, f.subject, legacy.ResourceID, ns, descriptor, journal, journalDigest, incident, gen,
			checkpoint, inventory, version, checksum, priorChange, pending, anchor, f.proof, erasurepolicy.CatalogFingerprint()).
			Scan(&a.pendingAt, &a.pendingCutoff, &a.authorizedAt, &a.cutoff, &a.until, &a.reservation, &a.attempt)
		if err != nil {
			t.Fatalf("exact authorization fields: %v", err)
		}
		if !a.pendingAt.After(retained) || a.cutoff.After(a.pendingCutoff) || a.pendingCutoff.After(a.pendingAt) ||
			a.authorizedAt.Before(a.pendingAt) || !a.until.After(a.authorizedAt) {
			t.Fatal("pending, current cutoff or lease time widened")
		}
		return a
	}
	authTx, err := recovery.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer authTx.Rollback(f.ctx)
	first := readAttempt(authTx, firstToken)
	if usedAttemptSHA != first.attempt || !usedLeaseUntil.Equal(first.until) || usedLeaseUntil.Location() != time.UTC {
		t.Fatal("provider callback did not receive the exact current lease identity")
	}
	if replay := readAttempt(authTx, firstToken); replay != first {
		t.Fatal("same held lease changed authorization")
	}
	assertBool(f.root.QueryRow(f.ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended('erasure-registry:'||$1::text,0))", f.tenant), false)
	assertBool(f.root.QueryRow(f.ctx, `SELECT pg_try_advisory_xact_lock_shared(hashtextextended(
		'media-signature-restore-recovery-incident:'||$1::text||':IN:'||$2::text||':'||$3::text,0))`, f.tenant, ns, incident), false)
	assertBool(f.root.QueryRow(f.ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended('media-delivery-signature-scope:'||$1::text||':IN',0))", f.tenant), false)
	assertBool(f.root.QueryRow(f.ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-signature-task:'||$1::text,0))", legacy.ResourceID), false)
	assertBool(f.root.QueryRow(f.ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-signature:'||$1::text,0))", asset), false)
	assertDenied(f.root.QueryRow(f.ctx, "SELECT id::text FROM media.assets WHERE id=$1 FOR UPDATE NOWAIT", asset).Scan(&denied), "55P03")
	assertDenied(f.root.QueryRow(f.ctx, "SELECT id::text FROM media.upload_sessions WHERE id=$1 FOR UPDATE NOWAIT", asset).Scan(&denied), "55P03")
	if err := authTx.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}

	// Advance only the disposable fixture's lease expiry; the production
	// trigger prohibits this change and a real retry appends a new token.
	_, err = f.root.Exec(f.ctx, "UPDATE media.bound_signature_restore_recovery_leases SET lease_until=leased_at+interval '1 microsecond' WHERE token=$1", firstToken)
	assertDenied(err, "P4M01")
	expireTx, err := f.root.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer expireTx.Rollback(f.ctx)
	if _, err = expireTx.Exec(f.ctx, "ALTER TABLE media.bound_signature_restore_recovery_leases DISABLE TRIGGER signature_restore_recovery_lease_immutable"); err != nil {
		t.Fatal(err)
	}
	if _, err = expireTx.Exec(f.ctx, "UPDATE media.bound_signature_restore_recovery_leases SET lease_until=leased_at+interval '1 microsecond' WHERE token=$1", firstToken); err != nil {
		t.Fatal(err)
	}
	if _, err = expireTx.Exec(f.ctx, "ALTER TABLE media.bound_signature_restore_recovery_leases ENABLE ALWAYS TRIGGER signature_restore_recovery_lease_immutable"); err != nil {
		t.Fatal(err)
	}
	if err = expireTx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	expectClaim(claimArgs(asset, firstToken, 1), "")
	expectClaim(claimArgs(asset, uuid.NewString(), 2), "")
	secondToken := uuid.NewString()
	expectClaim(claimArgs(asset, secondToken, 1), correct)
	assertBool(recovery.QueryRow(f.ctx, auth, correct, firstToken, 1), false)
	nextTx, err := recovery.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer nextTx.Rollback(f.ctx)
	second := readAttempt(nextTx, secondToken)
	if !first.pendingAt.Equal(second.pendingAt) || !first.pendingCutoff.Equal(second.pendingCutoff) ||
		first.reservation != second.reservation || first.attempt == second.attempt || !second.authorizedAt.After(first.authorizedAt) {
		t.Fatal("lease retry changed immutable Pending or reused an attempt digest")
	}
	if err := nextTx.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := goLease.PendingRequest(f.ctx); !errors.Is(err, media.ErrVersionPurgeBlocked) {
		t.Fatalf("expired adapter lease remained authorized: %v", err)
	}
	goSecond, err := authority.Claim(f.ctx, uuid.MustParse(secondToken))
	if err != nil {
		t.Fatal(err)
	}
	secondRequest, err := goSecond.PendingRequest(f.ctx)
	if err != nil || secondRequest != goRequest {
		t.Fatalf("re-leased reservation changed journal request: %v", err)
	}
	if err := f.mediaMigration(f.ctx, 18, false); err == nil || !strings.Contains(err.Error(), "lease history prevents downgrade") {
		t.Fatalf("lease history rollback got %v", err)
	}
	f.policy(2, 0)
	if _, err := goSecond.PendingRequest(f.ctx); !errors.Is(err, media.ErrVersionPurgeBlocked) {
		t.Fatalf("superseded policy remained authorized: %v", err)
	}
	assertBool(recovery.QueryRow(f.ctx, auth, correct, secondToken, 1), false)
	expectClaim(claimArgs(asset, secondToken, 1), "")
	f.exec("UPDATE media.bound_signature_restore_recovery_scopes SET enabled=false WHERE namespace_id=$1", ns)
	assertBool(recovery.QueryRow(f.ctx, configured, configArgs...), false)
	f.exec("UPDATE media.bound_signature_restore_recovery_scopes SET enabled=true WHERE namespace_id=$1", ns)
	assertState(owner.QueryRow(f.ctx, begin, f.tenant, "IN", ns, descriptor, journal, journalDigest, gen+1, sum("9"), sum("a"), journalManifest, uuid.NewString()), "QUARANTINED")
	assertBool(recovery.QueryRow(f.ctx, auth, correct, secondToken, 1), false)
	assertBool(recovery.QueryRow(f.ctx, configured, configArgs...), false)
}

type restoreRecoveryDBTestGuard struct {
	pin  func(context.Context, mediaerasurejournal.RestorePin) error
	with func(context.Context, mediaerasurejournal.PendingRecoveryRequest, string, func(context.Context) error) error
}

func (g restoreRecoveryDBTestGuard) CheckRecoveryPin(ctx context.Context, pin mediaerasurejournal.RestorePin) error {
	return g.pin(ctx, pin)
}

func (g restoreRecoveryDBTestGuard) WithPendingRecoveryAuthorization(ctx context.Context, request mediaerasurejournal.PendingRecoveryRequest, inventory string, apply func(context.Context) error) error {
	return g.with(ctx, request, inventory, apply)
}
