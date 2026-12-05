//go:build linux || darwin

package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

const signatureRestoreRecoveryRole = "planext4u_media_bound_restore_recovery_runtime"

// PostgresSignatureRestoreRecovery is scoped to one independently pinned
// incident and one approved asset. External journal and provider writer
// fences are separate capabilities supplied by the operator.
type PostgresSignatureRestoreRecovery struct {
	pool              *pgxpool.Pool
	pin               mediaerasurejournal.RestorePin
	inventory, change string
	asset             uuid.UUID
	drainSeconds      int32
}

func NewPostgresSignatureRestoreRecovery(pool *pgxpool.Pool, pin mediaerasurejournal.RestorePin, inventory string,
	asset uuid.UUID, change string, drain time.Duration) (*PostgresSignatureRestoreRecovery, error) {
	if pool == nil || !pin.Valid() || pin.Checkpoint.Generation >= math.MaxInt64-1 ||
		!boundSignatureDigest(inventory) || asset == uuid.Nil || !recoveryChangeID(change) || drain < time.Second || drain > 24*time.Hour || drain%time.Second != 0 {
		return nil, ErrInvalidRequest
	}
	return &PostgresSignatureRestoreRecovery{pool: pool, pin: pin, inventory: inventory, change: change, asset: asset,
		drainSeconds: int32(drain / time.Second)}, nil
}

func recoveryChangeID(value string) bool {
	return len(value) == 71 && value[:7] == "change-" && boundSignatureDigest(value[7:])
}

func (authority *PostgresSignatureRestoreRecovery) incidentArgs() []any {
	pin := authority.pin
	return []any{pin.Scope.TenantID, pin.Scope.Country, pin.Scope.NamespaceID, pin.Scope.NamespaceSHA256,
		pin.JournalID, pin.JournalSHA256, pin.RestoreID, int64(pin.Checkpoint.Generation), pin.Checkpoint.SHA256, authority.inventory}
}

const recoveryStartupACL = `WITH allowed(oid) AS (VALUES
	(to_regprocedure('media.bound_signature_restore_recovery_incident_configured(uuid,text,uuid,text,uuid,text,uuid,bigint,text,text)')::oid),
	(to_regprocedure('media.claim_bound_delivery_signature_restore_recovery(uuid,text,uuid,text,uuid,text,uuid,bigint,text,text,uuid,text,uuid,integer)')::oid),
	(to_regprocedure('media.authorize_bound_delivery_signature_restore_recovery(text,uuid,integer)')::oid))
	SELECT current_user::text=$1 AND has_schema_privilege(current_user,'media','USAGE')
		AND NOT has_schema_privilege(current_user,'media','CREATE')
		AND NOT has_schema_privilege(current_user,'public','CREATE')
		AND NOT has_schema_privilege(session_user,'public','CREATE')
		AND NOT has_database_privilege(session_user,current_database(),'CREATE')
		AND EXISTS (SELECT 1 FROM pg_roles r JOIN pg_roles s ON s.rolname=session_user WHERE r.rolname=current_user
			AND NOT (r.rolcanlogin OR r.rolinherit OR r.rolsuper OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication OR r.rolbypassrls)
			AND s.rolcanlogin AND NOT (s.rolinherit OR s.rolsuper OR s.rolcreaterole OR s.rolcreatedb OR s.rolreplication OR s.rolbypassrls)
			AND NOT EXISTS (SELECT 1 FROM pg_auth_members m WHERE m.member=r.oid OR m.roleid=s.oid)
			AND (SELECT count(*)=1 AND bool_and(m.roleid=r.oid AND m.set_option AND NOT (m.admin_option OR m.inherit_option))
				FROM pg_auth_members m WHERE m.member=s.oid))
		AND NOT EXISTS (SELECT 1 FROM pg_namespace n
			WHERE n.nspname NOT IN ('public','information_schema') AND n.nspname !~ '^pg_'
			  AND (has_schema_privilege(session_user,n.oid,'USAGE,CREATE')
			    OR (n.nspname<>'media' AND has_schema_privilege(current_user,n.oid,'USAGE,CREATE'))))
		AND (SELECT count(*)=3 FROM allowed a WHERE a.oid IS NOT NULL AND has_function_privilege(current_user,a.oid,'EXECUTE'))
		AND NOT EXISTS (SELECT 1 FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace
			WHERE n.nspname='media' AND p.prorettype NOT IN ('trigger'::regtype,'event_trigger'::regtype)
			  AND has_function_privilege(current_user,p.oid,'EXECUTE')
			  AND NOT EXISTS (SELECT 1 FROM allowed a WHERE a.oid=p.oid))
		AND NOT EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
			WHERE n.nspname='media' AND c.relkind IN ('r','p','v','m','f')
			  AND (has_table_privilege(current_user,c.oid,'SELECT,INSERT,UPDATE,DELETE,TRUNCATE,REFERENCES,TRIGGER,MAINTAIN')
			    OR has_any_column_privilege(current_user,c.oid,'SELECT,INSERT,UPDATE,REFERENCES')))
		AND NOT EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
			WHERE n.nspname='media' AND c.relkind='S' AND has_sequence_privilege(current_user,c.oid,'USAGE,SELECT,UPDATE'))`

