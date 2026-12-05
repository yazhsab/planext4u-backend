package media

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

func (r *PostgresRepository) DeliveryPhotoAuthorityReady(ctx context.Context) error {
	var ready bool
	err := r.pool.QueryRow(ctx, `SELECT COALESCE(has_function_privilege(current_user,to_regprocedure('media.read_delivery_photo_storage(uuid,text,uuid,uuid,uuid)'),'EXECUTE'),false)
		AND COALESCE(has_function_privilege(current_user,to_regprocedure('media.delivery_photo_storage_scope_required(uuid,text)'),'EXECUTE'),false)
		AND media.delivery_photo_storage_scope_required('00000000-0000-0000-0000-000000000000'::uuid,'IN') IS NOT NULL`).Scan(&ready)
	if err != nil || !ready {
		return ErrDependency
	}
	return nil
}

func (r *PostgresRepository) DeliveryPhotoStorageReady(ctx context.Context, b DeliveryPhotoStorageBinding) error {
	fingerprint, err := b.Fingerprint()
	if err != nil {
		return err
	}
	var ready bool
	if err = r.pool.QueryRow(ctx, `SELECT media.delivery_photo_storage_namespace_ready($1,$2,$3,$4)
		AND COALESCE(has_function_privilege(current_user,
			to_regprocedure('media.expire_abandoned_delivery_photo_grants(uuid,uuid,text)'), 'EXECUTE'), false)`,
		b.TenantID, b.Country, b.GenerationID, fingerprint).Scan(&ready); err != nil || !ready {
		return ErrDependency
	}
	return nil
}

// ExpireAbandonedDeliveryPhotoGrants closes a bounded batch under the current
// restore admission. Existing grant and storage provenance remain immutable.
func (r *PostgresRepository) ExpireAbandonedDeliveryPhotoGrants(ctx context.Context, binding DeliveryPhotoStorageBinding) (int, error) {
	fingerprint, err := binding.Fingerprint()
	if ctx == nil || err != nil {
		return 0, ErrInvalidRequest
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return 0, ErrDependency
	}
	defer tx.Rollback(ctx)
	tenant := binding.TenantID.String()
	if err := r.checkPhotoRestoreAdmission(ctx, tx, tenant, binding.Country); err != nil {
		return 0, err
	}
	var count int
	if err := tx.QueryRow(ctx, `SELECT media.expire_abandoned_delivery_photo_grants($1,$2,$3)`,
		binding.TenantID, binding.GenerationID, fingerprint).Scan(&count); err != nil {
		return 0, ErrDependency
	}
	if err := r.checkPhotoRestoreAdmission(ctx, tx, tenant, binding.Country); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, ErrDependency
	}
	return count, nil
}

func (r *PostgresRepository) deliveryPhotoScopeRequired(ctx context.Context, tenant, country string) (bool, error) {
	var required bool
	if err := r.pool.QueryRow(ctx, `SELECT media.delivery_photo_storage_scope_required($1,$2)`, tenant, country).Scan(&required); err != nil {
		return false, ErrDependency
	}
	return required, nil
}

func (r *PostgresRepository) createDeliveryPhoto(ctx context.Context, a Asset, b DeliveryPhotoStorageBinding) error {
	fingerprint, err := b.Fingerprint()
	if err != nil {
		return err
	}
	return signatureOriginalCommand(r.pool.QueryRow(ctx, `SELECT media.create_delivery_photo_upload($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, a.TenantID, a.Country, a.OwnerID, a.ResourceID, a.ID, b.GenerationID, fingerprint, a.ContentType, a.SHA256, a.SizeBytes, a.CreatedAt, a.UploadExpiresAt))
}

func (r *PostgresRepository) readDeliveryPhoto(ctx context.Context, a Asset) (*deliveryPhotoRecord, error) {
	var b deliveryPhotoRecord
	err := r.pool.QueryRow(ctx, `SELECT namespace_id,descriptor_sha256,original_key,grant_content_type,grant_size_bytes,grant_checksum_sha256,grant_created_at,grant_expires_at,
		original_version_id,queued_at,derived_version_id,derived_checksum_sha256,derived_content_type,derived_size_bytes,sealed_at,terminal_state,terminal_reason,closed_at
		FROM media.read_delivery_photo_storage($1,$2,$3,$4,$5)`, a.TenantID, a.Country, a.OwnerID, a.ResourceID, a.ID).
		Scan(&b.namespace, &b.fingerprint, &b.key, &b.kind, &b.size, &b.checksum, &b.created, &b.expires, &b.original, &b.queued, &b.derived, &b.derivedSHA, &b.derivedKind, &b.derivedSize, &b.sealed, &b.terminal, &b.reason, &b.closed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, ErrDependency
	}
	return &b, nil
}

func (r *PostgresRepository) queueDeliveryPhoto(ctx context.Context, a Asset, b deliveryPhotoRecord, v DeliveryPhotoVersion) error {
	if !metadataMatches(a, v.Metadata) || !validSignatureOriginalVersionID(v.VersionID) {
		return ErrInvalidRequest
	}
	return signatureOriginalCommand(r.pool.QueryRow(ctx, `SELECT media.queue_delivery_photo_upload($1,$2,$3,$4,$5,$6,$7,$8)`, a.TenantID, a.Country, a.OwnerID, a.ResourceID, a.ID, b.namespace, b.fingerprint, v.VersionID))
}

func (r *PostgresRepository) finishDeliveryPhoto(ctx context.Context, a Asset, b deliveryPhotoRecord, j ProcessingJob, v DeliveryPhotoVersion) error {
	if b.original == nil || !processingScope(a, j) || j.Attempts < 1 || !validSignatureOriginalVersionID(v.VersionID) || !validMetadata(v.Metadata, PurposeDeliveryPhoto) {
		return ErrDependency
	}
	return signatureOriginalCommand(r.pool.QueryRow(ctx, `SELECT media.finish_delivery_photo_upload($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`, a.TenantID, a.Country, a.OwnerID, a.ResourceID, a.ID, b.namespace, b.fingerprint, j.Token, *b.original, v.VersionID, v.Metadata.SHA256, v.Metadata.ContentType, v.Metadata.SizeBytes))
}

func (r *PostgresRepository) closeDeliveryPhoto(ctx context.Context, a Asset, b deliveryPhotoRecord, j *ProcessingJob, state State, reason string) error {
	var token any
	if j != nil {
		if !processingScope(a, *j) || j.Attempts < 1 {
			return ErrInvalidRequest
		}
		token = j.Token
	}
	return signatureOriginalCommand(r.pool.QueryRow(ctx, `SELECT media.close_delivery_photo_upload($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, a.TenantID, a.Country, a.OwnerID, a.ResourceID, a.ID, b.namespace, b.fingerprint, a.Version, token, string(state), nullableString(reason)))
}
