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

const photoRestoreRecoveryRole = "planext4u_media_bound_photo_restore_recovery_runtime"

// PostgresPhotoRestoreRecovery is scoped to one independently pinned
// incident and one approved asset. External journal and provider writer
// fences are separate capabilities supplied by the operator.
type PostgresPhotoRestoreRecovery struct {
	pool              *pgxpool.Pool
	pin               mediaerasurejournal.RestorePin
	inventory, change string
	asset             uuid.UUID
	drainSeconds      int32
}

func NewPostgresPhotoRestoreRecovery(pool *pgxpool.Pool, pin mediaerasurejournal.RestorePin, inventory string,
	asset uuid.UUID, change string, drain time.Duration) (*PostgresPhotoRestoreRecovery, error) {
	if pool == nil || !pin.Valid() || pin.Scope.Country != "IN" || pin.Checkpoint.Generation >= math.MaxInt64-1 ||
		!boundSignatureDigest(inventory) || asset == uuid.Nil || !recoveryChangeID(change) || drain < time.Second || drain > 24*time.Hour || drain%time.Second != 0 {
		return nil, ErrInvalidRequest
	}
	return &PostgresPhotoRestoreRecovery{pool: pool, pin: pin, inventory: inventory, change: change, asset: asset,
		drainSeconds: int32(drain / time.Second)}, nil
}

func (authority *PostgresPhotoRestoreRecovery) incidentArgs() []any {
	pin := authority.pin
	return []any{pin.Scope.TenantID, pin.Scope.Country, pin.Scope.NamespaceID, pin.Scope.NamespaceSHA256,
		pin.JournalID, pin.JournalSHA256, pin.RestoreID, int64(pin.Checkpoint.Generation), pin.Checkpoint.SHA256, authority.inventory}
}

const photoRecoveryStartupACL = `WITH allowed(oid) AS (VALUES
	(to_regprocedure('media.bound_photo_restore_recovery_incident_configured(uuid,text,uuid,text,uuid,text,uuid,bigint,text,text)')::oid),
	(to_regprocedure('media.claim_bound_delivery_photo_restore_recovery(uuid,text,uuid,text,uuid,text,uuid,bigint,text,text,uuid,text,uuid,integer)')::oid),
	(to_regprocedure('media.authorize_bound_delivery_photo_restore_recovery(text,uuid,integer)')::oid))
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

// Ready checks the effective dedicated role and all Media privileges, then
// verifies exact dormant owner configuration for the pinned incident.
func (authority *PostgresPhotoRestoreRecovery) Ready(ctx context.Context) error {
	if authority == nil || !recoveryDBContext(ctx) {
		return ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var ready bool
	if err := authority.pool.QueryRow(ctx, photoRecoveryStartupACL, photoRestoreRecoveryRole).Scan(&ready); err != nil || !ready {
		return ErrDependency
	}
	err := authority.pool.QueryRow(ctx, `SELECT media.bound_photo_restore_recovery_incident_configured(
		$1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, authority.incidentArgs()...).Scan(&ready)
	if err != nil || !ready {
		return ErrDependency
	}
	return nil
}

// PhotoRestoreRecoveryLease is a committed claim. The caller supplies
// the same token after an uncertain acknowledgement or a new token after expiry.
type PhotoRestoreRecoveryLease struct {
	authority *PostgresPhotoRestoreRecovery
	token     uuid.UUID
}

