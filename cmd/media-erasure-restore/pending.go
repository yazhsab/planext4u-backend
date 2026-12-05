//go:build linux || darwin

package main

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

type pendingRestoreProvider interface {
	VerifyPendingSignatureOriginalRestore(context.Context, mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error)
}

type pendingQuarantineGuard func(context.Context, restorePin, string, func(context.Context) error) error

func (plan restorePlan) pendingEntry(sum string) (restoreEntry, bool) {
	for _, entry := range plan.entries {
		if entry.status.Verified == nil && entry.status.Pending.SHA256 == sum && entry.status.Pending.Valid() {
			return entry, true
		}
	}
	return restoreEntry{}, false
}

// observePending checks the exact independently pinned incident before and
// after the read. Its result only reports whether an exact receipt candidate
// exists. Publication and a successor restore are separate operations.
func observePending(ctx context.Context, plan restorePlan, entry restoreEntry, provider pendingRestoreProvider,
	guard pendingQuarantineGuard, checkPin func(context.Context) error) (restoreResult, error) {
	result := plan.result(blocked)
	pending := entry.status.Pending
	err := guard(ctx, plan.pin, plan.inventory, func(ctx context.Context) error {
		if err := checkPin(ctx); err != nil {
			return err
		}
		proof, err := provider.VerifyPendingSignatureOriginalRestore(ctx, pending)
		if err != nil || proof.Lookup != pending.Pending.Lookup() || proof.PendingSHA256 != pending.SHA256 ||
			!validSHA(proof.ProofSHA256) || proof.ObservedAt.IsZero() || proof.ObservedAt.Before(pending.Pending.AuthorizedAt) {
			return errRestoreBlocked
		}
		return checkPin(ctx)
	})
	if err != nil {
		return result, errRestoreBlocked
	}
	result.Status = quarantined
	result.RecoverablePending = 1
	return result, nil
}

// pgRecoveryGuard holds the schema and scope locks used by Media16 through
// the callback. Only the latest exact, unreleased incident with the requested
// local tombstone can authorize observation. The database transaction is
// read-only and does not grant any journal or provider mutation privileges.
type pgRecoveryGuard struct {
	owner   *pgOwner
	pending mediaerasurejournal.PendingReceipt
}

