//go:build linux || darwin

package media

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

// ReplayAdoptedTerminalPhotoRestore converges an older bound owner snapshot
// to the exact closure committed by the current independent checkpoint.
func ReplayAdoptedTerminalPhotoRestore(ctx context.Context, pool *pgxpool.Pool, store *mediaerasurejournal.CheckpointStore,
	pin mediaerasurejournal.RestorePin, intent mediaerasurejournal.TerminalPhotoErasureIntent,
	evidence TerminalPhotoEvidenceDocument, receiptSHA256 string, checkSource func(context.Context) error) (mediaerasurejournal.TerminalPhotoErasureVerification, error) {
	var verified mediaerasurejournal.TerminalPhotoErasureVerification
	if store == nil || checkSource == nil || !pin.Valid() || pin.Scope != intent.Pin.Scope {
		return verified, ErrInvalidRequest
	}
	err := withTerminalPhotoRestoreTransaction(ctx, pool, intent, evidence, receiptSHA256, func(ctx context.Context, tx pgx.Tx) error {
		r, grant := evidence.Request, evidence.Grant
		if err := lockTerminalPhotoScope(ctx, tx, r, true); err != nil {
			return err
		}
		if err := checkTerminalPhotoReferences(ctx, tx, grant.TaskID, r.AssetID); err != nil {
			return err
		}
		return store.WithAdoptedTerminalPhotoVerification(ctx, pin, intent, func(ctx context.Context, proof mediaerasurejournal.TerminalPhotoErasureVerification) error {
			if !validTerminalRestoreObservation(proof, evidence, receiptSHA256) || checkSource(ctx) != nil {
				return ErrDependency
			}
			if err := replayTerminalPhotoClosure(ctx, tx, intent, evidence, proof); err != nil {
				return err
			}
			if checkSource(ctx) != nil || tx.Commit(ctx) != nil {
				return ErrDependency
			}
			verified = proof
			return nil
		})
	})
	if err != nil {
		return mediaerasurejournal.TerminalPhotoErasureVerification{}, err
	}
	return verified, nil
}

func replayTerminalPhotoClosure(ctx context.Context, tx pgx.Tx, intent mediaerasurejournal.TerminalPhotoErasureIntent,
	evidence TerminalPhotoEvidenceDocument, proof mediaerasurejournal.TerminalPhotoErasureVerification) error {
	r, grant := evidence.Request, evidence.Grant
	if err := checkTerminalPhotoRetention(ctx, tx, r, grant); err != nil {
		return err
	}
	var closed bool
	var priorRevision int64
	if err := tx.QueryRow(ctx, `SELECT b.closed_at IS NOT NULL,a.version FROM media.delivery_photo_uploads b
		JOIN media.assets a ON a.id=b.asset_id
		WHERE (b.asset_id,b.tenant_id,b.country,b.namespace_id,b.rider_id,b.task_id)=($1,$2,'IN',$3,$4,$5)
		FOR UPDATE OF a,b NOWAIT`, r.AssetID, r.TenantID, r.NamespaceID, grant.OwnerID, grant.TaskID).Scan(&closed, &priorRevision); err != nil {
		return ErrVersionPurgeBlocked
	}
	args := terminalRestoreReceiptArgs(intent, grant, proof)
	if !closed {
		if err := lockOpenTerminalPhotoPredecessor(ctx, tx, evidence, priorRevision); err != nil {
			return err
		}
		if err := writeTerminalRestoreReceipt(ctx, tx, args, true); err != nil {
			return err
		}
		if err := applyArchivedTerminalPhotoClosure(ctx, tx, evidence, priorRevision); err != nil {
			return err
		}
	}
	var replayed bool
	if err := tx.QueryRow(ctx, `SELECT replayed_at IS NOT NULL FROM media.terminal_photo_restore_reconciliations WHERE asset_id=$1`,
		r.AssetID).Scan(&replayed); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return ErrDependency
	}
	if replayed {
		if err := checkExactTerminalRestoreReceipt(ctx, tx, args); err != nil {
			return err
		}
	}
	current, err := readClosedTerminalPhotoEvidence(ctx, tx, r, replayed)
	if err != nil || terminalPhotoJSONSHA256(TerminalPhotoEvidenceDocument{r, current, TerminalPhotoReferenceProofVersion}) != intent.EvidenceSHA256 {
		return ErrVersionPurgeBlocked
	}
	if err := writeTerminalRestoreReceipt(ctx, tx, args, false); err != nil {
		return err
	}
	return checkExactTerminalRestoreReceipt(ctx, tx, args)
}

