package media

import (
	"context"
	"math"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

type signatureRestoreAdmissionRepository interface {
	signatureRestoreScopeAvailable(context.Context, string, string) error
}

func (service *Service) authorizeSignatureRestoreScope(ctx context.Context, asset Asset) error {
	if asset.Purpose == PurposeDeliveryPhoto && asset.Country == "IN" {
		if repository, ok := service.repository.(photoRestoreAdmissionRepository); ok {
			return repository.photoRestoreScopeAvailable(ctx, asset.TenantID, asset.Country)
		}
	}
	if asset.Purpose == PurposeDeliverySignature {
		if repository, ok := service.repository.(signatureRestoreAdmissionRepository); ok {
			return repository.signatureRestoreScopeAvailable(ctx, asset.TenantID, asset.Country)
		}
	}
	return nil
}

type signatureRestoreQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

const signatureRestoreScopeQuery = `SELECT media.bound_delivery_signature_restore_scope_available($1,$2)
	AND NOT EXISTS (SELECT 1 FROM media.bound_delivery_signature_restore_required_scopes() s
		WHERE s.tenant_id=$1 AND s.country=$2 AND NOT(s.namespace_id=ANY(COALESCE($3::uuid[],'{}'::uuid[]))))`

// SetSignatureRestoreCheckpoints receives authenticated and owner-released
// admissions at startup, before request handling begins.
func (repository *PostgresRepository) SetSignatureRestoreCheckpoints(checkpoints []SignatureRestoreCheckpoint) {
	repository.restoreCheckpoints = make(map[string][]SignatureRestoreCheckpoint)
	for _, checkpoint := range checkpoints {
		key := checkpoint.TenantID.String() + ":" + checkpoint.Country
		repository.restoreCheckpoints[key] = append(repository.restoreCheckpoints[key], checkpoint)
	}
}

func (repository *PostgresRepository) signatureRestoreScopeAvailable(ctx context.Context, tenant, country string) error {
	return repository.checkSignatureRestoreAdmission(ctx, repository.pool, tenant, country)
}

func (repository *PostgresRepository) checkSignatureRestoreAdmission(ctx context.Context, database signatureRestoreQueryer, tenant, country string) error {
	tenantID, err := uuid.Parse(tenant)
	if err != nil || !validCountry(country) {
		return ErrInvalidRequest
	}
	// The restore registry supports IN and NG. Other valid delivery scopes
	// cannot have a bound erasure namespace in this schema.
	if country != "IN" && country != "NG" {
		return nil
	}
	checkpoints := repository.restoreCheckpoints[tenantID.String()+":"+country]
	allowed := make([]uuid.UUID, 0, len(checkpoints))
	for _, checkpoint := range checkpoints {
		allowed = append(allowed, checkpoint.NamespaceID)
	}
	if err := checkSignatureRestoreScope(database.QueryRow(ctx, signatureRestoreScopeQuery, tenantID, country, allowed)); err != nil {
		return err
	}
	for _, checkpoint := range checkpoints {
		if err := signatureRestoreCheckpointReady(ctx, database, checkpoint); err != nil {
			return err
		}
	}
	return nil
}

func checkSignatureRestoreScope(row mediaRow) error {
	var available bool
	if err := row.Scan(&available); err != nil || !available {
		return ErrDependency
	}
	return nil
}

func (repository *PostgresRepository) SignatureRestoreAuthorityReady(ctx context.Context) error {
	return checkSignatureRestoreScope(repository.pool.QueryRow(ctx, `SELECT
		COALESCE(has_function_privilege(current_user,
			to_regprocedure('media.bound_delivery_signature_restore_scope_available(uuid,text)'), 'EXECUTE'), false)
		AND COALESCE(has_function_privilege(current_user,
			to_regprocedure('media.bound_delivery_signature_restore_checkpoint_ready(uuid,text,uuid,text,uuid,text,bigint,text,text,uuid)'), 'EXECUTE'), false)
		AND COALESCE(has_function_privilege(current_user,
			to_regprocedure('media.bound_delivery_signature_restore_required_scopes()'), 'EXECUTE'), false)`))
}

type SignatureRestoreScope struct {
	TenantID, NamespaceID uuid.UUID
	Country               string
}

func (repository *PostgresRepository) SignatureRestoreRequiredScopes(ctx context.Context) ([]SignatureRestoreScope, error) {
	const maxScopes = 32
	rows, err := repository.pool.Query(ctx, `SELECT tenant_id,country,namespace_id FROM media.bound_delivery_signature_restore_required_scopes() LIMIT $1`, maxScopes+1)
	if err != nil {
		return nil, ErrDependency
	}
	defer rows.Close()
	var scopes []SignatureRestoreScope
	for rows.Next() {
		var scope SignatureRestoreScope
		if err := rows.Scan(&scope.TenantID, &scope.Country, &scope.NamespaceID); err != nil || len(scopes) == maxScopes {
			return nil, ErrDependency
		}
		scopes = append(scopes, scope)
	}
	if rows.Err() != nil {
		return nil, ErrDependency
	}
	return scopes, nil
}

// SignatureRestoreCheckpoint binds an independently pinned journal head and
// incident to the exact owner release required by a protected deployment.
type SignatureRestoreCheckpoint struct {
	SignatureRestoreScope
	JournalID, RestoreID                      uuid.UUID
	DescriptorSHA256, JournalDescriptorSHA256 string
	Ref                                       mediaerasurejournal.CheckpointRef
	InventorySHA256                           string
}

func (repository *PostgresRepository) SignatureRestoreCheckpointReady(ctx context.Context, checkpoint SignatureRestoreCheckpoint) error {
	return signatureRestoreCheckpointReady(ctx, repository.pool, checkpoint)
}

func signatureRestoreCheckpointReady(ctx context.Context, database signatureRestoreQueryer, checkpoint SignatureRestoreCheckpoint) error {
	if checkpoint.TenantID == uuid.Nil || checkpoint.NamespaceID == uuid.Nil || checkpoint.JournalID == uuid.Nil || checkpoint.RestoreID == uuid.Nil ||
		(checkpoint.Country != "IN" && checkpoint.Country != "NG") || checkpoint.Ref.Generation == 0 || checkpoint.Ref.Generation > math.MaxInt64 ||
		!boundSignatureDigest(checkpoint.DescriptorSHA256) || !boundSignatureDigest(checkpoint.JournalDescriptorSHA256) ||
		!boundSignatureDigest(checkpoint.Ref.SHA256) || !boundSignatureDigest(checkpoint.InventorySHA256) {
		return ErrInvalidRequest
	}
	return checkSignatureRestoreScope(database.QueryRow(ctx, `SELECT media.bound_delivery_signature_restore_checkpoint_ready($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		checkpoint.TenantID, checkpoint.Country, checkpoint.NamespaceID, checkpoint.DescriptorSHA256, checkpoint.JournalID, checkpoint.JournalDescriptorSHA256,
		int64(checkpoint.Ref.Generation), checkpoint.Ref.SHA256, checkpoint.InventorySHA256, checkpoint.RestoreID))
}
