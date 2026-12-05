package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

type BoundPhotoErasureJournal interface {
	mediaerasurejournal.Journal
	JournalID() string
	CheckMount(context.Context) error
}

// BoundPhotoErasureCheckpoint confirms receipt inclusion in independently
// retained current history. An exact lookup on the journal mount is insufficient.
type BoundPhotoErasureCheckpoint interface {
	ProtectReceipt(ctx context.Context, journalID, journalDescriptor string, lookup mediaerasurejournal.Lookup, pendingSHA256, verifiedSHA256 string) error
}

type BoundPhotoVersionPurger interface {
	PurgePhotoBundle(context.Context, Asset, mediaerasurejournal.Lookup, string, time.Time) (string, error)
}

type BoundPhotoErasureWorker struct {
	pool              *pgxpool.Pool
	journal           BoundPhotoErasureJournal
	checkpoint        BoundPhotoErasureCheckpoint
	purger            BoundPhotoVersionPurger
	binding           DeliveryPhotoStorageBinding
	fingerprint       string
	journalID         uuid.UUID
	journalDescriptor string
	drainSeconds      int32
}

func NewBoundPhotoErasureWorker(pool *pgxpool.Pool, binding DeliveryPhotoStorageBinding, journalID uuid.UUID, journalDescriptor string,
	journal BoundPhotoErasureJournal, checkpoint BoundPhotoErasureCheckpoint, purger BoundPhotoVersionPurger,
	uploadDrain time.Duration) (*BoundPhotoErasureWorker, error) {
	fingerprint, err := binding.Fingerprint()
	if err != nil || pool == nil || journal == nil || checkpoint == nil || purger == nil || journalID == uuid.Nil ||
		journal.JournalID() != journalID.String() || journalID == binding.GenerationID || !boundSignatureDigest(journalDescriptor) || uploadDrain < time.Second ||
		uploadDrain > 24*time.Hour || uploadDrain%time.Second != 0 {
		return nil, ErrInvalidRequest
	}
	return &BoundPhotoErasureWorker{pool: pool, journal: journal, checkpoint: checkpoint, purger: purger, binding: binding,
		fingerprint: fingerprint, journalID: journalID, journalDescriptor: journalDescriptor, drainSeconds: int32(uploadDrain / time.Second)}, nil
}

func (worker *BoundPhotoErasureWorker) Ready(ctx context.Context) error {
	if ctx == nil || worker.journal.CheckMount(ctx) != nil {
		return ErrDependency
	}
	var ready bool
	err := worker.pool.QueryRow(ctx, `SELECT current_user='planext4u_media_bound_photo_erasure_runtime'
		AND media.bound_delivery_photo_erasure_ready($1,$2,$3,$4,$5,$6)`, worker.binding.TenantID, worker.binding.Country,
		worker.binding.GenerationID, worker.fingerprint, worker.journalID, worker.journalDescriptor).Scan(&ready)
	if err != nil || !ready {
		return ErrDependency
	}
	return nil
}

type boundPhotoAttempt struct {
	asset                             Asset
	namespaceID, journalID            uuid.UUID
	fingerprint, journalDescriptor    string
	providerVersion                   string
	derivedVersion, originalChangeID  string
	orderID, customerID, usedPhotoID  string
	lastRetainedAt, cutoff            time.Time
	authorizedAt, sealedAt            time.Time
	requestID, changeID               string
	policyRevision                    int64
	evidenceID, catalog               string
	reservationRecord, reservationSHA string
	attemptRecord, attemptSHA         string
}