func lockOpenTerminalPhotoPredecessor(ctx context.Context, tx pgx.Tx, evidence TerminalPhotoEvidenceDocument, priorRevision int64) error {
	r, grant := evidence.Request, evidence.Grant
	if priorRevision != 1 && (priorRevision != 2 || grant.QueuedAt == nil) {
		return ErrVersionPurgeBlocked
	}
	if grant.QueuedAt != nil && (grant.QueuedAt.Before(grant.GrantCreatedAt) ||
		!grant.QueuedAt.Before(grant.GrantExpiresAt) || grant.ClosedAt.Before(*grant.QueuedAt)) {
		return ErrVersionPurgeBlocked
	}
	state, updated := StatePendingUpload, grant.GrantCreatedAt
	originalVersion := ""
	var queuedAt *time.Time
	var processingSHA *string
	if priorRevision == 2 {
		state, updated, processingSHA = StatePendingScan, *grant.QueuedAt, &grant.GrantSHA256
		originalVersion, queuedAt = grant.OriginalVersionID, grant.QueuedAt
	}
	var matched bool
	if err := tx.QueryRow(ctx, `SELECT true
		FROM media.delivery_photo_uploads b
		JOIN media.assets a ON a.id=b.asset_id
		JOIN media.upload_sessions u ON u.id=b.asset_id AND u.asset_id=b.asset_id
		WHERE (b.asset_id,b.tenant_id,b.country,b.namespace_id,b.rider_id,b.task_id)=($1,$2,'IN',$3,$4,$5)
			AND b.closed_at IS NULL AND b.sealed_at IS NULL AND b.derived_version_id IS NULL
			AND b.original_version_id IS NOT DISTINCT FROM NULLIF($6,'') AND b.queued_at IS NOT DISTINCT FROM $7
			AND (b.grant_created_at,b.grant_expires_at,b.grant_checksum_sha256,b.grant_content_type,b.grant_size_bytes)=($8,$9,$10,$11,$12)
			AND (a.tenant_id,a.country,a.owner_id,a.resource_id)=(b.tenant_id,b.country,b.rider_id::text,b.task_id::text)
			AND a.purpose='DELIVERY_PHOTO' AND a.classification='CONFIDENTIAL'
			AND a.status='PENDING' AND a.lifecycle_state=$13 AND a.version=$14 AND a.updated_at=$15
			AND (a.object_key,a.checksum_sha256,a.content_type,a.size_bytes,a.created_at,a.upload_expires_at)=
				(b.original_key,b.grant_checksum_sha256,b.grant_content_type,b.grant_size_bytes,b.grant_created_at,b.grant_expires_at)
			AND a.processing_source_sha256 IS NOT DISTINCT FROM $16 AND a.ready_at IS NULL AND a.processed_at IS NULL
			AND a.private_processing_version IS NULL AND a.visual_processing_version IS NULL AND a.rejected_code IS NULL
			AND (u.created_at,u.expires_at)=(b.grant_created_at,b.grant_expires_at) AND u.completed_at IS NULL
			AND NOT EXISTS (SELECT FROM media.upload_sessions other WHERE other.asset_id=$1 AND other.id<>u.id)
			AND NOT EXISTS (SELECT FROM media.unused_delivery_photo_tombstones WHERE asset_id=$1)
			AND NOT EXISTS (SELECT FROM media.bound_delivery_photo_restore_items WHERE asset_id=$1)
		FOR UPDATE OF a,b,u NOWAIT`, r.AssetID, r.TenantID, r.NamespaceID, grant.OwnerID, grant.TaskID,
		originalVersion, queuedAt, grant.GrantCreatedAt, grant.GrantExpiresAt, grant.GrantSHA256, grant.GrantContentType,
		grant.GrantSizeBytes, string(state), priorRevision, updated, processingSHA).Scan(&matched); err != nil || !matched || grant.ClosedAt.Before(updated) {
		return ErrVersionPurgeBlocked
	}
	if state == StatePendingUpload {
		if err := tx.QueryRow(ctx, `SELECT NOT EXISTS (SELECT FROM media.processing_jobs WHERE asset_id=$1)`, r.AssetID).Scan(&matched); err != nil || !matched {
			return ErrVersionPurgeBlocked
		}
		return nil
	}
	if err := tx.QueryRow(ctx, `SELECT true FROM media.processing_jobs
		WHERE (asset_id,tenant_id,country,owner_id,created_at)=($1,$2,'IN',$3,$4)
			AND completed_at IS NULL AND (lease_until IS NULL OR lease_until<=clock_timestamp())
		FOR UPDATE NOWAIT`, r.AssetID, r.TenantID, grant.OwnerID, grant.QueuedAt).Scan(&matched); err != nil || !matched {
		return ErrVersionPurgeBlocked
	}
	return nil
}

