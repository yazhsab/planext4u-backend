package media

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// LegacyTerminalPhotoEvidence records the facts that survived in the owner
// database. It includes neither a bucket nor an inferred provider version.
type LegacyTerminalPhotoEvidence struct {
	Request                TerminalPhotoEvidenceRequest `json:"request"`
	OwnerID                string                       `json:"owner_id"`
	TaskID                 string                       `json:"task_id"`
	State                  State                        `json:"state"`
	Revision               int64                        `json:"revision"`
	GrantSHA256            string                       `json:"grant_sha256"`
	GrantContentType       string                       `json:"grant_content_type"`
	GrantSizeBytes         int64                        `json:"grant_size_bytes"`
	GrantCreatedAt         time.Time                    `json:"grant_created_at"`
	GrantExpiresAt         time.Time                    `json:"grant_expires_at"`
	UpdatedAt              time.Time                    `json:"updated_at"`
	UploadCompletedAt      *time.Time                   `json:"upload_completed_at,omitempty"`
	ProcessingSourceSHA256 string                       `json:"processing_source_sha256,omitempty"`
	TerminalReason         string                       `json:"terminal_reason,omitempty"`
	Job                    *LegacyTerminalPhotoJob      `json:"completed_job,omitempty"`
}

type LegacyTerminalPhotoJob struct {
	CreatedAt     time.Time  `json:"created_at"`
	CompletedAt   time.Time  `json:"completed_at"`
	Attempts      int        `json:"attempts"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
}

// WithoutJobSchedule projects the original evidence format so already
// archived approvals and receipts keep their original digest.
func (e LegacyTerminalPhotoEvidence) WithoutJobSchedule() LegacyTerminalPhotoEvidence {
	if e.Job != nil && e.Job.NextAttemptAt != nil {
		job := *e.Job
		job.NextAttemptAt = nil
		e.Job = &job
	}
	return e
}

func (e LegacyTerminalPhotoEvidence) MatchesArchive(archived LegacyTerminalPhotoEvidence) bool {
	if archived.Job != nil && archived.Job.NextAttemptAt == nil {
		e = e.WithoutJobSchedule()
	}
	return terminalPhotoJSONSHA256(e) == terminalPhotoJSONSHA256(archived)
}

func (j LegacyTerminalPhotoJob) hasReplaySchedule() bool {
	return j.NextAttemptAt != nil && !j.NextAttemptAt.IsZero() && j.Attempts > 0 &&
		!j.NextAttemptAt.Before(j.CreatedAt) && !j.NextAttemptAt.After(j.CompletedAt)
}

func (e LegacyTerminalPhotoEvidence) RetainedAt() time.Time {
	at := terminalPhotoRetainedAt(e.GrantExpiresAt, e.UpdatedAt)
	if e.UploadCompletedAt != nil {
		at = terminalPhotoRetainedAt(at, *e.UploadCompletedAt)
	}
	if e.Job != nil {
		at = terminalPhotoRetainedAt(at, e.Job.CompletedAt)
	}
	return at
}

func (e LegacyTerminalPhotoEvidence) ObjectKeys() (root, processed string, err error) {
	if !e.Request.valid() || !canonicalSignatureUUID(e.OwnerID) || !canonicalSignatureUUID(e.TaskID) ||
		e.Revision < 2 || (e.State != StateExpired && e.State != StateRejected && e.State != StateDeleted) ||
		e.GrantCreatedAt.IsZero() || !e.GrantExpiresAt.After(e.GrantCreatedAt) || e.UpdatedAt.Before(e.GrantCreatedAt) ||
		e.UploadCompletedAt != nil && (e.UploadCompletedAt.Before(e.GrantCreatedAt) || e.UploadCompletedAt.After(e.UpdatedAt)) ||
		e.TerminalReason != "" && safeReason(e.TerminalReason) != e.TerminalReason ||
		!validSignaturePurgeDigest(e.GrantSHA256) || !validMetadata(ObjectMetadata{
		ContentType: e.GrantContentType, SizeBytes: e.GrantSizeBytes, SHA256: e.GrantSHA256,
	}, PurposeDeliveryPhoto) ||
		(e.ProcessingSourceSHA256 != "" && e.ProcessingSourceSHA256 != e.GrantSHA256) {
		return "", "", ErrInvalidRequest
	}
	root = objectKey(e.Request.TenantID.String(), e.OwnerID, e.Request.AssetID.String())
	if e.ProcessingSourceSHA256 != "" {
		processed = root + "/" + PrivateProcessingVersion + "/" + e.ProcessingSourceSHA256
	}
	return root, processed, nil
}

// LockLegacyTerminalPhotoEvidence holds the exact never-bound grant, current
// retention authority, and no-reference proof for read-only provenance.
func LockLegacyTerminalPhotoEvidence(ctx context.Context, tx pgx.Tx, r TerminalPhotoEvidenceRequest) (LegacyTerminalPhotoEvidence, error) {
	if err := lockLegacyTerminalPhotoScope(ctx, tx, r); err != nil {
		return LegacyTerminalPhotoEvidence{}, err
	}
	return readLegacyTerminalPhotoEvidence(ctx, tx, r)
}

func lockLegacyTerminalPhotoScope(ctx context.Context, tx pgx.Tx, r TerminalPhotoEvidenceRequest) error {
	if ctx == nil || tx == nil || !r.valid() {
		return ErrInvalidRequest
	}
	var locked bool
	err := tx.QueryRow(ctx, `SELECT current_user='planext4u_media_owner'
		AND current_setting('transaction_isolation')='read committed'
		AND media.bound_delivery_photo_restore_guards_ready()
		AND EXISTS (SELECT FROM media.delivery_photo_storage_guards_installed WHERE installed)
		AND pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
		AND pg_try_advisory_xact_lock_shared(hashtextextended('media-delivery-photo-storage-schema',0))
		AND pg_try_advisory_xact_lock(hashtextextended('media-delivery-photo-scope:'||$1::uuid::text||':IN',0))
		AND pg_try_advisory_xact_lock_shared(hashtextextended('erasure-registry:'||$1::uuid::text,0))
		AND pg_try_advisory_xact_lock_shared(hashtextextended('commercialgeo:'||$1::uuid::text,0))
		AND pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-signature:'||$2::uuid::text,0))`,
		r.TenantID, r.AssetID).Scan(&locked)
	if err != nil || !locked {
		return ErrDependency
	}
	return nil
}