type recoveryDBCallbackKey struct{}

func recoveryDBContext(ctx context.Context) bool {
	return ctx != nil && ctx.Err() == nil && ctx.Value(recoveryDBCallbackKey{}) == nil
}

// Ready checks the effective dedicated role and all Media privileges, then
// verifies exact dormant owner configuration for the pinned incident.
func (authority *PostgresSignatureRestoreRecovery) Ready(ctx context.Context) error {
	if authority == nil || !recoveryDBContext(ctx) {
		return ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var ready bool
	if err := authority.pool.QueryRow(ctx, recoveryStartupACL, signatureRestoreRecoveryRole).Scan(&ready); err != nil || !ready {
		return ErrDependency
	}
	err := authority.pool.QueryRow(ctx, `SELECT media.bound_signature_restore_recovery_incident_configured(
		$1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, authority.incidentArgs()...).Scan(&ready)
	if err != nil || !ready {
		return ErrDependency
	}
	return nil
}

// SignatureRestoreRecoveryLease is a committed claim. The caller supplies
// the same token after an uncertain acknowledgement or a new token after expiry.
type SignatureRestoreRecoveryLease struct {
	authority *PostgresSignatureRestoreRecovery
	token     uuid.UUID
}

func (authority *PostgresSignatureRestoreRecovery) Claim(ctx context.Context, token uuid.UUID) (*SignatureRestoreRecoveryLease, error) {
	if authority == nil || token == uuid.Nil || !recoveryDBContext(ctx) {
		return nil, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := authority.Ready(ctx); err != nil {
		return nil, err
	}
	args := append(authority.incidentArgs(), authority.asset, authority.change, token, authority.drainSeconds)
	var change *string
	err := authority.pool.QueryRow(ctx, `SELECT media.claim_bound_delivery_signature_restore_recovery(
		$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`, args...).Scan(&change)
	if err != nil || ctx.Err() != nil {
		return nil, ErrDependency
	}
	if change == nil {
		return nil, ErrVersionPurgeBlocked
	}
	if *change != authority.change {
		return nil, ErrDependency
	}
	return &SignatureRestoreRecoveryLease{authority: authority, token: token}, nil
}

type signatureRestoreRecoveryDBAttempt struct {
	pendingRequest mediaerasurejournal.PendingRecoveryRequest
	receipt        mediaerasurejournal.PendingReceipt
	priorRevision  int64
	cutoff, until  time.Time
	leaseRemaining time.Duration
	attemptSHA     string
}

func (lease *SignatureRestoreRecoveryLease) readAttempt(ctx context.Context, tx pgx.Tx) (signatureRestoreRecoveryDBAttempt, error) {
	var result signatureRestoreRecoveryDBAttempt
	var asset Asset
	var task, namespace, descriptor, journal, journalDescriptor, restore, checkpoint, inventory string
	var providerVersion, original, priorChange, priorSHA, anchorSHA, approvalChange, evidence, catalog string
	var generation, revision int64
	var sealed, retained, pendingAt, pendingCutoff, authorizedAt time.Time
	var reservationRecord, reservationSHA, attemptRecord string
	authority := lease.authority
	started := time.Now()
	var dbNow time.Time
	err := tx.QueryRow(ctx, `SELECT asset_id::text,tenant_id::text,country,owner_id,task_id::text,asset_version,content_type,size_bytes,
		namespace_id::text,descriptor_sha256,journal_namespace_id::text,journal_descriptor_sha256,
		restore_id::text,source_generation,source_checkpoint_sha256,source_inventory_sha256,
		original_key,provider_version_id,provider_checksum_sha256,grant_created_at,grant_expires_at,sealed_at,last_retained_at,
		original_change_id,prior_approval_change_id,prior_policy_revision,prior_pending_sha256,anchor_sha256,authority_change_id,
		policy_revision,evidence_id::text,catalog_fingerprint,pending_authorized_at,pending_cutoff,authorized_at,cutoff,lease_until,
		reservation_record,reservation_sha256,attempt_record,attempt_sha256,clock_timestamp()
		FROM media.authorize_bound_delivery_signature_restore_recovery($1,$2,$3)`,
		authority.change, lease.token, authority.drainSeconds).Scan(
		&asset.ID, &asset.TenantID, &asset.Country, &asset.OwnerID, &task, &asset.Version, &asset.ContentType, &asset.SizeBytes,
		&namespace, &descriptor, &journal, &journalDescriptor, &restore, &generation, &checkpoint, &inventory,
		&asset.ObjectKey, &providerVersion, &asset.SHA256, &asset.CreatedAt, &asset.UploadExpiresAt, &sealed, &retained,
		&original, &priorChange, &result.priorRevision, &priorSHA, &anchorSHA, &approvalChange, &revision, &evidence, &catalog,
		&pendingAt, &pendingCutoff, &authorizedAt, &result.cutoff, &result.until,
		&reservationRecord, &reservationSHA, &attemptRecord, &result.attemptSHA, &dbNow)
	if errors.Is(err, pgx.ErrNoRows) {
		return result, ErrVersionPurgeBlocked
	}
	if err != nil {
		return result, ErrDependency
	}
	pin := authority.pin
	asset.ResourceID, asset.Purpose, asset.State, asset.ReadyAt = task, PurposeDeliverySignature, StateDeleted, &sealed
	if asset.ID != authority.asset.String() || asset.TenantID != pin.Scope.TenantID || asset.Country != pin.Scope.Country ||
		namespace != pin.Scope.NamespaceID || descriptor != pin.Scope.NamespaceSHA256 || journal != pin.JournalID ||
		journalDescriptor != pin.JournalSHA256 || restore != pin.RestoreID || generation != int64(pin.Checkpoint.Generation) ||
		checkpoint != pin.Checkpoint.SHA256 || inventory != authority.inventory || approvalChange != authority.change ||
		asset.Version != 4 || !validPersistentAsset(asset) || !hasCanonicalSignatureScope(asset) ||
		!validSignatureOriginalVersionID(providerVersion) || !recoveryChangeID(original) || !recoveryChangeID(priorChange) ||
		priorChange == approvalChange || result.priorRevision < 1 || revision <= result.priorRevision ||
		!canonicalSignatureUUID(evidence) || !boundSignatureDigest(catalog) || !boundSignatureDigest(priorSHA) ||
		sealed.Before(asset.CreatedAt) || !asset.UploadExpiresAt.After(asset.CreatedAt) ||
		retained.Before(sealed) || retained.Before(asset.UploadExpiresAt) ||
		pendingAt.IsZero() || pendingCutoff.IsZero() || authorizedAt.IsZero() || result.cutoff.IsZero() ||
		asset.UploadExpiresAt.Add(time.Duration(authority.drainSeconds)*time.Second).After(pendingAt) ||
		pendingCutoff.After(pendingAt) || pendingAt.After(authorizedAt) || retained.After(result.cutoff) ||
		result.cutoff.After(pendingCutoff) || result.until.Sub(authorizedAt) != 90*time.Second ||
		!matchesBoundSignatureRecord(reservationRecord, reservationSHA) || !matchesBoundSignatureRecord(attemptRecord, result.attemptSHA) {
		return result, ErrDependency
	}
	anchor := mediaerasurejournal.Anchor{
		Scope: mediaerasurejournal.Scope{TenantID: asset.TenantID, Country: asset.Country, SubjectID: asset.OwnerID,
			AssetID: asset.ID, NamespaceID: namespace},
		Cohort: mediaerasurejournal.CohortUnusedDeliverySignature, ResourceID: task, OriginalChangeID: original,
		RetainedRevision: 3, TombstoneRevision: asset.Version, NamespaceSHA256: descriptor,
		ProviderVersionID: providerVersion, ProviderSHA256: asset.SHA256, LastRetainedAt: retained.UTC(),
		UploadExpiresAt: asset.UploadExpiresAt.UTC(),
	}
	digest, err := mediaerasurejournal.AnchorDigest(anchor)
	if err != nil || digest != anchorSHA {
		return result, ErrDependency
	}
	candidate := mediaerasurejournal.Pending{Anchor: anchor, ApprovalChangeID: approvalChange, PolicyRevision: revision,
		EvidenceID: evidence, CatalogSHA256: catalog, AuthorizedAt: pendingAt.UTC(), CutoffAt: pendingCutoff.UTC()}
	bytes, err := json.Marshal(candidate)
	if err != nil {
		return result, ErrDependency
	}
	sum := sha256.Sum256(bytes)
	result.receipt = mediaerasurejournal.PendingReceipt{Pending: candidate, SHA256: hex.EncodeToString(sum[:])}
	if !result.receipt.Valid() {
		return result, ErrDependency
	}
	result.pendingRequest = mediaerasurejournal.PendingRecoveryRequest{Pin: pin,
		PriorLookup:        mediaerasurejournal.Lookup{Scope: anchor.Scope, ApprovalChangeID: priorChange},
		PriorPendingSHA256: priorSHA, ReservationSHA256: reservationSHA, Candidate: candidate}
	result.cutoff = result.cutoff.UTC()
	result.leaseRemaining = result.until.Sub(dbNow) - time.Since(started)
	return result, nil
}

func (lease *SignatureRestoreRecoveryLease) withAttempt(ctx context.Context,
	apply func(context.Context, pgx.Tx, signatureRestoreRecoveryDBAttempt) error) (result error) {
	if lease == nil || lease.authority == nil || !recoveryDBContext(ctx) || apply == nil {
		return ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, privateMediaErasureBudget)
	defer cancel()
	tx, err := lease.authority.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return ErrDependency
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer stop()
		if err := tx.Rollback(cleanup); err != nil && result == nil {
			result = ErrDependency
		}
	}()
	if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout='5s'; SET LOCAL idle_in_transaction_session_timeout='30s'`); err != nil {
		return ErrDependency
	}
	var allowed bool
	if err := tx.QueryRow(ctx, recoveryStartupACL, signatureRestoreRecoveryRole).Scan(&allowed); err != nil || !allowed {
		return ErrDependency
	}
	attempt, err := lease.readAttempt(ctx, tx)
	if err != nil {
		return err
	}
	held, stop := context.WithDeadline(context.WithValue(ctx, recoveryDBCallbackKey{}, true), time.Now().Add(attempt.leaseRemaining-2*time.Second))
	defer stop()
	if held.Err() != nil {
		return ErrVersionPurgeBlocked
	}
	if err := apply(held, tx, attempt); err != nil {
		return err
	}
	if held.Err() != nil {
		return ErrDependency
	}
	return nil
}

// PendingRequest derives canonical data from an exact current lease. This
// lookup does not hold locks for a later external operation.
func (lease *SignatureRestoreRecoveryLease) PendingRequest(ctx context.Context) (mediaerasurejournal.PendingRecoveryRequest, error) {
	var request mediaerasurejournal.PendingRecoveryRequest
	err := lease.withAttempt(ctx, func(_ context.Context, _ pgx.Tx, attempt signatureRestoreRecoveryDBAttempt) error {
		request = attempt.pendingRequest
		return nil
	})
	if err != nil {
		return mediaerasurejournal.PendingRecoveryRequest{}, err
	}
	return request, nil
}

// WithPendingRecoveryDatabaseAuthorization holds the owner transaction through
// the journal CAS callback. The journal caller supplies independent quiescence
// and pin checks around this DB-only phase. The checker can be called before
// each durable journal write and expires when the callback returns.
func (lease *SignatureRestoreRecoveryLease) WithPendingRecoveryDatabaseAuthorization(ctx context.Context,
	request mediaerasurejournal.PendingRecoveryRequest, inventory string, apply func(context.Context, func(context.Context) error) error) error {
	if lease == nil || lease.authority == nil || apply == nil || inventory != lease.authority.inventory {
		return ErrInvalidRequest
	}
	return lease.withAttempt(ctx, func(held context.Context, tx pgx.Tx, attempt signatureRestoreRecoveryDBAttempt) error {
		if request != attempt.pendingRequest {
			return ErrVersionPurgeBlocked
		}
		check, revoke := lease.attemptChecker(held, tx, attempt)
		defer revoke()
		return apply(held, check)
	})
}

func (lease *SignatureRestoreRecoveryLease) attemptChecker(held context.Context, tx pgx.Tx,
	attempt signatureRestoreRecoveryDBAttempt) (check func(context.Context) error, revoke func()) {
	var mu sync.Mutex
	active := true
	check = func(ctx context.Context) error {
		mu.Lock()
		defer mu.Unlock()
		if !active || ctx == nil || ctx.Err() != nil || held.Err() != nil {
			return ErrVersionPurgeBlocked
		}
		current, err := lease.readAttempt(held, tx)
		if err != nil {
			return err
		}
		if current.attemptSHA != attempt.attemptSHA || current.receipt.SHA256 != attempt.receipt.SHA256 || ctx.Err() != nil || held.Err() != nil {
			return ErrVersionPurgeBlocked
		}
		return nil
	}
	revoke = func() {
		mu.Lock()
		defer mu.Unlock()
		active = false
	}
	return check, revoke
}

// ReadSignatureRestoreRecoveryProtectedPending uses read-only journal and
// signed-checkpoint state. It must not reacquire DB authorization.
type ReadSignatureRestoreRecoveryProtectedPending func(context.Context, mediaerasurejournal.PendingRecoveryRequest,
	mediaerasurejournal.CheckpointRef) (mediaerasurejournal.PendingReceipt, mediaerasurejournal.PendingReceipt, error)

type SignatureRestoreRecoveryDatabaseAuthorization struct {
	Pin                    mediaerasurejournal.RestorePin
	OriginalPending        mediaerasurejournal.PendingReceipt
	Pending                mediaerasurejournal.PendingReceipt
	Cutoff                 time.Time
	AttemptSHA256          string
	LeaseUntil             time.Time
	CheckDatabaseAuthority func(context.Context) error
}

// WithProviderRecoveryDatabaseAuthorization rechecks the same immutable claim
// in a separate transaction after PENDING protection. The provider caller
// combines CheckDatabaseAuthority with independent writer-fence checks before
// dispatch. The returned checker is valid only during this callback.
func (lease *SignatureRestoreRecoveryLease) WithProviderRecoveryDatabaseAuthorization(ctx context.Context,
	request SignatureOriginalRecoveryRequest, expected mediaerasurejournal.CheckpointRef, resolve ReadSignatureRestoreRecoveryProtectedPending,
	apply func(context.Context, SignatureRestoreRecoveryDatabaseAuthorization) error) error {
	if lease == nil || lease.authority == nil || resolve == nil || apply == nil ||
		request.RestoreID != lease.authority.pin.RestoreID || !boundSignatureDigest(request.OriginalPendingSHA256) ||
		!boundSignatureDigest(request.PendingSHA256) || request.OriginalPendingSHA256 == request.PendingSHA256 ||
		expected.Generation != lease.authority.pin.Checkpoint.Generation+1 || !boundSignatureDigest(expected.SHA256) ||
		expected.SHA256 == lease.authority.pin.Checkpoint.SHA256 {
		return ErrInvalidRequest
	}
	return lease.withAttempt(ctx, func(held context.Context, tx pgx.Tx, attempt signatureRestoreRecoveryDBAttempt) error {
		candidate := attempt.pendingRequest
		if request.OriginalPendingSHA256 != candidate.PriorPendingSHA256 || request.PendingSHA256 != attempt.receipt.SHA256 {
			return ErrVersionPurgeBlocked
		}
		prior, current, err := resolve(held, candidate, expected)
		if err != nil {
			return err
		}
		priorAnchor, err := mediaerasurejournal.AnchorDigest(prior.Pending.Anchor)
		currentAnchor, currentErr := mediaerasurejournal.AnchorDigest(current.Pending.Anchor)
		if err != nil || currentErr != nil || !prior.Valid() || !current.Valid() ||
			prior.SHA256 != candidate.PriorPendingSHA256 || current.SHA256 != attempt.receipt.SHA256 ||
			prior.Pending.Lookup() != candidate.PriorLookup || prior.Pending.PolicyRevision != attempt.priorRevision ||
			!candidate.Candidate.AuthorizedAt.After(prior.Pending.AuthorizedAt) || candidate.Candidate.CutoffAt.After(prior.Pending.CutoffAt) ||
			priorAnchor != currentAnchor || held.Err() != nil {
			return ErrVersionPurgeBlocked
		}
		check, revoke := lease.attemptChecker(held, tx, attempt)
		defer revoke()
		if err := check(held); err != nil {
			return err
		}
		return apply(held, SignatureRestoreRecoveryDatabaseAuthorization{Pin: candidate.Pin, OriginalPending: prior,
			Pending: current, Cutoff: attempt.cutoff, AttemptSHA256: attempt.attemptSHA, LeaseUntil: attempt.until.UTC(),
			CheckDatabaseAuthority: check})
	})
}
