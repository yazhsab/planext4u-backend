//go:build linux || darwin

package media

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

// ReconcileLegacyTerminalPhotoRestore records a sealed absence observation
// against the exact legacy owner facts. The current checkpoint stays fenced.
func ReconcileLegacyTerminalPhotoRestore(ctx context.Context, pool *pgxpool.Pool, store *mediaerasurejournal.CheckpointStore,
	intent mediaerasurejournal.TerminalPhotoErasureIntent, evidence LegacyTerminalPhotoErasureEvidence, receiptSHA256 string,
	checkSource func(context.Context) error) (mediaerasurejournal.TerminalPhotoErasureVerification, error) {
	var proof mediaerasurejournal.TerminalPhotoErasureVerification
	if store == nil {
		return proof, ErrInvalidRequest
	}
	err := withLegacyTerminalPhotoRestore(ctx, pool, intent, evidence, receiptSHA256, checkSource, func(ctx context.Context, tx pgx.Tx) error {
		if err := checkExactLegacyTerminalOwner(ctx, tx, evidence.Evidence); err != nil {
			return err
		}
		var err error
		proof, err = store.ReadTerminalPhotoErasureVerification(ctx, intent)
		if err != nil || !validLegacyTerminalRestoreObservation(proof, evidence, receiptSHA256) {
			return ErrDependency
		}
		if err := writeLegacyTerminalRestoreReceipt(ctx, tx, intent, proof); err != nil {
			return err
		}
		current, err := store.ReadTerminalPhotoErasureVerification(ctx, intent)
		if err != nil || current != proof || checkSource(ctx) != nil || tx.Commit(ctx) != nil {
			return ErrDependency
		}
		return nil
	})
	if err != nil {
		return mediaerasurejournal.TerminalPhotoErasureVerification{}, err
	}
	return proof, nil
}

// AdoptLegacyTerminalPhotoRestore advances the signed checkpoint only after
// the held owner proves the complete expected receipt set for the scope.
func AdoptLegacyTerminalPhotoRestore(ctx context.Context, pool *pgxpool.Pool, authority *mediaerasurejournal.ProtectionAuthority,
	intent mediaerasurejournal.TerminalPhotoErasureIntent, evidence LegacyTerminalPhotoErasureEvidence, receiptSHA256, successorID string,
	checkSource func(context.Context) error) (mediaerasurejournal.RestorePin, error) {
	var successor mediaerasurejournal.RestorePin
	if authority == nil {
		return successor, ErrInvalidRequest
	}
	err := withLegacyTerminalPhotoRestore(ctx, pool, intent, evidence, receiptSHA256, checkSource, func(ctx context.Context, tx pgx.Tx) error {
		if err := checkExactLegacyTerminalOwner(ctx, tx, evidence.Evidence); err != nil {
			return err
		}
		pin, err := authority.AdoptTerminalPhotoErasure(ctx, intent, successorID,
			func(ctx context.Context, proof mediaerasurejournal.TerminalPhotoErasureVerification, receipts string) error {
				if !validLegacyTerminalRestoreObservation(proof, evidence, receiptSHA256) || checkSource(ctx) != nil {
					return ErrDependency
				}
				if err := checkExactLegacyTerminalRestoreReceipt(ctx, tx, legacyTerminalRestoreReceiptArgs(intent, proof)); err != nil {
					return err
				}
				return photoTerminalReceiptsReady(ctx, tx, intent.Pin.Scope, receipts)
			})
		successor = pin
		return err
	})
	if err != nil {
		return mediaerasurejournal.RestorePin{}, err
	}
	return successor, nil
}

