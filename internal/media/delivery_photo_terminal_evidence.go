package media

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// TerminalPhotoEvidenceRequest identifies the exact owner scope and a fixed
// retention cutoff under the current account-erasure policy.
type TerminalPhotoEvidenceRequest struct {
	TenantID         uuid.UUID `json:"tenant_id"`
	NamespaceID      uuid.UUID `json:"namespace_id"`
	AssetID          uuid.UUID `json:"asset_id"`
	PolicyEvidenceID uuid.UUID `json:"policy_evidence_id"`
	DescriptorSHA256 string    `json:"descriptor_sha256"`
	CatalogSHA256    string    `json:"catalog_sha256"`
	PolicyRevision   int64     `json:"policy_revision"`
	CutoffAt         time.Time `json:"cutoff_at"`
	DrainSeconds     int       `json:"drain_seconds"`
}

func (r TerminalPhotoEvidenceRequest) valid() bool {
	return r.TenantID != uuid.Nil && r.NamespaceID != uuid.Nil && r.AssetID != uuid.Nil && r.PolicyEvidenceID != uuid.Nil &&
		validSignaturePurgeDigest(r.DescriptorSHA256) && validSignaturePurgeDigest(r.CatalogSHA256) && r.PolicyRevision > 0 &&
		!r.CutoffAt.IsZero() && r.CutoffAt == r.CutoffAt.UTC() && r.DrainSeconds >= 1 && r.DrainSeconds <= 86400
}

// TerminalPhotoEvidence is restricted review material. It preserves the
// recorded generation and does not infer provider versions from a grant.
type TerminalPhotoEvidence struct {
	OwnerID           string     `json:"owner_id"`
	TaskID            string     `json:"task_id"`
	State             State      `json:"state"`
	Revision          int64      `json:"revision"`
	GrantSHA256       string     `json:"grant_sha256"`
	GrantContentType  string     `json:"grant_content_type"`
	GrantSizeBytes    int64      `json:"grant_size_bytes"`
	GrantCreatedAt    time.Time  `json:"grant_created_at"`
	GrantExpiresAt    time.Time  `json:"grant_expires_at"`
	ClosedAt          time.Time  `json:"closed_at"`
	QueuedAt          *time.Time `json:"queued_at,omitempty"`
	OriginalVersionID string     `json:"recorded_original_version_id,omitempty"`
	TerminalReason    string     `json:"terminal_reason,omitempty"`
}

// ObjectKeys derives both exact paths from the historical grant. An unsealed
// processed object can exist after a processor wrote it and lost its reply.
func (e TerminalPhotoEvidence) ObjectKeys(r TerminalPhotoEvidenceRequest) (string, string, error) {
	if !r.valid() || !canonicalSignatureUUID(e.OwnerID) || !canonicalSignatureUUID(e.TaskID) ||
		!validSignaturePurgeDigest(e.GrantSHA256) || (e.State != StateExpired && e.State != StateRejected) ||
		e.ClosedAt.IsZero() || e.GrantCreatedAt.IsZero() || !e.GrantExpiresAt.After(e.GrantCreatedAt) ||
		e.ClosedAt.Before(e.GrantCreatedAt) || e.GrantExpiresAt.After(r.CutoffAt) || e.ClosedAt.After(r.CutoffAt) ||
		(e.OriginalVersionID == "" && (e.Revision != 2 || e.QueuedAt != nil)) ||
		(e.OriginalVersionID != "" && (e.Revision != 3 || e.QueuedAt == nil || !validSignatureOriginalVersionID(e.OriginalVersionID))) {
		return "", "", ErrInvalidRequest
	}
	root := objectKey(r.TenantID.String(), e.OwnerID, r.AssetID.String())
	return root, root + "/" + PrivateProcessingVersion + "/" + e.GrantSHA256, nil
}

// LockTerminalPhotoEvidence holds the exact owner provenance and current
// retention decision in the supplied transaction. It establishes an
// unsealed storage scope for inspection, not a cross-owner no-reference proof.
func LockTerminalPhotoEvidence(ctx context.Context, tx pgx.Tx, r TerminalPhotoEvidenceRequest) (TerminalPhotoEvidence, error) {
	return lockTerminalPhotoEvidence(ctx, tx, r, false)
}

func lockTerminalPhotoEvidence(ctx context.Context, tx pgx.Tx, r TerminalPhotoEvidenceRequest, reconcile bool) (TerminalPhotoEvidence, error) {
	if ctx == nil || tx == nil || !r.valid() {
		return TerminalPhotoEvidence{}, ErrInvalidRequest
	}
	if err := lockTerminalPhotoScope(ctx, tx, r, reconcile); err != nil {
		return TerminalPhotoEvidence{}, err
	}
	return readClosedTerminalPhotoEvidence(ctx, tx, r, false)
}