// RunOnce holds current owner policy and asset locks through the bounded
// provider call. The independent PENDING record is protected before any provider
// mutation, and VERIFIED is protected before committing owner completion.
func (worker *BoundPhotoErasureWorker) RunOnce(ctx context.Context) (bool, error) {
	if ctx == nil {
		return false, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, privateMediaErasureBudget)
	defer cancel()
	if err := worker.Ready(ctx); err != nil {
		return false, err
	}
	token := uuid.New()
	var assetID *string
	err := worker.pool.QueryRow(ctx, `SELECT media.claim_bound_delivery_photo_erasure($1,$2,$3,$4,$5,$6)::text`,
		worker.binding.TenantID, worker.binding.Country, worker.binding.GenerationID, worker.fingerprint, token, worker.drainSeconds).Scan(&assetID)
	if err != nil || assetID == nil {
		if err != nil {
			return false, ErrDependency
		}
		return false, nil
	}
	tx, err := worker.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return true, ErrDependency
	}
	defer func() {
		rollback, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer stop()
		_ = tx.Rollback(rollback)
	}()
	attempt, err := worker.authorize(ctx, tx, *assetID, token)
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, ErrInvalidRequest) {
		return true, worker.finish(ctx, tx, *assetID, token, "BLOCKED", nil, nil, nil, nil)
	}
	if err != nil {
		return true, ErrDependency
	}
	return true, worker.process(ctx, tx, token, attempt)
}

func (worker *BoundPhotoErasureWorker) authorize(ctx context.Context, tx pgx.Tx, id string, token uuid.UUID) (boundPhotoAttempt, error) {
	var a boundPhotoAttempt
	err := tx.QueryRow(ctx, `SELECT asset_id::text,tenant_id::text,country,owner_id,task_id::text,order_id::text,customer_id::text,used_photo_id::text,
        asset_version,content_type,size_bytes,namespace_id,descriptor_sha256,journal_namespace_id,journal_descriptor_sha256,derived_key,
        original_version_id,original_sha256,derived_version_id,derived_sha256,grant_created_at,grant_expires_at,sealed_at,last_retained_at,
        cutoff,authorized_at,reservation_change_id,request_id,authority_change_id,policy_revision,evidence_id::text,catalog_fingerprint,
        reservation_record,reservation_sha256,attempt_record,attempt_sha256 FROM media.authorize_bound_delivery_photo_erasure_job($1,$2,$3)`, id, token, worker.drainSeconds).
		Scan(&a.asset.ID, &a.asset.TenantID, &a.asset.Country, &a.asset.OwnerID, &a.asset.ResourceID, &a.orderID, &a.customerID, &a.usedPhotoID,
			&a.asset.Version, &a.asset.ContentType, &a.asset.SizeBytes, &a.namespaceID, &a.fingerprint, &a.journalID, &a.journalDescriptor, &a.asset.ObjectKey,
			&a.providerVersion, &a.asset.ProcessingSourceSHA256, &a.derivedVersion, &a.asset.SHA256, &a.asset.CreatedAt, &a.asset.UploadExpiresAt,
			&a.sealedAt, &a.lastRetainedAt, &a.cutoff, &a.authorizedAt, &a.originalChangeID, &a.requestID, &a.changeID, &a.policyRevision,
			&a.evidenceID, &a.catalog, &a.reservationRecord, &a.reservationSHA, &a.attemptRecord, &a.attemptSHA)
	if err != nil {
		return a, err
	}
	a.asset.State, a.asset.Purpose, a.asset.ReadyAt = StateDeleted, PurposeDeliveryPhoto, &a.sealedAt
	a.asset.ProcessedAt, a.asset.PrivateProcessingVersion = &a.sealedAt, PrivateProcessingVersion
	if a.asset.ID != id || a.asset.TenantID != worker.binding.TenantID.String() || a.asset.Country != "IN" ||
		a.namespaceID != worker.binding.GenerationID || a.fingerprint != worker.fingerprint || a.journalID != worker.journalID ||
		a.journalDescriptor != worker.journalDescriptor || !photoPurgeAsset(a.asset) ||
		!validSignatureOriginalVersionID(a.providerVersion) || !validSignatureOriginalVersionID(a.derivedVersion) ||
		a.sealedAt.Before(a.asset.CreatedAt) || a.lastRetainedAt.Before(a.sealedAt) || a.lastRetainedAt.Before(a.asset.UploadExpiresAt) || a.lastRetainedAt.After(a.cutoff) ||
		a.cutoff.After(a.authorizedAt) || a.asset.UploadExpiresAt.Add(time.Duration(worker.drainSeconds)*time.Second).After(a.authorizedAt) ||
		!matchesBoundSignatureRecord(a.reservationRecord, a.reservationSHA) || !matchesBoundSignatureRecord(a.attemptRecord, a.attemptSHA) {
		return a, ErrInvalidRequest
	}
	if !validBoundPhotoPending(a.pending()) {
		return a, ErrInvalidRequest
	}
	return a, nil
}

