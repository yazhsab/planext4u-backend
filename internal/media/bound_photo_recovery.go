//go:build linux || darwin

package media

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

// BoundPhotoRecoveryQuarantine supplies only a held read-only restore fence.
// It cannot approve a new purge, update owner receipts or release serving.
type BoundPhotoRecoveryQuarantine struct {
	pool     *pgxpool.Pool
	pin      mediaerasurejournal.RestorePin
	pending  mediaerasurejournal.PendingReceipt
	checkPin func(context.Context) error
}

func NewBoundPhotoRecoveryQuarantine(pool *pgxpool.Pool, pin mediaerasurejournal.RestorePin,
	pending mediaerasurejournal.PendingReceipt, checkPin func(context.Context) error) (*BoundPhotoRecoveryQuarantine, error) {
	if pool == nil || !pin.Valid() || pin.Scope.Country != "IN" || !pending.Valid() ||
		pending.Pending.Anchor.Cohort != mediaerasurejournal.CohortUnusedDeliveryPhoto || checkPin == nil {
		return nil, ErrInvalidRequest
	}
	a := pending.Pending.Anchor
	if a.Scope.TenantID != pin.Scope.TenantID || a.Scope.Country != pin.Scope.Country ||
		a.Scope.NamespaceID != pin.Scope.NamespaceID || a.NamespaceSHA256 != pin.Scope.NamespaceSHA256 {
		return nil, ErrInvalidRequest
	}
	return &BoundPhotoRecoveryQuarantine{pool: pool, pin: pin, pending: pending, checkPin: checkPin}, nil
}

type photoRecoveryScopeKey struct{}
type heldPhotoRecoveryScope struct {
	guard *BoundPhotoRecoveryQuarantine
	tx    pgx.Tx
}

func (g *BoundPhotoRecoveryQuarantine) CheckPhotoRecoveryPin(ctx context.Context, pin mediaerasurejournal.RestorePin) error {
	if ctx == nil || g == nil || g.pool == nil || g.checkPin == nil || !pin.Valid() || pin != g.pin || ctx.Err() != nil {
		return ErrInvalidRequest
	}
	if err := g.checkPin(ctx); err != nil {
		return ErrDependency
	}
	if held, ok := ctx.Value(photoRecoveryScopeKey{}).(heldPhotoRecoveryScope); ok {
		if held.guard != g {
			return ErrDependency
		}
		// A dropped connection also drops its advisory fence. Check that the
		// same transaction is alive at each journal publication boundary.
		var ready bool
		if err := held.tx.QueryRow(ctx, `SELECT current_user='planext4u_media_owner'
			AND media.bound_delivery_photo_restore_guards_ready()`).Scan(&ready); err != nil || !ready {
			return ErrDependency
		}
	}
	return nil
}

func (g *BoundPhotoRecoveryQuarantine) WithPhotoRecoveryQuarantine(ctx context.Context, pin mediaerasurejournal.RestorePin,
	inventory string, apply func(context.Context) error) error {
	if ctx == nil || g == nil || apply == nil || !boundSignatureDigest(inventory) || ctx.Value(photoRecoveryScopeKey{}) != nil {
		return ErrInvalidRequest
	}
	if err := g.CheckPhotoRecoveryPin(ctx, pin); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	tx, err := g.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return ErrDependency
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer stop()
		_ = tx.Rollback(cleanup)
	}()
	if _, err := tx.Exec(ctx, `SET LOCAL search_path=pg_catalog; SET LOCAL statement_timeout='5s';
		SET LOCAL idle_in_transaction_session_timeout='60s'`); err != nil {
		return ErrDependency
	}
	var locked bool
	if err := tx.QueryRow(ctx, `SELECT current_user='planext4u_media_owner'
		AND media.bound_delivery_photo_restore_guards_ready()
		AND pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
		AND pg_try_advisory_xact_lock_shared(hashtextextended('media-delivery-photo-storage-schema',0))
		AND pg_try_advisory_xact_lock_shared(hashtextextended('media-delivery-photo-scope:'||$1||':'||$2,0))`,
		pin.Scope.TenantID, pin.Scope.Country).Scan(&locked); err != nil || !locked {
		return ErrDependency
	}
	pending, anchor := g.pending.Pending, g.pending.Pending.Anchor
	anchorSHA, err := mediaerasurejournal.AnchorDigest(anchor)
	if err != nil {
		return ErrDependency
	}
	var eligible bool
	err = tx.QueryRow(ctx, photoRecoveryQuarantineSQL,
		pin.Scope.TenantID, pin.Scope.Country, pin.Scope.NamespaceID, pin.RestoreID,
		pin.Scope.NamespaceSHA256, pin.JournalID, pin.JournalSHA256, int64(pin.Checkpoint.Generation), pin.Checkpoint.SHA256, inventory,
		anchor.Scope.AssetID, anchor.Scope.SubjectID, anchor.ResourceID, g.pending.SHA256, anchorSHA,
		anchor.OriginalChangeID, anchor.ProviderVersionID, anchor.ProviderSHA256, anchor.UploadExpiresAt, anchor.LastRetainedAt,
		pending.ApprovalChangeID, pending.PolicyRevision, pending.EvidenceID, pending.CatalogSHA256, pending.AuthorizedAt, pending.CutoffAt,
		anchor.PhotoBundle.OrderID, anchor.PhotoBundle.CustomerID, anchor.PhotoBundle.UsedPhotoID,
		anchor.PhotoBundle.DerivedVersionID, anchor.PhotoBundle.DerivedSHA256, anchor.PhotoBundle.ProcessingVersion).Scan(&eligible)
	if err != nil || !eligible {
		return ErrVersionPurgeBlocked
	}
	held := context.WithValue(ctx, photoRecoveryScopeKey{}, heldPhotoRecoveryScope{g, tx})
	if err := g.CheckPhotoRecoveryPin(held, pin); err != nil {
		return err
	}
	if err := apply(held); err != nil {
		return err
	}
	if err := g.CheckPhotoRecoveryPin(held, pin); err != nil {
		return err
	}
	if tx.Commit(ctx) != nil {
		return ErrDependency
	}
	return nil
}