// ReplayAdoptedLegacyTerminalPhotoRestore restores the archived closure and
// receipt while the current protected checkpoint remains locked. A backup
// which lacks the predecessor facts remains quarantined.
func ReplayAdoptedLegacyTerminalPhotoRestore(ctx context.Context, pool *pgxpool.Pool, store *mediaerasurejournal.CheckpointStore,
	pin mediaerasurejournal.RestorePin, intent mediaerasurejournal.TerminalPhotoErasureIntent, evidence LegacyTerminalPhotoErasureEvidence,
	receiptSHA256 string, checkSource func(context.Context) error) (mediaerasurejournal.TerminalPhotoErasureVerification, error) {
	var verified mediaerasurejournal.TerminalPhotoErasureVerification
	if store == nil || !pin.Valid() || pin.Scope != intent.Pin.Scope {
		return verified, ErrInvalidRequest
	}
	err := withLegacyTerminalPhotoRestore(ctx, pool, intent, evidence, receiptSHA256, checkSource, func(ctx context.Context, tx pgx.Tx) error {
		return store.WithAdoptedTerminalPhotoVerification(ctx, pin, intent, func(ctx context.Context, proof mediaerasurejournal.TerminalPhotoErasureVerification) error {
			if !validLegacyTerminalRestoreObservation(proof, evidence, receiptSHA256) || checkSource(ctx) != nil {
				return ErrDependency
			}
			if err := replayLegacyTerminalPhotoClosure(ctx, tx, evidence.Evidence); err != nil {
				return err
			}
			if err := checkExactLegacyTerminalOwner(ctx, tx, evidence.Evidence); err != nil {
				return err
			}
			if err := writeLegacyTerminalRestoreReceipt(ctx, tx, intent, proof); err != nil {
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

func withLegacyTerminalPhotoRestore(ctx context.Context, pool *pgxpool.Pool, intent mediaerasurejournal.TerminalPhotoErasureIntent,
	evidence LegacyTerminalPhotoErasureEvidence, receiptSHA256 string, checkSource func(context.Context) error,
	work func(context.Context, pgx.Tx) error) error {
	if ctx == nil || pool == nil || checkSource == nil || !validSignaturePurgeDigest(receiptSHA256) {
		return ErrInvalidRequest
	}
	if err := evidence.validateIntent(intent); err != nil {
		return err
	}
	return withPhotoRestoreOwnerTransaction(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := checkSource(ctx); err != nil {
			return err
		}
		if err := lockLegacyTerminalPhotoScope(ctx, tx, evidence.Evidence.Request); err != nil {
			return err
		}
		return work(ctx, tx)
	})
}

func checkExactLegacyTerminalOwner(ctx context.Context, tx pgx.Tx, archived LegacyTerminalPhotoEvidence) error {
	current, err := readLegacyTerminalPhotoEvidence(ctx, tx, archived.Request)
	if err != nil || !current.MatchesArchive(archived) {
		return ErrVersionPurgeBlocked
	}
	return nil
}

func validLegacyTerminalRestoreObservation(proof mediaerasurejournal.TerminalPhotoErasureVerification, evidence LegacyTerminalPhotoErasureEvidence, receiptSHA256 string) bool {
	empty := LegacyPhotoInventory{
		BucketVersioning: evidence.Inventory.BucketVersioning, MFADelete: evidence.Inventory.MFADelete, Versions: []LegacyPhotoVersion{},
	}
	return proof.ReceiptSHA256 == receiptSHA256 && !proof.ObservedAt.Before(evidence.Evidence.Request.CutoffAt) &&
		proof.EmptyInventorySHA256 == empty.ManifestSHA256()
}

func legacyTerminalRestoreReceiptArgs(intent mediaerasurejournal.TerminalPhotoErasureIntent,
	proof mediaerasurejournal.TerminalPhotoErasureVerification) []any {
	asset := intent.Asset
	return []any{asset.AssetID, asset.TenantID, asset.Country, asset.NamespaceID, intent.Pin.Scope.NamespaceSHA256,
		intent.Pin.RestoreID, intent.Pin.Checkpoint.SHA256, intent.EvidenceSHA256, proof.SHA256(), proof.ObservedAt.Truncate(time.Microsecond)}
}

func writeLegacyTerminalRestoreReceipt(ctx context.Context, tx pgx.Tx, intent mediaerasurejournal.TerminalPhotoErasureIntent,
	proof mediaerasurejournal.TerminalPhotoErasureVerification) error {
	args := legacyTerminalRestoreReceiptArgs(intent, proof)
	if _, err := tx.Exec(ctx, `INSERT INTO media.legacy_terminal_photo_restore_reconciliations
		(asset_id,tenant_id,country,namespace_id,descriptor_sha256,restore_id,checkpoint_sha256,evidence_sha256,verification_sha256,provider_observed_at,owner_facts)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,media.legacy_terminal_photo_owner_facts($1,$2)) ON CONFLICT(asset_id) DO NOTHING`, args...); err != nil {
		return ErrDependency
	}
	return checkExactLegacyTerminalRestoreReceipt(ctx, tx, args)
}

func checkExactLegacyTerminalRestoreReceipt(ctx context.Context, tx pgx.Tx, args []any) error {
	return checkPhotoRestoreScope(tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM media.legacy_terminal_photo_restore_reconciliations t
		WHERE (t.asset_id,t.tenant_id,t.country,t.namespace_id,t.descriptor_sha256,
			t.restore_id,t.checkpoint_sha256,t.evidence_sha256,t.verification_sha256,t.provider_observed_at)
			=($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		AND t.owner_facts=media.legacy_terminal_photo_owner_facts($1,$2))`, args...))
}

func replayLegacyTerminalPhotoClosure(ctx context.Context, tx pgx.Tx, e LegacyTerminalPhotoEvidence) error {
	r := e.Request
	// Reject contradictory history even when an older row can be moved to a
	// terminal state. These checks are made again after applying a closure.
	if err := checkPhotoErasureRetention(ctx, tx, r, e.OwnerID, e.RetainedAt()); err != nil {
		return err
	}
	if err := checkTerminalPhotoReferences(ctx, tx, e.TaskID, r.AssetID); err != nil {
		return err
	}
	root, _, err := e.ObjectKeys()
	if err != nil {
		return err
	}
	var current State
	var revision int64
	err = tx.QueryRow(ctx, `SELECT a.lifecycle_state,a.version
		FROM media.assets a JOIN media.upload_sessions u ON u.id=a.id AND u.asset_id=a.id
		WHERE (a.id,a.tenant_id,a.country,a.owner_id,a.resource_id)=($1,$2,'IN',$3,$4)
			AND a.purpose='DELIVERY_PHOTO' AND a.classification='CONFIDENTIAL'
			AND (a.object_key,a.checksum_sha256,a.content_type,a.size_bytes,a.created_at,a.upload_expires_at)=($5,$6,$7,$8,$9,$10)
			AND (u.created_at,u.expires_at)=(a.created_at,a.upload_expires_at)
			AND NOT EXISTS (SELECT FROM media.delivery_photo_storage_namespaces WHERE id=$11)
			AND NOT EXISTS (SELECT FROM media.delivery_photo_uploads WHERE asset_id=a.id)
			AND NOT EXISTS (SELECT FROM media.unused_delivery_photo_tombstones WHERE asset_id=a.id)
			AND NOT EXISTS (SELECT FROM media.bound_delivery_photo_restore_items WHERE asset_id=a.id)
			AND NOT EXISTS (SELECT FROM media.terminal_photo_restore_reconciliations WHERE asset_id=a.id)
		FOR UPDATE OF a,u NOWAIT`, r.AssetID, r.TenantID, e.OwnerID, e.TaskID, root, e.GrantSHA256, e.GrantContentType,
		e.GrantSizeBytes, e.GrantCreatedAt, e.GrantExpiresAt, r.NamespaceID).Scan(&current, &revision)
	if err != nil {
		return ErrVersionPurgeBlocked
	}
	if current == e.State && revision == e.Revision {
		return nil
	}
	if err := restoreLegacyTerminalPhotoPredecessor(ctx, tx, e, current, revision); err != nil {
		return err
	}
	status := "DELETED"
	if e.State == StateRejected {
		status = "QUARANTINED"
	}
	update, err := tx.Exec(ctx, `UPDATE media.assets SET status=$2,lifecycle_state=$3,version=$4,updated_at=$5,rejected_code=NULLIF($6,''),
		processing_source_sha256=NULLIF($9,'')
		WHERE id=$1 AND version=$7 AND lifecycle_state=$8`, r.AssetID, status, e.State, e.Revision, e.UpdatedAt, e.TerminalReason, revision, current,
		e.ProcessingSourceSHA256)
	if err != nil || update.RowsAffected() != 1 {
		return ErrVersionPurgeBlocked
	}
	return nil
}

func restoreLegacyTerminalPhotoPredecessor(ctx context.Context, tx pgx.Tx, e LegacyTerminalPhotoEvidence, state State, rev int64) error {
	var source string
	var uploaded *time.Time
	switch state {
	case StatePendingUpload:
		if rev != 1 || e.Job == nil && (e.UploadCompletedAt != nil || e.ProcessingSourceSHA256 != "") ||
			e.Job != nil && (!e.Job.hasReplaySchedule() || e.UploadCompletedAt == nil) {
			return ErrVersionPurgeBlocked
		}
	case StatePendingScan:
		if rev < 2 || rev != e.Revision-1 || e.Job == nil || e.UploadCompletedAt == nil || e.ProcessingSourceSHA256 == "" {
			return ErrVersionPurgeBlocked
		}
		source, uploaded = e.ProcessingSourceSHA256, e.UploadCompletedAt
	default:
		return ErrVersionPurgeBlocked
	}
	asset := e.Request.AssetID
	if err := checkPhotoRestoreScope(tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT FROM media.assets a JOIN media.upload_sessions u ON u.id=a.id AND u.asset_id=a.id
		WHERE a.id=$1 AND a.status='PENDING' AND a.ready_at IS NULL AND a.processed_at IS NULL AND a.rejected_code IS NULL
			AND a.private_processing_version IS NULL AND a.visual_processing_version IS NULL
			AND a.processing_source_sha256 IS NOT DISTINCT FROM NULLIF($2,'')
			AND u.completed_at IS NOT DISTINCT FROM $3 AND a.updated_at BETWEEN a.created_at AND $4
			AND NOT EXISTS (SELECT FROM media.legacy_terminal_photo_restore_reconciliations WHERE asset_id=a.id)
			AND NOT EXISTS (SELECT FROM media.upload_sessions other WHERE other.asset_id=a.id AND other.id<>u.id))`,
		asset, source, uploaded, e.UpdatedAt)); err != nil {
		return ErrVersionPurgeBlocked
	}
	if state == StatePendingUpload {
		return restoreLegacyTerminalPhotoUpload(ctx, tx, e)
	}
	var matched bool
	if err := tx.QueryRow(ctx, `SELECT true FROM media.processing_jobs
		WHERE (asset_id,tenant_id,country,owner_id,created_at)=($1,$2,'IN',$3,$4)
			AND completed_at IS NULL AND attempts<=$5 AND (lease_until IS NULL OR lease_until<=clock_timestamp())
		FOR UPDATE NOWAIT`, asset, e.Request.TenantID, e.OwnerID, e.Job.CreatedAt, e.Job.Attempts).Scan(&matched); err != nil || !matched {
		return ErrVersionPurgeBlocked
	}
	update, err := tx.Exec(ctx, `UPDATE media.processing_jobs SET attempts=$2,completed_at=$3,lease_token=NULL,lease_until=NULL,
		next_attempt_at=COALESCE($4,next_attempt_at)
		WHERE asset_id=$1 AND completed_at IS NULL`, asset, e.Job.Attempts, e.Job.CompletedAt, e.Job.NextAttemptAt)
	if err != nil || update.RowsAffected() != 1 {
		return ErrVersionPurgeBlocked
	}
	return nil
}

// Recreate only the completed row in the held owner transaction. No upload
// session with a completion or job from another history can be replaced.
func restoreLegacyTerminalPhotoUpload(ctx context.Context, tx pgx.Tx, e LegacyTerminalPhotoEvidence) error {
	asset := e.Request.AssetID
	if err := checkPhotoRestoreScope(tx.QueryRow(ctx, `SELECT NOT EXISTS (SELECT FROM media.processing_jobs WHERE asset_id=$1)`, asset)); err != nil {
		return ErrVersionPurgeBlocked
	}
	if e.Job == nil {
		return nil
	}
	job := e.Job
	updated, err := tx.Exec(ctx, `UPDATE media.upload_sessions SET completed_at=$2
		WHERE id=$1 AND asset_id=$1 AND completed_at IS NULL
			AND EXISTS (SELECT FROM media.assets a WHERE a.id=$1 AND a.updated_at<=LEAST($2::timestamptz,$3::timestamptz))`,
		asset, e.UploadCompletedAt, job.CreatedAt)
	if err != nil || updated.RowsAffected() != 1 {
		return ErrVersionPurgeBlocked
	}
	_, err = tx.Exec(ctx, `INSERT INTO media.processing_jobs
		(asset_id,tenant_id,country,owner_id,attempts,next_attempt_at,completed_at,created_at)
		VALUES($1,$2,'IN',$3,$4,$5,$6,$7)`, asset, e.Request.TenantID, e.OwnerID, job.Attempts, job.NextAttemptAt, job.CompletedAt, job.CreatedAt)
	if err != nil {
		return ErrVersionPurgeBlocked
	}
	return nil
}