func (a boundPhotoAttempt) pending() mediaerasurejournal.Pending {
	return mediaerasurejournal.Pending{Anchor: mediaerasurejournal.Anchor{
		Scope: mediaerasurejournal.Scope{TenantID: a.asset.TenantID, Country: a.asset.Country, SubjectID: a.asset.OwnerID,
			AssetID: a.asset.ID, NamespaceID: a.namespaceID.String()},
		Cohort: mediaerasurejournal.CohortUnusedDeliveryPhoto, ResourceID: a.asset.ResourceID, OriginalChangeID: a.originalChangeID,
		RetainedRevision: 3, TombstoneRevision: a.asset.Version, NamespaceSHA256: a.fingerprint,
		ProviderVersionID: a.providerVersion, ProviderSHA256: a.asset.ProcessingSourceSHA256, LastRetainedAt: a.lastRetainedAt, UploadExpiresAt: a.asset.UploadExpiresAt,
		PhotoBundle: mediaerasurejournal.PhotoBundleAnchor{OrderID: a.orderID, CustomerID: a.customerID, UsedPhotoID: a.usedPhotoID,
			ProcessingVersion: PrivateProcessingVersion, DerivedVersionID: a.derivedVersion, DerivedSHA256: a.asset.SHA256},
	}, ApprovalChangeID: a.changeID, PolicyRevision: a.policyRevision, EvidenceID: a.evidenceID, CatalogSHA256: a.catalog,
		AuthorizedAt: a.authorizedAt, CutoffAt: a.cutoff}
}

func (worker *BoundPhotoErasureWorker) process(ctx context.Context, tx pgx.Tx, token uuid.UUID, attempt boundPhotoAttempt) error {
	pending := attempt.pending()
	lookup := pending.Lookup()
	status, err := worker.journal.Read(ctx, lookup)
	if errors.Is(err, mediaerasurejournal.ErrNotFound) {
		if _, err = worker.journal.AppendPending(ctx, pending); err == nil || errors.Is(err, mediaerasurejournal.ErrConflict) {
			status, err = worker.journal.Read(ctx, lookup)
		}
	}
	if err != nil {
		return worker.fail(ctx, tx, attempt.asset.ID, token, err)
	}
	if !status.Pending.Valid() || !sameBoundSignatureApproval(pending, status.Pending.Pending) || !boundSignatureDigest(status.Pending.SHA256) {
		return worker.fail(ctx, tx, attempt.asset.ID, token, mediaerasurejournal.ErrIntegrity)
	}
	var priorVerified string
	if status.Verified != nil {
		if !status.Verified.Valid() || status.Verified.Verified.Lookup != lookup || status.Verified.Verified.PendingSHA256 != status.Pending.SHA256 || !boundSignatureDigest(status.Verified.SHA256) {
			return worker.fail(ctx, tx, attempt.asset.ID, token, mediaerasurejournal.ErrIntegrity)
		}
		priorVerified = status.Verified.SHA256
	}
	if err := worker.checkpoint.ProtectReceipt(ctx, worker.journalID.String(), worker.journalDescriptor, lookup, status.Pending.SHA256, priorVerified); err != nil {
		return worker.fail(ctx, tx, attempt.asset.ID, token, err)
	}
	cutoff := attempt.cutoff
	if status.Pending.Pending.CutoffAt.Before(cutoff) {
		cutoff = status.Pending.Pending.CutoffAt
	}
	purge, cancel := context.WithTimeout(ctx, privateMediaPurgeBudget)
	proof, err := worker.purger.PurgePhotoBundle(purge, attempt.asset, lookup, status.Pending.SHA256, cutoff)
	if err == nil && purge.Err() != nil {
		err = ErrDependency
	}
	cancel()
	if err != nil {
		return worker.fail(ctx, tx, attempt.asset.ID, token, err)
	}
	if !boundSignatureDigest(proof) {
		return worker.fail(ctx, tx, attempt.asset.ID, token, mediaerasurejournal.ErrIntegrity)
	}
	if status.Verified == nil {
		var observed time.Time
		if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&observed); err != nil {
			return worker.fail(ctx, tx, attempt.asset.ID, token, err)
		}
		if _, err := worker.journal.AppendVerified(ctx, mediaerasurejournal.Verified{
			Lookup: lookup, PendingSHA256: status.Pending.SHA256, ObservedAt: observed, ProofSHA256: proof,
		}); err != nil && !errors.Is(err, mediaerasurejournal.ErrConflict) {
			return worker.fail(ctx, tx, attempt.asset.ID, token, err)
		}
	}
	verified, err := worker.journal.Read(ctx, lookup)
	if err != nil {
		return worker.fail(ctx, tx, attempt.asset.ID, token, err)
	}
	if verified.Verified == nil || !verified.Pending.Valid() || !verified.Verified.Valid() || verified.Pending.SHA256 != status.Pending.SHA256 || verified.Verified.Verified.PendingSHA256 != status.Pending.SHA256 ||
		verified.Verified.Verified.Lookup != lookup || verified.Verified.Verified.ProofSHA256 != proof || !boundSignatureDigest(verified.Verified.SHA256) ||
		(priorVerified != "" && verified.Verified.SHA256 != priorVerified) {
		return worker.fail(ctx, tx, attempt.asset.ID, token, mediaerasurejournal.ErrIntegrity)
	}
	if err := worker.checkpoint.ProtectReceipt(ctx, worker.journalID.String(), worker.journalDescriptor, lookup, verified.Pending.SHA256, verified.Verified.SHA256); err != nil {
		return worker.fail(ctx, tx, attempt.asset.ID, token, err)
	}
	return worker.finish(ctx, tx, attempt.asset.ID, token, "VERIFIED", attempt.changeID, attempt.attemptSHA, verified.Pending.SHA256, verified.Verified.SHA256)
}

