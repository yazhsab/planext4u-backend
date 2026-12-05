//go:build linux || darwin

package media

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

// BoundPhotoRecoveryCompletion holds exact current owner reconciliation while
// the journal's independently pinned completion fence is adopted. It performs
// no owner writes and does not require unrelated assets to be reconciled.
type BoundPhotoRecoveryCompletion struct {
	pool     *pgxpool.Pool
	pin      mediaerasurejournal.RestorePin
	checkPin func(context.Context) error
}

func NewBoundPhotoRecoveryCompletion(pool *pgxpool.Pool, pin mediaerasurejournal.RestorePin, checkPin func(context.Context) error) (*BoundPhotoRecoveryCompletion, error) {
	if pool == nil || !pin.Valid() || pin.Scope.Country != "IN" || checkPin == nil {
		return nil, ErrInvalidRequest
	}
	return &BoundPhotoRecoveryCompletion{pool: pool, pin: pin, checkPin: checkPin}, nil
}

type photoCompletionScopeKey struct{}
type heldPhotoCompletionScope struct {
	guard               *BoundPhotoRecoveryCompletion
	tx                  pgx.Tx
	inventory, verified string
}

func (g *BoundPhotoRecoveryCompletion) CheckPhotoRecoveryPin(ctx context.Context, pin mediaerasurejournal.RestorePin) error {
	if ctx == nil || g == nil || g.pool == nil || g.checkPin == nil || pin != g.pin || ctx.Err() != nil {
		return ErrInvalidRequest
	}
	if g.checkPin(ctx) != nil {
		return ErrDependency
	}
	if held, ok := ctx.Value(photoCompletionScopeKey{}).(heldPhotoCompletionScope); ok {
		if held.guard != g {
			return ErrDependency
		}
		if err := g.checkProof(ctx, held.tx, held.inventory, held.verified); err != nil {
			return err
		}
	}
	return nil
}

func (g *BoundPhotoRecoveryCompletion) checkProof(ctx context.Context, tx pgx.Tx, inventory, verified string) error {
	pin := g.pin
	var allowed bool
	err := tx.QueryRow(ctx, photoRecoveryCompletionSQL, pin.Scope.TenantID, pin.Scope.Country, pin.Scope.NamespaceID, pin.RestoreID,
		pin.Scope.NamespaceSHA256, pin.JournalID, pin.JournalSHA256, int64(pin.Checkpoint.Generation), pin.Checkpoint.SHA256, inventory, verified).Scan(&allowed)
	if err != nil || !allowed {
		return ErrDependency
	}
	return nil
}

func (g *BoundPhotoRecoveryCompletion) WithPhotoReconciledRecoverySuccessor(ctx context.Context, pin mediaerasurejournal.RestorePin, inventory, verified string, apply func(context.Context) error) error {
	if ctx == nil || g == nil || apply == nil || !boundSignatureDigest(inventory) || !boundSignatureDigest(verified) || ctx.Value(photoCompletionScopeKey{}) != nil {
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
	if _, err := tx.Exec(ctx, `SET LOCAL search_path=pg_catalog; SET LOCAL statement_timeout='5s'; SET LOCAL idle_in_transaction_session_timeout='60s'`); err != nil {
		return ErrDependency
	}
	var locked bool
	if err := tx.QueryRow(ctx, `SELECT current_user='planext4u_media_owner' AND media.bound_delivery_photo_restore_guards_ready()
	 AND pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
	 AND pg_try_advisory_xact_lock_shared(hashtextextended('media-delivery-photo-storage-schema',0))
	 AND pg_try_advisory_xact_lock_shared(hashtextextended('media-delivery-photo-scope:'||$1||':'||$2,0))`, pin.Scope.TenantID, pin.Scope.Country).Scan(&locked); err != nil || !locked {
		return ErrDependency
	}
	var asset string
	if err := tx.QueryRow(ctx, `SELECT min(i.asset_id::text) FROM media.bound_delivery_photo_restore_items i
	 WHERE (i.tenant_id,i.country,i.namespace_id,i.restore_id,i.verified_sha256)=($1::uuid,$2,$3::uuid,$4::uuid,$5) HAVING count(*)=1`, pin.Scope.TenantID, pin.Scope.Country, pin.Scope.NamespaceID, pin.RestoreID, verified).Scan(&asset); err != nil || !canonicalSignatureUUID(asset) {
		return ErrDependency
	}
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-signature:'||$1,0))`, asset).Scan(&locked); err != nil || !locked {
		return ErrDependency
	}
	// A fresh statement after the nonblocking asset lock sees current facts.
	if err := g.checkProof(ctx, tx, inventory, verified); err != nil {
		return err
	}
	held := context.WithValue(ctx, photoCompletionScopeKey{}, heldPhotoCompletionScope{g, tx, inventory, verified})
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

const photoRecoveryCompletionSQL = `SELECT current_user='planext4u_media_owner' AND media.bound_delivery_photo_restore_guards_ready() AND EXISTS(
	SELECT 1 FROM media.bound_delivery_photo_restore_sessions r
	JOIN media.bound_delivery_photo_restore_items i USING(tenant_id,country,namespace_id,restore_id)
	JOIN media.assets a ON a.id=i.asset_id AND a.tenant_id=i.tenant_id AND a.country=i.country AND a.owner_id=i.owner_id::text
	JOIN media.delivery_photo_uploads b ON b.asset_id=i.asset_id
	WHERE (r.tenant_id,r.country,r.namespace_id,r.restore_id)=($1::uuid,$2,$3::uuid,$4::uuid)
	 AND (r.descriptor_sha256,r.journal_id,r.journal_descriptor_sha256,r.generation,r.checkpoint_sha256,r.inventory_sha256)
	     =($5,$6::uuid,$7,$8::bigint,$9,$10)
	 AND r.started_at<=clock_timestamp() AND i.authorized_at<=r.started_at
	 AND i.verified_sha256=$11 AND i.tombstoned_at=a.updated_at
	 AND i.current_provider_sha256 ~ '^[a-f0-9]{64}$' AND i.current_provider_sha256<>repeat('0',64)
	 AND i.provider_observed_at>=r.started_at AND i.provider_observed_at<=clock_timestamp()
	 AND media.bound_delivery_photo_restore_mapping_matches(r)
	 AND NOT EXISTS(SELECT 1 FROM media.bound_delivery_photo_restore_sessions newer
	     WHERE (newer.tenant_id,newer.country,newer.namespace_id)=(r.tenant_id,r.country,r.namespace_id) AND newer.run_order>r.run_order)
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
