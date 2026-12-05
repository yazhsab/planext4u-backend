package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

type BoundSignatureErasureJournal interface {
	mediaerasurejournal.Journal
	JournalID() string
	CheckMount(context.Context) error
}

// BoundSignatureErasureCheckpoint confirms receipt inclusion in independently
// retained current history. An exact lookup on the journal mount is insufficient.
type BoundSignatureErasureCheckpoint interface {
	ProtectReceipt(ctx context.Context, journalID, journalDescriptor string, lookup mediaerasurejournal.Lookup, pendingSHA256, verifiedSHA256 string) error
}

type BoundSignatureVersionPurger interface {
	PurgeSignatureOriginal(context.Context, Asset, mediaerasurejournal.Lookup, string, time.Time) (string, error)
}

type BoundSignatureErasureWorker struct {
	pool              *pgxpool.Pool
	journal           BoundSignatureErasureJournal
	checkpoint        BoundSignatureErasureCheckpoint
	purger            BoundSignatureVersionPurger
	binding           SignatureOriginalBinding
	fingerprint       string
	journalID         uuid.UUID
	journalDescriptor string
	drainSeconds      int32
}

func NewBoundSignatureErasureWorker(pool *pgxpool.Pool, binding SignatureOriginalBinding, journalID uuid.UUID, journalDescriptor string,
	journal BoundSignatureErasureJournal, checkpoint BoundSignatureErasureCheckpoint, purger BoundSignatureVersionPurger,
	uploadDrain time.Duration) (*BoundSignatureErasureWorker, error) {
	fingerprint, err := binding.Fingerprint()
	if err != nil || pool == nil || journal == nil || checkpoint == nil || purger == nil || journalID == uuid.Nil ||
		journal.JournalID() != journalID.String() || !boundSignatureDigest(journalDescriptor) || uploadDrain < time.Second ||
		uploadDrain > 24*time.Hour || uploadDrain%time.Second != 0 {
		return nil, ErrInvalidRequest
	}
	return &BoundSignatureErasureWorker{pool: pool, journal: journal, checkpoint: checkpoint, purger: purger, binding: binding,
		fingerprint: fingerprint, journalID: journalID, journalDescriptor: journalDescriptor, drainSeconds: int32(uploadDrain / time.Second)}, nil
}

func (worker *BoundSignatureErasureWorker) Ready(ctx context.Context) error {
	if ctx == nil || worker.journal.CheckMount(ctx) != nil {
		return ErrDependency
	}
	var ready bool
	err := worker.pool.QueryRow(ctx, `SELECT current_user='planext4u_media_bound_erasure_runtime'
		AND media.bound_delivery_signature_erasure_ready($1,$2,$3,$4,$5,$6)`, worker.binding.TenantID, worker.binding.Country,
		worker.binding.GenerationID, worker.fingerprint, worker.journalID, worker.journalDescriptor).Scan(&ready)
	if err != nil || !ready {
		return ErrDependency
	}
	return nil
}