func (worker *BoundPhotoErasureWorker) fail(ctx context.Context, tx pgx.Tx, id string, token uuid.UUID, reason error) error {
	if errors.Is(reason, ErrVersionPurgeBlocked) || errors.Is(reason, ErrInvalidRequest) || errors.Is(reason, mediaerasurejournal.ErrInvalid) ||
		errors.Is(reason, mediaerasurejournal.ErrIntegrity) || errors.Is(reason, mediaerasurejournal.ErrConflict) {
		return worker.finish(ctx, tx, id, token, "BLOCKED", nil, nil, nil, nil)
	}
	_ = worker.finish(ctx, tx, id, token, "RETRY", nil, nil, nil, nil)
	return ErrDependency
}

func (worker *BoundPhotoErasureWorker) finish(ctx context.Context, tx pgx.Tx, id string, token uuid.UUID, outcome string,
	approval, attemptDigest, pendingDigest, verifiedDigest any) error {
	var completed bool
	err := tx.QueryRow(ctx, `SELECT media.finish_bound_delivery_photo_erasure($1,$2,$3,$4,$5,$6,$7,$8)`,
		id, token, worker.drainSeconds, outcome, approval, attemptDigest, pendingDigest, verifiedDigest).Scan(&completed)
	if err != nil || !completed || tx.Commit(ctx) != nil {
		return ErrDependency
	}
	return nil
}

func validBoundPhotoPending(p mediaerasurejournal.Pending) bool {
	p.AuthorizedAt, p.CutoffAt = p.AuthorizedAt.UTC(), p.CutoffAt.UTC()
	p.Anchor.LastRetainedAt, p.Anchor.UploadExpiresAt = p.Anchor.LastRetainedAt.UTC(), p.Anchor.UploadExpiresAt.UTC()
	body, err := json.Marshal(p)
	if err != nil {
		return false
	}
	digest := sha256.Sum256(body)
	return (mediaerasurejournal.PendingReceipt{Pending: p, SHA256: hex.EncodeToString(digest[:])}).Valid()
}