func applyArchivedTerminalPhotoClosure(ctx context.Context, tx pgx.Tx, evidence TerminalPhotoEvidenceDocument, priorRevision int64) error {
	r, grant := evidence.Request, evidence.Grant
	asset := r.AssetID
	type update struct {
		query string
		args  []any
	}
	var updates []update
	if priorRevision == 1 && grant.QueuedAt != nil {
		// This backup predates the queue transition. Reconstruct only its
		// authenticated facts and close it in the same transaction.
		updates = append(updates,
			update{`UPDATE media.delivery_photo_uploads SET original_version_id=$2,queued_at=$3 WHERE asset_id=$1`,
				[]any{asset, grant.OriginalVersionID, grant.QueuedAt}},
			update{`UPDATE media.assets SET lifecycle_state='PENDING_SCAN',version=2,updated_at=$2,processing_source_sha256=$3 WHERE id=$1`,
				[]any{asset, grant.QueuedAt, grant.GrantSHA256}},
			update{`INSERT INTO media.processing_jobs(asset_id,tenant_id,country,owner_id,next_attempt_at,created_at)
				VALUES($1,$2,'IN',$3,$4,$4)`, []any{asset, r.TenantID, grant.OwnerID, grant.QueuedAt}},
		)
	}
	updates = append(updates,
		update{`UPDATE media.delivery_photo_uploads SET closed_at=$2,terminal_state=$3,terminal_reason=NULLIF($4,'') WHERE asset_id=$1`,
			[]any{asset, grant.ClosedAt, string(grant.State), grant.TerminalReason}},
		update{`UPDATE media.assets SET updated_at=$2,lifecycle_state=$3,status=CASE $3 WHEN 'REJECTED' THEN 'QUARANTINED' ELSE 'DELETED' END,
			rejected_code=NULLIF($4,''),version=version+1 WHERE id=$1`,
			[]any{asset, grant.ClosedAt, string(grant.State), grant.TerminalReason}},
		update{`UPDATE media.upload_sessions SET completed_at=$2 WHERE id=$1`, []any{asset, grant.ClosedAt}},
	)
	if grant.QueuedAt != nil {
		updates = append(updates, update{`UPDATE media.processing_jobs SET completed_at=$2,lease_token=NULL,lease_until=NULL WHERE asset_id=$1`, []any{asset, grant.ClosedAt}})
	}
	for _, operation := range updates {
		if tag, err := tx.Exec(ctx, operation.query, operation.args...); err != nil || tag.RowsAffected() != 1 {
			return ErrDependency
		}
	}
	return nil
}