// Requires the terminal scope lock. replayed is set only after verifying an
// exact immutable replay receipt in the current owner transaction.
func readClosedTerminalPhotoEvidence(ctx context.Context, tx pgx.Tx, r TerminalPhotoEvidenceRequest, replayed bool) (TerminalPhotoEvidence, error) {
	var e TerminalPhotoEvidence
	err := tx.QueryRow(ctx, `SELECT b.rider_id::text,b.task_id::text,b.terminal_state,a.version,
		b.grant_checksum_sha256,b.grant_content_type,b.grant_size_bytes,b.grant_created_at,b.grant_expires_at,b.closed_at,
		b.queued_at,coalesce(b.original_version_id,''),coalesce(b.terminal_reason,'')
		FROM media.delivery_photo_uploads b
		JOIN media.assets a ON a.id=b.asset_id AND a.tenant_id=b.tenant_id AND a.country=b.country
			AND a.owner_id=b.rider_id::text AND a.resource_id=b.task_id::text
		JOIN media.upload_sessions u ON u.id=b.asset_id AND u.asset_id=b.asset_id
		LEFT JOIN media.processing_jobs j ON j.asset_id=b.asset_id
		WHERE b.asset_id=$1 AND b.tenant_id=$2 AND b.country='IN' AND b.namespace_id=$3
			AND b.closed_at IS NOT NULL AND b.sealed_at IS NULL AND b.derived_version_id IS NULL
			AND a.purpose='DELIVERY_PHOTO' AND a.classification='CONFIDENTIAL' AND a.lifecycle_state=b.terminal_state
			AND a.status=CASE b.terminal_state WHEN 'REJECTED' THEN 'QUARANTINED' ELSE 'DELETED' END
			AND a.rejected_code IS NOT DISTINCT FROM b.terminal_reason
			AND a.ready_at IS NULL AND a.processed_at IS NULL AND a.private_processing_version IS NULL
			AND a.visual_processing_version IS NULL AND a.object_key=b.original_key
			AND (a.checksum_sha256,a.content_type,a.size_bytes,a.created_at,a.upload_expires_at,a.updated_at)
				=(b.grant_checksum_sha256,b.grant_content_type,b.grant_size_bytes,b.grant_created_at,b.grant_expires_at,b.closed_at)
			AND (u.created_at,u.expires_at,u.completed_at)=(b.grant_created_at,b.grant_expires_at,b.closed_at)
			AND NOT EXISTS (SELECT 1 FROM media.upload_sessions other WHERE other.asset_id=b.asset_id AND other.id<>u.id)
			AND ((b.original_version_id IS NULL AND a.version=2 AND a.processing_source_sha256 IS NULL AND j.asset_id IS NULL)
				OR (b.original_version_id IS NOT NULL AND a.version=3 AND a.processing_source_sha256=b.grant_checksum_sha256
					AND (j.tenant_id,j.country,j.owner_id,j.completed_at)=(b.tenant_id,b.country,b.rider_id::text,b.closed_at)
					AND (j.attempts>0 OR $4 AND j.created_at=b.queued_at) AND j.lease_token IS NULL AND j.lease_until IS NULL))
			AND NOT EXISTS (SELECT 1 FROM media.unused_delivery_photo_tombstones t WHERE t.asset_id=b.asset_id)
			AND NOT EXISTS (SELECT 1 FROM media.bound_delivery_photo_restore_items i WHERE i.asset_id=b.asset_id)
		FOR UPDATE OF a NOWAIT`, r.AssetID, r.TenantID, r.NamespaceID, replayed).
		Scan(&e.OwnerID, &e.TaskID, &e.State, &e.Revision, &e.GrantSHA256, &e.GrantContentType, &e.GrantSizeBytes,
			&e.GrantCreatedAt, &e.GrantExpiresAt, &e.ClosedAt, &e.QueuedAt, &e.OriginalVersionID, &e.TerminalReason)
	if err != nil {
		return TerminalPhotoEvidence{}, ErrVersionPurgeBlocked
	}
	e.GrantCreatedAt, e.GrantExpiresAt, e.ClosedAt = e.GrantCreatedAt.UTC(), e.GrantExpiresAt.UTC(), e.ClosedAt.UTC()
	if e.QueuedAt != nil {
		at := e.QueuedAt.UTC()
		e.QueuedAt = &at
	}
	if err := checkTerminalPhotoRetention(ctx, tx, r, e); err != nil {
		return TerminalPhotoEvidence{}, err
	}
	return e, nil
}