func (guard pgRecoveryGuard) WithRecoveryQuarantine(ctx context.Context, pin restorePin, inventory string, apply func(context.Context) error) error {
	if !pin.Valid() || !validSHA(inventory) || !guard.pending.Valid() || apply == nil {
		return errRestoreBlocked
	}
	pending := guard.pending.Pending
	anchor := pending.Anchor
	anchorSHA, err := mediaerasurejournal.AnchorDigest(anchor)
	if err != nil || anchor.Scope.TenantID != pin.Scope.TenantID || anchor.Scope.Country != pin.Scope.Country ||
		anchor.Scope.NamespaceID != pin.Scope.NamespaceID || anchor.NamespaceSHA256 != pin.Scope.NamespaceSHA256 {
		return errRestoreBlocked
	}
	return guard.owner.withReadOnlyRecoveryScope(ctx, pin, func(ctx context.Context, tx pgx.Tx) error {
		var eligible bool
		err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM media.bound_delivery_signature_restore_sessions r
		JOIN media.bound_delivery_signature_restore_items i USING (tenant_id,country,namespace_id,restore_id)
		JOIN media.assets a ON a.id=i.asset_id AND a.tenant_id=i.tenant_id AND a.country=i.country AND a.owner_id=i.owner_id::text
		JOIN media.delivery_signature_original_uploads b ON b.asset_id=i.asset_id
		WHERE (r.tenant_id,r.country,r.namespace_id,r.restore_id)=($1::uuid,$2,$3::uuid,$4::uuid)
		  AND (r.descriptor_sha256,r.journal_id,r.journal_descriptor_sha256,r.generation,r.checkpoint_sha256,r.inventory_sha256)
		      =($5,$6::uuid,$7,$8::bigint,$9,$10)
		  AND r.released_at IS NULL AND media.bound_delivery_signature_restore_mapping_matches(r)
		  AND NOT EXISTS (SELECT 1 FROM media.bound_delivery_signature_restore_sessions newer
		      WHERE (newer.tenant_id,newer.country,newer.namespace_id)=(r.tenant_id,r.country,r.namespace_id) AND newer.run_order>r.run_order)
		  AND (i.asset_id,i.owner_id,i.task_id,i.pending_sha256,i.anchor_sha256)=($11::uuid,$12::uuid,$13::uuid,$14,$15)
		  AND (i.original_change_id,i.provider_version_id,i.provider_checksum_sha256,i.upload_expires_at,i.last_retained_at)
		      =($16,$17,$18,$19::timestamptz,$20::timestamptz)
		  AND (i.approval_change_id,i.policy_revision,i.evidence_id,i.catalog_sha256,i.authorized_at,i.cutoff_at)
		      =($21,$22::bigint,$23::uuid,$24,$25::timestamptz,$26::timestamptz)
		  AND i.verified_sha256 IS NULL AND i.tombstoned_at=a.updated_at
		  AND (a.purpose,a.status,a.lifecycle_state,a.version)=('DELIVERY_SIGNATURE','DELETED','DELETED',4)
		  AND a.resource_id=i.task_id::text AND a.checksum_sha256=i.provider_checksum_sha256
		  AND a.upload_expires_at=i.upload_expires_at
		  AND a.object_key='tenants/'||i.tenant_id::text||'/owners/'||i.owner_id::text||'/media/'||i.asset_id::text
		  AND (b.tenant_id,b.country,b.namespace_id,b.rider_id,b.task_id,b.original_key)=(i.tenant_id,i.country,i.namespace_id,i.owner_id,i.task_id,a.object_key)
		  AND (b.provider_version_id,b.provider_checksum_sha256,b.grant_expires_at)=(i.provider_version_id,i.provider_checksum_sha256,i.upload_expires_at)
		  AND b.sealed_at=a.ready_at AND b.closed_at IS NULL
		  AND (SELECT count(*) FROM pg_trigger WHERE tgenabled='A'
		      AND tgfoid='media.protect_bound_delivery_signature_restore_history()'::regprocedure)=4
	)`, pin.Scope.TenantID, pin.Scope.Country, pin.Scope.NamespaceID, pin.RestoreID,
			pin.Scope.NamespaceSHA256, pin.JournalID, pin.JournalSHA256, int64(pin.Checkpoint.Generation), pin.Checkpoint.SHA256, inventory,
			anchor.Scope.AssetID, anchor.Scope.SubjectID, anchor.ResourceID, guard.pending.SHA256, anchorSHA,
			anchor.OriginalChangeID, anchor.ProviderVersionID, anchor.ProviderSHA256, anchor.UploadExpiresAt, anchor.LastRetainedAt,
			pending.ApprovalChangeID, pending.PolicyRevision, pending.EvidenceID, pending.CatalogSHA256, pending.AuthorizedAt, pending.CutoffAt).Scan(&eligible)
		if err != nil || !eligible {
			return errRestoreBlocked
		}
		return apply(ctx)
	})
}

func (owner *pgOwner) withReadOnlyRecoveryScope(ctx context.Context, pin restorePin, apply func(context.Context, pgx.Tx) error) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	tx, err := owner.connection.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return errRestoreBlocked
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE planext4u_media_owner; SET LOCAL search_path=pg_catalog;
		SET LOCAL statement_timeout='5s'; SET LOCAL idle_in_transaction_session_timeout='60s'`); err != nil {
		return errRestoreBlocked
	}
	var locked bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))`).Scan(&locked); err != nil || !locked {
		return errRestoreBlocked
	}
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock_shared(hashtextextended('media-delivery-signature-scope:'||$1||':'||$2,0))`,
		pin.Scope.TenantID, pin.Scope.Country).Scan(&locked); err != nil || !locked {
		return errRestoreBlocked
	}
	if apply(ctx, tx) != nil || tx.Commit(ctx) != nil {
		return errRestoreBlocked
	}
	return nil
}