func (authority *PostgresPhotoRestoreRecovery) Claim(ctx context.Context, token uuid.UUID) (*PhotoRestoreRecoveryLease, error) {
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
	err := authority.pool.QueryRow(ctx, `SELECT media.claim_bound_delivery_photo_restore_recovery(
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
	return &PhotoRestoreRecoveryLease{authority: authority, token: token}, nil
}

type photoRestoreRecoveryDBAttempt struct {
	asset            Asset
	originalMetadata ObjectMetadata
	pendingRequest   mediaerasurejournal.PhotoPendingRecoveryRequest
	receipt          mediaerasurejournal.PendingReceipt
	priorRevision    int64
	cutoff, until    time.Time
	leaseRemaining   time.Duration
	attemptSHA       string
}

func (lease *PhotoRestoreRecoveryLease) readAttempt(ctx context.Context, tx pgx.Tx) (photoRestoreRecoveryDBAttempt, error) {
	var result photoRestoreRecoveryDBAttempt
	var asset Asset
	var task, order, customer, used, namespace, descriptor, journal, journalDescriptor, restore, checkpoint, inventory string
	var originalKey, originalVersion, originalSHA, derivedVersion, derivedSHA, processing, originalType string
	var originalSize int64
	var original, priorChange, priorSHA, anchorSHA, approvalChange, evidence, catalog string
	var generation, revision int64
	var sealed, retained, pendingAt, pendingCutoff, authorizedAt time.Time
	var reservationRecord, reservationSHA, attemptRecord string
	authority := lease.authority
	started := time.Now()
	var dbNow time.Time
	err := tx.QueryRow(ctx, `SELECT asset_id::text,tenant_id::text,country,owner_id,task_id::text,order_id::text,customer_id::text,used_photo_id::text,
  asset_version,content_type,size_bytes,namespace_id::text,descriptor_sha256,journal_namespace_id::text,journal_descriptor_sha256,
  restore_id::text,source_generation,source_checkpoint_sha256,source_inventory_sha256,original_key,
  provider_version_id,provider_checksum_sha256,derived_version_id,derived_checksum_sha256,processing_version,original_content_type,original_size_bytes,
  grant_created_at,grant_expires_at,sealed_at,last_retained_at,original_change_id,prior_approval_change_id,prior_policy_revision,prior_pending_sha256,
  anchor_sha256,authority_change_id,policy_revision,evidence_id::text,catalog_fingerprint,pending_authorized_at,pending_cutoff,authorized_at,cutoff,lease_until,
  reservation_record,reservation_sha256,attempt_record,attempt_sha256,clock_timestamp()
  FROM media.authorize_bound_delivery_photo_restore_recovery($1,$2,$3)`, authority.change, lease.token, authority.drainSeconds).Scan(
		&asset.ID, &asset.TenantID, &asset.Country, &asset.OwnerID, &task, &order, &customer, &used, &asset.Version, &asset.ContentType, &asset.SizeBytes,
		&namespace, &descriptor, &journal, &journalDescriptor, &restore, &generation, &checkpoint, &inventory, &originalKey,
		&originalVersion, &originalSHA, &derivedVersion, &derivedSHA, &processing, &originalType, &originalSize,
		&asset.CreatedAt, &asset.UploadExpiresAt, &sealed, &retained, &original, &priorChange, &result.priorRevision, &priorSHA, &anchorSHA,
		&approvalChange, &revision, &evidence, &catalog, &pendingAt, &pendingCutoff, &authorizedAt, &result.cutoff, &result.until,
		&reservationRecord, &reservationSHA, &attemptRecord, &result.attemptSHA, &dbNow)
	if errors.Is(err, pgx.ErrNoRows) {
		return result, ErrVersionPurgeBlocked
	}
	if err != nil {
		return result, ErrDependency
	}
	pin := authority.pin
	asset.ResourceID, asset.Purpose, asset.State = task, PurposeDeliveryPhoto, StateDeleted
	asset.ReadyAt, asset.ProcessedAt = &sealed, &sealed
	asset.PrivateProcessingVersion, asset.ProcessingSourceSHA256, asset.SHA256 = processing, originalSHA, derivedSHA
	asset.ObjectKey = originalKey + "/" + PrivateProcessingVersion + "/" + originalSHA
	if asset.ID != authority.asset.String() || asset.TenantID != pin.Scope.TenantID || asset.Country != "IN" || asset.Country != pin.Scope.Country ||
		namespace != pin.Scope.NamespaceID || descriptor != pin.Scope.NamespaceSHA256 || journal != pin.JournalID || journalDescriptor != pin.JournalSHA256 ||
		restore != pin.RestoreID || generation != int64(pin.Checkpoint.Generation) || checkpoint != pin.Checkpoint.SHA256 || inventory != authority.inventory || approvalChange != authority.change ||
		!photoPurgeAsset(asset) || originalKey != objectKey(asset.TenantID, asset.OwnerID, asset.ID) ||
		!validSignatureOriginalVersionID(originalVersion) || !validSignatureOriginalVersionID(derivedVersion) || !boundSignatureDigest(originalSHA) ||
		(originalType != "image/png" && originalType != "image/jpeg") || originalSize < 1 || originalSize > 10<<20 ||
		!recoveryChangeID(original) || !recoveryChangeID(priorChange) || priorChange == approvalChange || result.priorRevision < 1 || revision <= result.priorRevision ||
		!canonicalSignatureUUID(evidence) || !boundSignatureDigest(catalog) || !boundSignatureDigest(priorSHA) ||
		sealed.Before(asset.CreatedAt) || !asset.UploadExpiresAt.After(asset.CreatedAt) || retained.Before(sealed) || retained.Before(asset.UploadExpiresAt) ||
		pendingAt.IsZero() || pendingCutoff.IsZero() || authorizedAt.IsZero() || result.cutoff.IsZero() ||
		asset.UploadExpiresAt.Add(time.Duration(authority.drainSeconds)*time.Second).After(pendingAt) || pendingCutoff.After(pendingAt) || pendingAt.After(authorizedAt) ||
		retained.After(result.cutoff) || result.cutoff.After(pendingCutoff) || result.until.Sub(authorizedAt) != 90*time.Second ||
		!matchesBoundSignatureRecord(reservationRecord, reservationSHA) || !matchesBoundSignatureRecord(attemptRecord, result.attemptSHA) {
		return result, ErrDependency
	}
	anchor := mediaerasurejournal.Anchor{Scope: mediaerasurejournal.Scope{TenantID: asset.TenantID, Country: asset.Country, SubjectID: asset.OwnerID, AssetID: asset.ID, NamespaceID: namespace},
		Cohort: mediaerasurejournal.CohortUnusedDeliveryPhoto, ResourceID: task, OriginalChangeID: original, RetainedRevision: 3, TombstoneRevision: 4, NamespaceSHA256: descriptor,
		ProviderVersionID: originalVersion, ProviderSHA256: originalSHA, LastRetainedAt: retained.UTC(), UploadExpiresAt: asset.UploadExpiresAt.UTC(),
		PhotoBundle: mediaerasurejournal.PhotoBundleAnchor{OrderID: order, CustomerID: customer, UsedPhotoID: used, DerivedVersionID: derivedVersion, DerivedSHA256: derivedSHA, ProcessingVersion: processing}}
	digest, err := mediaerasurejournal.AnchorDigest(anchor)
	if err != nil || digest != anchorSHA {
		return result, ErrDependency
	}
	candidate := mediaerasurejournal.Pending{Anchor: anchor, ApprovalChangeID: approvalChange, PolicyRevision: revision, EvidenceID: evidence, CatalogSHA256: catalog, AuthorizedAt: pendingAt.UTC(), CutoffAt: pendingCutoff.UTC()}
	raw, err := json.Marshal(candidate)
	if err != nil {
		return result, ErrDependency
	}
	sum := sha256.Sum256(raw)
	result.receipt = mediaerasurejournal.PendingReceipt{Pending: candidate, SHA256: hex.EncodeToString(sum[:])}
	if !result.receipt.Valid() {
		return result, ErrDependency
	}
	result.pendingRequest = mediaerasurejournal.PhotoPendingRecoveryRequest{Pin: pin, PriorLookup: mediaerasurejournal.Lookup{Scope: anchor.Scope, ApprovalChangeID: priorChange}, PriorPendingSHA256: priorSHA, ReservationSHA256: reservationSHA, Candidate: candidate}
	if !result.pendingRequest.Valid() {
		return result, ErrDependency
	}
	result.asset = asset
	result.originalMetadata = ObjectMetadata{ContentType: originalType, SizeBytes: originalSize, SHA256: originalSHA}
	result.cutoff = result.cutoff.UTC()
	result.leaseRemaining = result.until.Sub(dbNow) - time.Since(started)
	return result, nil
}

func (lease *PhotoRestoreRecoveryLease) withAttempt(ctx context.Context,
	apply func(context.Context, pgx.Tx, photoRestoreRecoveryDBAttempt) error) (result error) {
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
	if err := tx.QueryRow(ctx, photoRecoveryStartupACL, photoRestoreRecoveryRole).Scan(&allowed); err != nil || !allowed {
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
func (lease *PhotoRestoreRecoveryLease) PendingRequest(ctx context.Context) (mediaerasurejournal.PhotoPendingRecoveryRequest, error) {
	var request mediaerasurejournal.PhotoPendingRecoveryRequest
	err := lease.withAttempt(ctx, func(_ context.Context, _ pgx.Tx, attempt photoRestoreRecoveryDBAttempt) error {
		request = attempt.pendingRequest
		return nil
	})
	if err != nil {
		return mediaerasurejournal.PhotoPendingRecoveryRequest{}, err
	}
	return request, nil
}

// WithPhotoPendingRecoveryDatabaseAuthorization holds the owner transaction through
// the journal CAS callback. The journal caller supplies independent quiescence
// and pin checks around this DB-only phase. The checker can be called before
// each durable journal write and expires when the callback returns.
func (lease *PhotoRestoreRecoveryLease) WithPhotoPendingRecoveryDatabaseAuthorization(ctx context.Context,
	request mediaerasurejournal.PhotoPendingRecoveryRequest, inventory string, apply func(context.Context, func(context.Context) error) error) error {
	if lease == nil || lease.authority == nil || apply == nil || inventory != lease.authority.inventory {
		return ErrInvalidRequest
	}
	return lease.withAttempt(ctx, func(held context.Context, tx pgx.Tx, attempt photoRestoreRecoveryDBAttempt) error {
		if request != attempt.pendingRequest {
			return ErrVersionPurgeBlocked
		}
		check, revoke := lease.attemptChecker(held, tx, attempt)
		defer revoke()
		return apply(held, check)
	})
}

func (lease *PhotoRestoreRecoveryLease) attemptChecker(held context.Context, tx pgx.Tx,
	attempt photoRestoreRecoveryDBAttempt) (check func(context.Context) error, revoke func()) {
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

// ReadPhotoRestoreRecoveryProtectedPending uses read-only journal and
// signed-checkpoint state. It must not reacquire DB authorization.
type ReadPhotoRestoreRecoveryProtectedPending func(context.Context, mediaerasurejournal.PhotoPendingRecoveryRequest,
	mediaerasurejournal.CheckpointRef) (mediaerasurejournal.PendingReceipt, mediaerasurejournal.PendingReceipt, error)

type PhotoRestoreRecoveryDatabaseAuthorization struct {
	Asset                  Asset
	OriginalMetadata       ObjectMetadata
	Pin                    mediaerasurejournal.RestorePin
	OriginalPending        mediaerasurejournal.PendingReceipt
	Pending                mediaerasurejournal.PendingReceipt
	Cutoff                 time.Time
	AttemptSHA256          string
	LeaseUntil             time.Time
	CheckDatabaseAuthority func(context.Context) error
}

// WithPhotoProviderRecoveryDatabaseAuthorization rechecks the same immutable claim
// in a separate transaction after PENDING protection. The provider caller
// combines CheckDatabaseAuthority with independent writer-fence checks before
// dispatch. The returned checker is valid only during this callback.
func (lease *PhotoRestoreRecoveryLease) WithPhotoProviderRecoveryDatabaseAuthorization(ctx context.Context,
	request PhotoBundleRecoveryRequest, expected mediaerasurejournal.CheckpointRef, resolve ReadPhotoRestoreRecoveryProtectedPending,
	apply func(context.Context, PhotoRestoreRecoveryDatabaseAuthorization) error) error {
	if lease == nil || lease.authority == nil || resolve == nil || apply == nil ||
		request.RestoreID != lease.authority.pin.RestoreID || !boundSignatureDigest(request.OriginalPendingSHA256) ||
		!boundSignatureDigest(request.PendingSHA256) || request.OriginalPendingSHA256 == request.PendingSHA256 ||
		expected.Generation != lease.authority.pin.Checkpoint.Generation+1 || !boundSignatureDigest(expected.SHA256) ||
		expected.SHA256 == lease.authority.pin.Checkpoint.SHA256 {
		return ErrInvalidRequest
	}
	return lease.withAttempt(ctx, func(held context.Context, tx pgx.Tx, attempt photoRestoreRecoveryDBAttempt) error {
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
			prior.SHA256 != candidate.PriorPendingSHA256 || current.SHA256 != attempt.receipt.SHA256 || current.Pending != candidate.Candidate ||
			prior.Pending.Anchor.Cohort != mediaerasurejournal.CohortUnusedDeliveryPhoto || current.Pending.Anchor.Cohort != mediaerasurejournal.CohortUnusedDeliveryPhoto ||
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
		return apply(held, PhotoRestoreRecoveryDatabaseAuthorization{Asset: attempt.asset, OriginalMetadata: attempt.originalMetadata, Pin: candidate.Pin, OriginalPending: prior,
			Pending: current, Cutoff: attempt.cutoff, AttemptSHA256: attempt.attemptSHA, LeaseUntil: attempt.until.UTC(),
			CheckDatabaseAuthority: check})
	})
}