func lockTerminalPhotoScope(ctx context.Context, tx pgx.Tx, r TerminalPhotoEvidenceRequest, reconcile bool) error {
	var locked bool
	err := tx.QueryRow(ctx, `SELECT current_user='planext4u_media_owner'
		AND current_setting('transaction_isolation')='read committed'
		AND CASE WHEN $5::boolean THEN media.bound_delivery_photo_restore_guards_ready()
			AND pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
			AND pg_try_advisory_xact_lock(hashtextextended('media-delivery-photo-scope:'||$1::uuid::text||':IN',0))
		ELSE media.bound_delivery_photo_restore_scope_available($1,'IN') END
		AND pg_try_advisory_xact_lock_shared(hashtextextended('media-delivery-photo-storage-schema',0))
		AND media.delivery_photo_storage_namespace_ready($1,'IN',$2,$3)
		AND pg_try_advisory_xact_lock_shared(hashtextextended('erasure-registry:'||$1::uuid::text,0))
		AND pg_try_advisory_xact_lock_shared(hashtextextended('commercialgeo:'||$1::uuid::text,0))
		AND pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-signature:'||$4::uuid::text,0))`,
		r.TenantID, r.NamespaceID, r.DescriptorSHA256, r.AssetID, reconcile).Scan(&locked)
	if err != nil || !locked {
		return ErrDependency
	}
	return nil
}

func checkTerminalPhotoRetention(ctx context.Context, tx pgx.Tx, r TerminalPhotoEvidenceRequest, e TerminalPhotoEvidence) error {
	if _, _, err := e.ObjectKeys(r); err != nil {
		return ErrVersionPurgeBlocked
	}
	return checkPhotoErasureRetention(ctx, tx, r, e.OwnerID, terminalPhotoRetainedAt(e.GrantExpiresAt, e.ClosedAt))
}

func checkPhotoErasureRetention(ctx context.Context, tx pgx.Tx, r TerminalPhotoEvidenceRequest, owner string, retainedAt time.Time) error {
	var eligible bool
	err := tx.QueryRow(ctx, `SELECT COALESCE(
		identity.scoped_account_erasure_subject_effective($1,$2)
		AND $7::timestamptz<=clock_timestamp()-make_interval(days=>configuration.scoped_account_erasure_retention_days($1,'IN',$2,$3,$4,$5,'media.private_assets'))
		AND $6::timestamptz<=$7::timestamptz
		AND $6::timestamptz+make_interval(secs=>$8)<=clock_timestamp(),false)`,
		r.TenantID, owner, r.PolicyRevision, r.PolicyEvidenceID, r.CatalogSHA256, retainedAt, r.CutoffAt, r.DrainSeconds).Scan(&eligible)
	if err != nil || !eligible {
		return ErrVersionPurgeBlocked
	}
	return nil
}

// TerminalPhotoEvidenceDocument is the provenance committed by the
// independent writer fence for both inspection and terminal erasure.
type TerminalPhotoEvidenceDocument struct {
	Request        TerminalPhotoEvidenceRequest `json:"request"`
	Grant          TerminalPhotoEvidence        `json:"grant"`
	ReferenceProof string                       `json:"reference_proof,omitempty"`
}

// TerminalPhotoReferenceProofVersion identifies the owner checks bound into
// the independently signed provider inventory scope.
const TerminalPhotoReferenceProofVersion = "DELIVERY_PHOTO_REFERENCES_V1"

// LockUnreferencedTerminalPhotoEvidence proves that the fenced Fulfillment,
// Ordering, Commerce, and Booking records contain no reference to the closed
// grant. Retain this transaction while the proof is used. The proof alone
// confers no provider mutation authority.
func LockUnreferencedTerminalPhotoEvidence(ctx context.Context, tx pgx.Tx, r TerminalPhotoEvidenceRequest) (TerminalPhotoEvidence, error) {
	return lockUnreferencedTerminalPhotoEvidence(ctx, tx, r, false)
}

func lockUnreferencedTerminalPhotoEvidence(ctx context.Context, tx pgx.Tx, r TerminalPhotoEvidenceRequest, reconcile bool) (TerminalPhotoEvidence, error) {
	evidence, err := lockTerminalPhotoEvidence(ctx, tx, r, reconcile)
	if err != nil {
		return TerminalPhotoEvidence{}, err
	}
	if err := checkTerminalPhotoReferences(ctx, tx, evidence.TaskID, r.AssetID); err != nil {
		return TerminalPhotoEvidence{}, err
	}
	return evidence, nil
}

func checkTerminalPhotoReferences(ctx context.Context, tx pgx.Tx, task string, asset uuid.UUID) error {
	var unreferenced bool
	err := tx.QueryRow(ctx, `SELECT COALESCE(
		media.unused_delivery_photo_tombstone_ready()
		AND fulfillment.terminal_delivery_photo_unreferenced($1::uuid,$2::uuid)
		AND ordering.terminal_delivery_photo_unreferenced($2::uuid)
		AND commerce.terminal_delivery_photo_unreferenced($2::uuid)
		AND booking.terminal_delivery_photo_unreferenced($2::uuid),false)`, task, asset).Scan(&unreferenced)
	if err != nil {
		return ErrDependency
	}
	if !unreferenced {
		return ErrVersionPurgeBlocked
	}
	return nil
}

func terminalPhotoRetainedAt(first, second time.Time) time.Time {
	if first.After(second) {
		return first
	}
	return second
}