const photoRecoveryQuarantineSQL = `SELECT EXISTS (
	SELECT 1 FROM media.bound_delivery_photo_restore_sessions r
	JOIN media.bound_delivery_photo_restore_items i USING(tenant_id,country,namespace_id,restore_id)
	JOIN media.assets a ON a.id=i.asset_id AND a.tenant_id=i.tenant_id AND a.country=i.country AND a.owner_id=i.owner_id::text
	JOIN media.delivery_photo_uploads b ON b.asset_id=i.asset_id
	WHERE (r.tenant_id,r.country,r.namespace_id,r.restore_id)=($1::uuid,$2,$3::uuid,$4::uuid)
	 AND (r.descriptor_sha256,r.journal_id,r.journal_descriptor_sha256,r.generation,r.checkpoint_sha256,r.inventory_sha256)
	     =($5,$6::uuid,$7,$8::bigint,$9,$10)
	 AND r.released_at IS NULL AND r.started_at<=clock_timestamp() AND i.authorized_at<=r.started_at
	 AND i.tombstoned_at<=clock_timestamp() AND media.bound_delivery_photo_restore_mapping_matches(r)
	 AND NOT EXISTS(SELECT 1 FROM media.bound_delivery_photo_restore_sessions newer
	     WHERE (newer.tenant_id,newer.country,newer.namespace_id)=(r.tenant_id,r.country,r.namespace_id) AND newer.run_order>r.run_order)
	 AND (i.asset_id,i.owner_id,i.task_id,i.pending_sha256,i.anchor_sha256)=($11::uuid,$12::uuid,$13::uuid,$14,$15)
	 AND (i.original_change_id,i.provider_version_id,i.provider_checksum_sha256,i.upload_expires_at,i.last_retained_at)
	     =($16,$17,$18,$19::timestamptz,$20::timestamptz)
	 AND (i.approval_change_id,i.policy_revision,i.evidence_id,i.catalog_sha256,i.authorized_at,i.cutoff_at)
	     =($21,$22::bigint,$23::uuid,$24,$25::timestamptz,$26::timestamptz)
	 AND (i.order_id,i.customer_id,i.used_photo_id,i.derived_version_id,i.derived_sha256,i.processing_version)
	     =($27::uuid,$28::uuid,$29::uuid,$30,$31,$32)
	 AND i.verified_sha256 IS NULL AND i.tombstoned_at=a.updated_at
	 AND (a.purpose,a.classification,a.status,a.lifecycle_state,a.version)=('DELIVERY_PHOTO','CONFIDENTIAL','DELETED','DELETED',4)
	 AND a.resource_id=i.task_id::text AND a.rejected_code IS NULL AND a.visual_processing_version IS NULL
	 AND (b.tenant_id,b.country,b.namespace_id,b.rider_id,b.task_id)=(i.tenant_id,i.country,i.namespace_id,i.owner_id,i.task_id)
	 AND (b.original_version_id,b.grant_checksum_sha256,b.derived_version_id,b.derived_checksum_sha256,b.grant_expires_at)
	     =(i.provider_version_id,i.provider_checksum_sha256,i.derived_version_id,i.derived_sha256,i.upload_expires_at)
	 AND b.closed_at IS NULL AND b.sealed_at IS NOT NULL
	 AND (a.created_at,a.upload_expires_at,a.ready_at,a.processed_at,a.processing_source_sha256,a.checksum_sha256,
	      a.private_processing_version,a.content_type,a.size_bytes,a.object_key)
	     =(b.grant_created_at,b.grant_expires_at,b.sealed_at,b.sealed_at,b.grant_checksum_sha256,b.derived_checksum_sha256,
	       i.processing_version,b.derived_content_type,b.derived_size_bytes,b.original_key||'/private-v1/'||b.grant_checksum_sha256)
	 AND b.original_key='tenants/'||i.tenant_id::text||'/owners/'||i.owner_id::text||'/media/'||i.asset_id::text
)`
