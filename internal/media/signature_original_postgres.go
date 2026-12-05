package media

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func (repository *PostgresRepository) SignatureOriginalAuthorityReady(ctx context.Context) error {
	var ready bool
	if err := repository.pool.QueryRow(ctx, `SELECT
		COALESCE(has_function_privilege(current_user,
			to_regprocedure('media.read_delivery_signature_original_storage(uuid,text,uuid,uuid,uuid)'), 'EXECUTE'), false)
		AND COALESCE(has_function_privilege(current_user,
			to_regprocedure('media.delivery_signature_original_scope_required(uuid,text)'), 'EXECUTE'), false)`).Scan(&ready); err != nil || !ready {
		return ErrDependency
	}
	return nil
}

func (repository *PostgresRepository) SignatureOriginalReady(ctx context.Context, binding SignatureOriginalBinding) error {
	fingerprint, err := binding.Fingerprint()
	if err != nil {
		return err
	}
	var ready bool
	if err := repository.pool.QueryRow(ctx, `SELECT media.delivery_signature_original_namespace_ready($1,$2,$3,$4)`,
		binding.TenantID, binding.Country, binding.GenerationID, fingerprint).Scan(&ready); err != nil || !ready {
		return ErrDependency
	}
	return nil
}

func (repository *PostgresRepository) signatureOriginalScopeRequired(ctx context.Context, tenantID, country string) (bool, error) {
	if _, err := uuid.Parse(tenantID); err != nil {
		return false, ErrInvalidRequest
	}
	var required bool
	if err := repository.pool.QueryRow(ctx, `SELECT media.delivery_signature_original_scope_required($1,$2)`, tenantID, country).Scan(&required); err != nil {
		return false, ErrDependency
	}
	return required, nil
}

func (repository *PostgresRepository) createSignatureOriginal(ctx context.Context, asset Asset, generation uuid.UUID, fingerprint string) error {
	return signatureOriginalCommand(repository.pool.QueryRow(ctx, `SELECT media.create_delivery_signature_original_upload($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		asset.TenantID, asset.Country, asset.OwnerID, asset.ResourceID, asset.ID, generation, fingerprint,
		asset.ContentType, asset.SHA256, asset.SizeBytes, asset.CreatedAt, asset.UploadExpiresAt))
}

func (repository *PostgresRepository) readSignatureOriginal(ctx context.Context, asset Asset) (*signatureOriginalRecord, error) {
	var record signatureOriginalRecord
	err := repository.pool.QueryRow(ctx, `SELECT namespace_id,descriptor_sha256,original_key,grant_created_at,grant_expires_at,
		provider_version_id,provider_checksum_sha256,sealed_at FROM media.read_delivery_signature_original_storage($1,$2,$3,$4,$5)`,
		asset.TenantID, asset.Country, asset.OwnerID, asset.ResourceID, asset.ID).
		Scan(&record.namespaceID, &record.fingerprint, &record.key, &record.createdAt, &record.expiresAt, &record.versionID, &record.checksum, &record.sealedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, ErrDependency
	}
	return &record, nil
}

func (repository *PostgresRepository) sealSignatureOriginal(ctx context.Context, asset Asset, record signatureOriginalRecord, version SignatureOriginalVersion) error {
	return signatureOriginalCommand(repository.pool.QueryRow(ctx, `SELECT media.seal_delivery_signature_original_upload($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		asset.TenantID, asset.Country, asset.OwnerID, asset.ResourceID, asset.ID, record.namespaceID, record.fingerprint, version.VersionID, version.Metadata.SHA256))
}

func (repository *PostgresRepository) closeSignatureOriginal(ctx context.Context, asset Asset, record signatureOriginalRecord, state State, reason string) error {
	return signatureOriginalCommand(repository.pool.QueryRow(ctx, `SELECT media.close_delivery_signature_original_upload($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		asset.TenantID, asset.Country, asset.OwnerID, asset.ResourceID, asset.ID, record.namespaceID, record.fingerprint, asset.Version, string(state), nullableString(reason)))
}

func signatureOriginalCommand(row pgx.Row) error {
	var applied bool
	if err := row.Scan(&applied); err != nil {
		return ErrDependency
	}
	if !applied {
		return ErrConflict
	}
	return nil
}
