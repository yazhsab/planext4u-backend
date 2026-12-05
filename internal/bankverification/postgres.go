package bankverification

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type PostgresRepository struct{ pool *pgxpool.Pool }

func NewPostgresRepository(pool *pgxpool.Pool) (*PostgresRepository, error) {
	if pool == nil {
		return nil, ErrInvalid
	}
	return &PostgresRepository{pool: pool}, nil
}
func (repository *PostgresRepository) Ready(ctx context.Context) error {
	var ready bool
	if err := repository.pool.QueryRow(ctx, `SELECT to_regclass('bankverification.events') IS NOT NULL
		AND (SELECT count(*) FROM information_schema.columns WHERE table_schema='bankverification' AND table_name='sessions'
			AND column_name IN ('destination_reference','verified_holder_name','verified_last4','verified_ifsc'))=4`).Scan(&ready); err != nil {
		return err
	}
	if !ready {
		return ErrUnavailable
	}
	return nil
}
func (repository *PostgresRepository) Create(ctx context.Context, record Record) error {
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	result, err := tx.Exec(ctx, `INSERT INTO bankverification.sessions (id,tenant_id,country,subject_id,application_role,reference,expected_name,status,expires_at,updated_at,revision) VALUES ($1,$2,$3,$4,$5,$6,$7,'CREATING',$8,$9,1) ON CONFLICT (id) DO NOTHING`, record.ID, record.Scope.TenantID, record.Scope.Country, record.Scope.Subject, record.Scope.Role, record.Reference, record.ExpectedName, record.ExpiresAt, record.UpdatedAt)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 1 {
		if err := appendEvent(ctx, tx, record, 1); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

const recordSelect = `SELECT id::text,tenant_id::text,country,subject_id::text,application_role,reference,expected_name,COALESCE(provider_id,''),status,expires_at,updated_at,revision,destination_reference FROM bankverification.sessions WHERE tenant_id=$1 AND country=$2 AND subject_id=$3 AND application_role=$4`

func scan(row pgx.Row) (Record, error) {
	var record Record
	err := row.Scan(&record.ID, &record.Scope.TenantID, &record.Scope.Country, &record.Scope.Subject, &record.Scope.Role, &record.Reference, &record.ExpectedName, &record.ProviderID, &record.Status, &record.ExpiresAt, &record.UpdatedAt, &record.Revision, &record.DestinationReference)
	if errors.Is(err, pgx.ErrNoRows) {
		return Record{}, ErrNotFound
	}
	return record, err
}
func (repository *PostgresRepository) Get(ctx context.Context, scope Scope, id string) (Record, error) {
	return scan(repository.pool.QueryRow(ctx, recordSelect+` AND id=$5`, scope.TenantID, scope.Country, scope.Subject, scope.Role, id))
}
func (repository *PostgresRepository) Current(ctx context.Context, scope Scope) (Record, error) {
	return scan(repository.pool.QueryRow(ctx, recordSelect+` ORDER BY created_at DESC,id DESC LIMIT 1`, scope.TenantID, scope.Country, scope.Subject, scope.Role))
}
func (repository *PostgresRepository) ByReference(ctx context.Context, scope Scope, reference string) (Record, error) {
	return scan(repository.pool.QueryRow(ctx, recordSelect+` AND reference=$5`, scope.TenantID, scope.Country, scope.Subject, scope.Role, reference))
}
func (repository *PostgresRepository) Save(ctx context.Context, record Record, revision int64) error {
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var holder, last4, ifsc any
	if proof := record.vendorReplacementEvidence; proof != nil {
		holder, last4, ifsc = proof.HolderName, proof.Last4, proof.IFSC
	}
	result, err := tx.Exec(ctx, `UPDATE bankverification.sessions
		SET provider_id=NULLIF($1,''),status=$2,expires_at=$3,updated_at=$4,revision=revision+1,destination_reference=$11,
		    verified_holder_name=$12,verified_last4=$13,verified_ifsc=$14
		WHERE id=$5 AND tenant_id=$6 AND country=$7 AND subject_id=$8 AND application_role=$9 AND revision=$10`,
		record.ProviderID, record.Status, record.ExpiresAt, record.UpdatedAt, record.ID, record.Scope.TenantID,
		record.Scope.Country, record.Scope.Subject, record.Scope.Role, revision, record.DestinationReference, holder, last4, ifsc)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return ErrConflict
	}
	if err := appendEvent(ctx, tx, record, revision+1); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
func appendEvent(ctx context.Context, tx pgx.Tx, record Record, revision int64) error {
	_, err := tx.Exec(ctx, `INSERT INTO bankverification.events (id,session_id,tenant_id,country,subject_id,application_role,revision,status,recorded_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`, uuid.NewString(), record.ID, record.Scope.TenantID, record.Scope.Country, record.Scope.Subject, record.Scope.Role, revision, record.Status, record.UpdatedAt)
	return err
}
