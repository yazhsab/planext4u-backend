package media

import (
	"context"
	"math"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

type photoRestoreAdmissionRepository interface {
	photoRestoreScopeAvailable(context.Context, string, string) error
}

type photoRestoreQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

const photoRestoreScopeQuery = `SELECT media.bound_delivery_photo_restore_scope_available($1,$2)
	AND NOT EXISTS (SELECT 1 FROM media.bound_delivery_photo_restore_required_scopes() s
		WHERE s.tenant_id=$1 AND s.country=$2 AND NOT(s.namespace_id=ANY(COALESCE($3::uuid[],'{}'::uuid[]))))`

// SetPhotoRestoreCheckpoints receives authenticated and owner-released
// admissions at startup, before request handling begins.
func (repository *PostgresRepository) SetPhotoRestoreCheckpoints(checkpoints []PhotoRestoreCheckpoint) {
	repository.photoRestoreCheckpoints = make(map[string][]PhotoRestoreCheckpoint)
	for _, checkpoint := range checkpoints {
		key := checkpoint.TenantID.String() + ":" + checkpoint.Country
		repository.photoRestoreCheckpoints[key] = append(repository.photoRestoreCheckpoints[key], checkpoint)
	}
}

// SetPhotoRestorePinGuard installs the startup authority's bounded reread of
// its independently mounted incident. A rotation closes active photo routes.
func (repository *PostgresRepository) SetPhotoRestorePinGuard(guard func(context.Context) error) {
	repository.photoRestorePinGuard = guard
}

func (repository *PostgresRepository) photoRestoreScopeAvailable(ctx context.Context, tenant, country string) error {
	return repository.checkPhotoRestoreAdmission(ctx, repository.pool, tenant, country)
}

func (repository *PostgresRepository) checkPhotoRestoreAdmission(ctx context.Context, database photoRestoreQueryer, tenant, country string) error {
	if repository.photoRestorePinGuard != nil {
		if err := repository.photoRestorePinGuard(ctx); err != nil {
			return ErrDependency
		}
	}
	tenantID, err := uuid.Parse(tenant)
	if err != nil || !validCountry(country) {
		return ErrInvalidRequest
	}
	// Photo erasure and restore admission are India-only.
	if country != "IN" {
		return nil
	}
	checkpoints := repository.photoRestoreCheckpoints[tenantID.String()+":"+country]
	allowed := make([]uuid.UUID, 0, len(checkpoints))
	for _, checkpoint := range checkpoints {
		allowed = append(allowed, checkpoint.NamespaceID)
	}
	if err := checkPhotoRestoreScope(database.QueryRow(ctx, photoRestoreScopeQuery, tenantID, country, allowed)); err != nil {
		return err
	}
	for _, checkpoint := range checkpoints {
		if err := photoRestoreCheckpointReady(ctx, database, checkpoint); err != nil {
			return err
		}
	}
	return nil
}

func checkPhotoRestoreScope(row mediaRow) error {
	var available bool
	if err := row.Scan(&available); err != nil || !available {
		return ErrDependency
	}
	return nil
}

func (repository *PostgresRepository) PhotoRestoreAuthorityReady(ctx context.Context) error {
	return checkPhotoRestoreScope(repository.pool.QueryRow(ctx, `SELECT
		COALESCE(has_function_privilege(current_user,
			to_regprocedure('media.bound_delivery_photo_restore_scope_available(uuid,text)'), 'EXECUTE'), false)
		AND COALESCE(has_function_privilege(current_user,
			to_regprocedure('media.bound_delivery_photo_restore_checkpoint_ready(uuid,text,uuid,text,uuid,text,bigint,text,text,uuid)'), 'EXECUTE'), false)
		AND COALESCE(has_function_privilege(current_user,
			to_regprocedure('media.bound_delivery_photo_restore_required_scopes()'), 'EXECUTE'), false)
        AND COALESCE(has_function_privilege(current_user,
            to_regprocedure('media.terminal_photo_restore_receipts_ready(uuid,text,uuid,text,text)'), 'EXECUTE'), false)
        AND media.bound_delivery_photo_restore_guards_ready()`))
}

type PhotoRestoreScope struct {
	TenantID, NamespaceID uuid.UUID
	Country               string
}

func (repository *PostgresRepository) PhotoRestoreRequiredScopes(ctx context.Context) ([]PhotoRestoreScope, error) {
	const maxScopes = 32
	rows, err := repository.pool.Query(ctx, `SELECT tenant_id,country,namespace_id FROM media.bound_delivery_photo_restore_required_scopes() LIMIT $1`, maxScopes+1)
	if err != nil {
		return nil, ErrDependency
	}
	defer rows.Close()
	var scopes []PhotoRestoreScope
	for rows.Next() {
		var scope PhotoRestoreScope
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

// PhotoRestoreCheckpoint binds an independently pinned journal head and
// incident to the exact owner release required by a protected deployment.
type PhotoRestoreCheckpoint struct {
	PhotoRestoreScope
	JournalID, RestoreID                      uuid.UUID
	DescriptorSHA256, JournalDescriptorSHA256 string
	Ref                                       mediaerasurejournal.CheckpointRef
	InventorySHA256, TerminalReceiptsSHA256   string
}

func (repository *PostgresRepository) PhotoRestoreCheckpointReady(ctx context.Context, checkpoint PhotoRestoreCheckpoint) error {
	return photoRestoreCheckpointReady(ctx, repository.pool, checkpoint)
}

func photoRestoreCheckpointReady(ctx context.Context, database photoRestoreQueryer, checkpoint PhotoRestoreCheckpoint) error {
	if checkpoint.TenantID == uuid.Nil || checkpoint.NamespaceID == uuid.Nil || checkpoint.JournalID == uuid.Nil || checkpoint.RestoreID == uuid.Nil ||
		checkpoint.Country != "IN" || checkpoint.Ref.Generation == 0 || checkpoint.Ref.Generation > math.MaxInt64 ||
		!boundSignatureDigest(checkpoint.DescriptorSHA256) || !boundSignatureDigest(checkpoint.JournalDescriptorSHA256) ||
		!boundSignatureDigest(checkpoint.Ref.SHA256) || !boundSignatureDigest(checkpoint.InventorySHA256) ||
		checkpoint.TerminalReceiptsSHA256 != "" && !boundSignatureDigest(checkpoint.TerminalReceiptsSHA256) {
		return ErrInvalidRequest
	}
	return checkPhotoRestoreScope(database.QueryRow(ctx, `SELECT media.bound_delivery_photo_restore_checkpoint_ready($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		AND media.terminal_photo_restore_receipts_ready($1,$2,$3,$4,$11)`,
		checkpoint.TenantID, checkpoint.Country, checkpoint.NamespaceID, checkpoint.DescriptorSHA256, checkpoint.JournalID, checkpoint.JournalDescriptorSHA256,
		int64(checkpoint.Ref.Generation), checkpoint.Ref.SHA256, checkpoint.InventorySHA256, checkpoint.RestoreID, checkpoint.TerminalReceiptsSHA256))
}

func photoTerminalReceiptsReady(ctx context.Context, db photoRestoreQueryer, scope mediaerasurejournal.RestoreScope, expected string) error {
	return checkPhotoRestoreScope(db.QueryRow(ctx, `SELECT media.terminal_photo_restore_receipts_ready($1,$2,$3,$4,$5)`,
		scope.TenantID, scope.Country, scope.NamespaceID, scope.NamespaceSHA256, expected))
}