func readLegacyTerminalPhotoEvidence(ctx context.Context, tx pgx.Tx, r TerminalPhotoEvidenceRequest) (LegacyTerminalPhotoEvidence, error) {
	e := LegacyTerminalPhotoEvidence{Request: r}
	var key string
	err := tx.QueryRow(ctx, `SELECT a.owner_id,a.resource_id,a.lifecycle_state,a.version,a.checksum_sha256,
		a.content_type,a.size_bytes,a.created_at,a.upload_expires_at,a.updated_at,u.completed_at,
		COALESCE(a.processing_source_sha256,''),COALESCE(a.rejected_code,''),a.object_key
		FROM media.assets a JOIN media.upload_sessions u ON u.asset_id=a.id AND u.id=a.id
		WHERE a.id=$1 AND a.tenant_id=$2 AND a.country='IN' AND a.purpose='DELIVERY_PHOTO'
			AND a.classification='CONFIDENTIAL' AND a.version>=2
			AND (a.status,a.lifecycle_state) IN (('DELETED','EXPIRED'),('DELETED','DELETED'),('QUARANTINED','REJECTED'))
			AND a.ready_at IS NULL AND a.processed_at IS NULL AND a.private_processing_version IS NULL
			AND a.visual_processing_version IS NULL AND u.created_at=a.created_at AND u.expires_at=a.upload_expires_at
			AND NOT EXISTS (SELECT FROM media.upload_sessions extra WHERE extra.asset_id=a.id AND extra.id<>u.id)
			AND NOT EXISTS (SELECT FROM media.delivery_photo_storage_namespaces WHERE id=$3)
			AND NOT EXISTS (SELECT FROM media.delivery_photo_uploads WHERE asset_id=a.id)
			AND NOT EXISTS (SELECT FROM media.unused_delivery_photo_tombstones WHERE asset_id=a.id)
			AND NOT EXISTS (SELECT FROM media.bound_delivery_photo_restore_items WHERE asset_id=a.id)
			AND NOT EXISTS (SELECT FROM media.terminal_photo_restore_reconciliations WHERE asset_id=a.id)
		FOR UPDATE OF a,u NOWAIT`, r.AssetID, r.TenantID, r.NamespaceID).
		Scan(&e.OwnerID, &e.TaskID, &e.State, &e.Revision, &e.GrantSHA256, &e.GrantContentType, &e.GrantSizeBytes,
			&e.GrantCreatedAt, &e.GrantExpiresAt, &e.UpdatedAt, &e.UploadCompletedAt, &e.ProcessingSourceSHA256, &e.TerminalReason, &key)
	if err != nil {
		return LegacyTerminalPhotoEvidence{}, ErrVersionPurgeBlocked
	}
	root, _, err := e.ObjectKeys()
	if err != nil || root != key {
		return LegacyTerminalPhotoEvidence{}, ErrVersionPurgeBlocked
	}
	e.GrantCreatedAt, e.GrantExpiresAt, e.UpdatedAt = e.GrantCreatedAt.UTC(), e.GrantExpiresAt.UTC(), e.UpdatedAt.UTC()
	if e.UploadCompletedAt != nil {
		at := e.UploadCompletedAt.UTC()
		e.UploadCompletedAt = &at
	}
	if err := lockLegacyPhotoJob(ctx, tx, &e); err != nil {
		return LegacyTerminalPhotoEvidence{}, err
	}
	if err := checkPhotoErasureRetention(ctx, tx, r, e.OwnerID, e.RetainedAt()); err != nil {
		return LegacyTerminalPhotoEvidence{}, err
	}
	if err := checkTerminalPhotoReferences(ctx, tx, e.TaskID, r.AssetID); err != nil {
		return LegacyTerminalPhotoEvidence{}, err
	}
	return e, nil
}

func lockLegacyPhotoJob(ctx context.Context, tx pgx.Tx, e *LegacyTerminalPhotoEvidence) error {
	var job LegacyTerminalPhotoJob
	var matches bool
	var completed *time.Time
	var nextAttempt time.Time
	err := tx.QueryRow(ctx, `SELECT created_at,completed_at,attempts,next_attempt_at,
		tenant_id=$2 AND country='IN' AND owner_id=$3 AND lease_token IS NULL AND lease_until IS NULL
		FROM media.processing_jobs WHERE asset_id=$1 FOR UPDATE NOWAIT`, e.Request.AssetID, e.Request.TenantID, e.OwnerID).
		Scan(&job.CreatedAt, &completed, &job.Attempts, &nextAttempt, &matches)
	if errors.Is(err, pgx.ErrNoRows) && e.ProcessingSourceSHA256 == "" {
		return nil
	}
	if err != nil || !matches || completed == nil || completed.Before(job.CreatedAt) || job.CreatedAt.Before(e.GrantCreatedAt) {
		return ErrVersionPurgeBlocked
	}
	job.CreatedAt, job.CompletedAt = job.CreatedAt.UTC(), completed.UTC()
	nextAttempt = nextAttempt.UTC()
	job.NextAttemptAt = &nextAttempt
	e.Job = &job
	return nil
}