type boundSignatureAttempt struct {
	asset                             Asset
	namespaceID, journalID            uuid.UUID
	fingerprint, journalDescriptor    string
	providerVersion                   string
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
func (worker *BoundSignatureErasureWorker) RunOnce(ctx context.Context) (bool, error) {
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
	err := worker.pool.QueryRow(ctx, `SELECT media.claim_bound_delivery_signature_erasure($1,$2,$3,$4,$5,$6)::text`,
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

func (worker *BoundSignatureErasureWorker) authorize(ctx context.Context, tx pgx.Tx, id string, token uuid.UUID) (boundSignatureAttempt, error) {
	var a boundSignatureAttempt
	err := tx.QueryRow(ctx, `SELECT asset_id::text,tenant_id::text,country,owner_id,task_id::text,asset_version,content_type,size_bytes,
		namespace_id,descriptor_sha256,journal_namespace_id,journal_descriptor_sha256,original_key,provider_version_id,
		provider_checksum_sha256,grant_created_at,grant_expires_at,sealed_at,last_retained_at,cutoff,authorized_at,
		request_id,authority_change_id,policy_revision,evidence_id::text,catalog_fingerprint,reservation_record,reservation_sha256,
		attempt_record,attempt_sha256 FROM media.authorize_bound_delivery_signature_erasure_job($1,$2,$3)`, id, token, worker.drainSeconds).
		Scan(&a.asset.ID, &a.asset.TenantID, &a.asset.Country, &a.asset.OwnerID, &a.asset.ResourceID, &a.asset.Version,
			&a.asset.ContentType, &a.asset.SizeBytes, &a.namespaceID, &a.fingerprint, &a.journalID, &a.journalDescriptor,
			&a.asset.ObjectKey, &a.providerVersion, &a.asset.SHA256, &a.asset.CreatedAt, &a.asset.UploadExpiresAt,
			&a.sealedAt, &a.lastRetainedAt, &a.cutoff, &a.authorizedAt, &a.requestID, &a.changeID, &a.policyRevision,
			&a.evidenceID, &a.catalog, &a.reservationRecord, &a.reservationSHA, &a.attemptRecord, &a.attemptSHA)
	if err != nil {
		return a, err
	}
	a.asset.State, a.asset.Purpose, a.asset.ReadyAt = StateDeleted, PurposeDeliverySignature, &a.sealedAt
	if a.asset.ID != id || a.asset.TenantID != worker.binding.TenantID.String() || a.asset.Country != worker.binding.Country ||
		a.namespaceID != worker.binding.GenerationID || a.fingerprint != worker.fingerprint || a.journalID != worker.journalID ||
		a.journalDescriptor != worker.journalDescriptor || !validPersistentAsset(a.asset) || a.asset.Version != 4 ||
		!hasCanonicalSignatureScope(a.asset) || !validSignatureOriginalVersionID(a.providerVersion) ||
		a.sealedAt.Before(a.asset.CreatedAt) || a.lastRetainedAt.Before(a.sealedAt) || a.lastRetainedAt.After(a.cutoff) ||
		a.cutoff.After(a.authorizedAt) || a.asset.UploadExpiresAt.Add(time.Duration(worker.drainSeconds)*time.Second).After(a.authorizedAt) ||
		!matchesBoundSignatureRecord(a.reservationRecord, a.reservationSHA) || !matchesBoundSignatureRecord(a.attemptRecord, a.attemptSHA) {
		return a, ErrInvalidRequest
	}
	return a, nil
}

func (a boundSignatureAttempt) pending() mediaerasurejournal.Pending {
	return mediaerasurejournal.Pending{Anchor: mediaerasurejournal.Anchor{
		Scope: mediaerasurejournal.Scope{TenantID: a.asset.TenantID, Country: a.asset.Country, SubjectID: a.asset.OwnerID,
			AssetID: a.asset.ID, NamespaceID: a.namespaceID.String()},
		Cohort: mediaerasurejournal.CohortUnusedDeliverySignature, ResourceID: a.asset.ResourceID, OriginalChangeID: a.requestID,
		RetainedRevision: 3, TombstoneRevision: a.asset.Version, NamespaceSHA256: a.fingerprint,
		ProviderVersionID: a.providerVersion, ProviderSHA256: a.asset.SHA256, LastRetainedAt: a.lastRetainedAt, UploadExpiresAt: a.asset.UploadExpiresAt,
	}, ApprovalChangeID: a.changeID, PolicyRevision: a.policyRevision, EvidenceID: a.evidenceID, CatalogSHA256: a.catalog,
		AuthorizedAt: a.authorizedAt, CutoffAt: a.cutoff}
}

func (worker *BoundSignatureErasureWorker) process(ctx context.Context, tx pgx.Tx, token uuid.UUID, attempt boundSignatureAttempt) error {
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
	if !sameBoundSignatureApproval(pending, status.Pending.Pending) || !boundSignatureDigest(status.Pending.SHA256) {
		return worker.fail(ctx, tx, attempt.asset.ID, token, mediaerasurejournal.ErrIntegrity)
	}
	var priorVerified string
	if status.Verified != nil {
		if status.Verified.Verified.Lookup != lookup || status.Verified.Verified.PendingSHA256 != status.Pending.SHA256 || !boundSignatureDigest(status.Verified.SHA256) {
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
	proof, err := worker.purger.PurgeSignatureOriginal(purge, attempt.asset, lookup, status.Pending.SHA256, cutoff)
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
	if verified.Verified == nil || verified.Pending.SHA256 != status.Pending.SHA256 || verified.Verified.Verified.PendingSHA256 != status.Pending.SHA256 ||
		verified.Verified.Verified.Lookup != lookup || verified.Verified.Verified.ProofSHA256 != proof || !boundSignatureDigest(verified.Verified.SHA256) ||
		(priorVerified != "" && verified.Verified.SHA256 != priorVerified) {
		return worker.fail(ctx, tx, attempt.asset.ID, token, mediaerasurejournal.ErrIntegrity)
	}
	if err := worker.checkpoint.ProtectReceipt(ctx, worker.journalID.String(), worker.journalDescriptor, lookup, verified.Pending.SHA256, verified.Verified.SHA256); err != nil {
		return worker.fail(ctx, tx, attempt.asset.ID, token, err)
	}
	return worker.finish(ctx, tx, attempt.asset.ID, token, "VERIFIED", attempt.changeID, attempt.attemptSHA, verified.Pending.SHA256, verified.Verified.SHA256)
}

func sameBoundSignatureApproval(expected, stored mediaerasurejournal.Pending) bool {
	left, leftErr := mediaerasurejournal.AnchorDigest(expected.Anchor)
	right, rightErr := mediaerasurejournal.AnchorDigest(stored.Anchor)
	return leftErr == nil && rightErr == nil && left == right && expected.ApprovalChangeID == stored.ApprovalChangeID &&
		expected.PolicyRevision == stored.PolicyRevision && expected.EvidenceID == stored.EvidenceID && expected.CatalogSHA256 == stored.CatalogSHA256
}

func (worker *BoundSignatureErasureWorker) fail(ctx context.Context, tx pgx.Tx, id string, token uuid.UUID, reason error) error {
	if errors.Is(reason, ErrVersionPurgeBlocked) || errors.Is(reason, ErrInvalidRequest) || errors.Is(reason, mediaerasurejournal.ErrInvalid) ||
		errors.Is(reason, mediaerasurejournal.ErrIntegrity) || errors.Is(reason, mediaerasurejournal.ErrConflict) {
		return worker.finish(ctx, tx, id, token, "BLOCKED", nil, nil, nil, nil)
	}
	_ = worker.finish(ctx, tx, id, token, "RETRY", nil, nil, nil, nil)
	return ErrDependency
}

func (worker *BoundSignatureErasureWorker) finish(ctx context.Context, tx pgx.Tx, id string, token uuid.UUID, outcome string,
	approval, attemptDigest, pendingDigest, verifiedDigest any) error {
	var completed bool
	err := tx.QueryRow(ctx, `SELECT media.finish_bound_delivery_signature_erasure($1,$2,$3,$4,$5,$6,$7,$8)`,
		id, token, worker.drainSeconds, outcome, approval, attemptDigest, pendingDigest, verifiedDigest).Scan(&completed)
	if err != nil || !completed || tx.Commit(ctx) != nil {
		return ErrDependency
	}
	return nil
}

func matchesBoundSignatureRecord(record, digest string) bool {
	if len(record) == 0 || len(record) > 16<<10 {
		return false
	}
	hash := sha256.Sum256([]byte(record))
	return hex.EncodeToString(hash[:]) == digest
}

func boundSignatureDigest(value string) bool {
	var out [32]byte
	if len(value) != 64 {
		return false
	}
	n, err := hex.Decode(out[:], []byte(value))
	return err == nil && n == len(out) && out != [32]byte{} && hex.EncodeToString(out[:]) == value
}
