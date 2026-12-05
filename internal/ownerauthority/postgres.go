package ownerauthority

import (
	"context"
	"errors"
	"time"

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
	if ctx == nil {
		return ErrInvalid
	}
	var ready bool
	if err := repository.pool.QueryRow(ctx, `SELECT to_regclass('local_verticals.owner_verification_sessions') IS NOT NULL AND to_regclass('local_verticals.owner_verification_events') IS NOT NULL AND EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema='local_verticals' AND table_name='owner_verifications' AND column_name='valid_until')`).Scan(&ready); err != nil {
		return err
	}
	if !ready {
		return ErrUnavailable
	}
	return nil
}
func ownerLock(ctx context.Context, tx pgx.Tx, scope Scope) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, scope.TenantID+":"+scope.Country+":"+scope.Subject+":owner-verification")
	return err
}
func (repository *PostgresRepository) Create(ctx context.Context, record Record) error {
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := ownerLock(ctx, tx, record.Scope); err != nil {
		return err
	}
	result, err := tx.Exec(ctx, `INSERT INTO local_verticals.owner_verification_sessions(id,tenant_id,country,owner_identity_id,legal_name_fingerprint,status,expires_at,revision,created_at,updated_at) VALUES($1,$2,$3,$4,$5,'CREATING',$6,1,$7,$7) ON CONFLICT(id) DO NOTHING`, record.ID, record.Scope.TenantID, record.Scope.Country, record.Scope.Subject, record.NameFingerprint, record.ExpiresAt, record.CreatedAt)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 1 {
		if err := ownerEvent(ctx, tx, record, 1); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

const ownerSelect = `SELECT id::text,tenant_id::text,country,owner_identity_id::text,legal_name_fingerprint,COALESCE(provider_id,''),status,COALESCE(attestation_reference,''),expires_at,valid_until,revision,created_at,updated_at FROM local_verticals.owner_verification_sessions`

func scanRecord(row pgx.Row) (Record, error) {
	var value Record
	err := row.Scan(&value.ID, &value.Scope.TenantID, &value.Scope.Country, &value.Scope.Subject, &value.NameFingerprint, &value.ProviderID, &value.Status, &value.Reference, &value.ExpiresAt, &value.VerifiedUntil, &value.Revision, &value.CreatedAt, &value.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Record{}, ErrNotFound
	}
	return value, err
}
func (repository *PostgresRepository) Get(ctx context.Context, scope Scope, id string) (Record, error) {
	return scanRecord(repository.pool.QueryRow(ctx, ownerSelect+` WHERE tenant_id=$1 AND country=$2 AND owner_identity_id=$3 AND id=$4`, scope.TenantID, scope.Country, scope.Subject, id))
}
func (repository *PostgresRepository) Current(ctx context.Context, scope Scope) (Record, error) {
	return scanRecord(repository.pool.QueryRow(ctx, ownerSelect+` WHERE tenant_id=$1 AND country=$2 AND owner_identity_id=$3 ORDER BY sequence DESC LIMIT 1`, scope.TenantID, scope.Country, scope.Subject))
}
func (repository *PostgresRepository) Save(ctx context.Context, record Record, revision int64) error {
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := ownerLock(ctx, tx, record.Scope); err != nil {
		return err
	}
	previous, err := scanRecord(tx.QueryRow(ctx, ownerSelect+` WHERE id=$1 AND tenant_id=$2 AND country=$3 AND owner_identity_id=$4 FOR UPDATE`, record.ID, record.Scope.TenantID, record.Scope.Country, record.Scope.Subject))
	if err != nil {
		return err
	}
	if previous.Revision != revision || previous.NameFingerprint != record.NameFingerprint {
		return ErrConflict
	}
	if _, err := tx.Exec(ctx, `UPDATE local_verticals.owner_verification_sessions SET provider_id=NULLIF($1,''),status=$2,attestation_reference=NULLIF($3,''),expires_at=$4,valid_until=$5,revision=revision+1,updated_at=$6 WHERE id=$7`, record.ProviderID, record.Status, record.Reference, record.ExpiresAt, record.VerifiedUntil, record.UpdatedAt, record.ID); err != nil {
		return err
	}
	if record.Status == "VERIFIED" {
		var latest bool
		if err := tx.QueryRow(ctx, `SELECT NOT EXISTS(SELECT 1 FROM local_verticals.owner_verification_sessions newer WHERE newer.tenant_id=$1 AND newer.country=$2 AND newer.owner_identity_id=$3 AND newer.sequence>(SELECT sequence FROM local_verticals.owner_verification_sessions WHERE id=$4))`, record.Scope.TenantID, record.Scope.Country, record.Scope.Subject, record.ID).Scan(&latest); err != nil {
			return err
		}
		if latest {
			if _, err := tx.Exec(ctx, `INSERT INTO local_verticals.owner_verifications(tenant_id,country,owner_identity_id,status,evidence_reference,verified_by_identity_id,verified_at,valid_until,provider_session_id) VALUES($1,$2,$3,'VERIFIED',$4,NULL,$5,$6,$7) ON CONFLICT(tenant_id,country,owner_identity_id) DO UPDATE SET status='VERIFIED',evidence_reference=EXCLUDED.evidence_reference,verified_by_identity_id=NULL,verified_at=EXCLUDED.verified_at,valid_until=EXCLUDED.valid_until,provider_session_id=EXCLUDED.provider_session_id`, record.Scope.TenantID, record.Scope.Country, record.Scope.Subject, record.Reference, record.UpdatedAt, record.VerifiedUntil, record.ID); err != nil {
				return err
			}
		}
	} else if record.Status == "REJECTED" || record.Status == "REVOKED" || record.Status == "EXPIRED" {
		status := "REVOKED"
		if record.Status == "EXPIRED" {
			status = "EXPIRED"
		}
		if _, err := tx.Exec(ctx, `UPDATE local_verticals.owner_verifications SET status=$1,valid_until=LEAST(COALESCE(valid_until,$2),$2) WHERE tenant_id=$3 AND country=$4 AND owner_identity_id=$5 AND provider_session_id=$6`, status, record.UpdatedAt, record.Scope.TenantID, record.Scope.Country, record.Scope.Subject, record.ID); err != nil {
			return err
		}
	}
	if previous.Status != record.Status || previous.Reference != record.Reference || !sameTime(previous.VerifiedUntil, record.VerifiedUntil) {
		if err := ownerEvent(ctx, tx, record, revision+1); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
func sameTime(one, two *time.Time) bool {
	if one == nil || two == nil {
		return one == two
	}
	return one.Equal(*two)
}
func ownerEvent(ctx context.Context, tx pgx.Tx, record Record, revision int64) error {
	_, err := tx.Exec(ctx, `INSERT INTO local_verticals.owner_verification_events(id,session_id,tenant_id,country,owner_identity_id,revision,status,recorded_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, uuid.NewString(), record.ID, record.Scope.TenantID, record.Scope.Country, record.Scope.Subject, revision, record.Status, record.UpdatedAt)
	return err
}
func (repository *PostgresRepository) Candidates(ctx context.Context, before time.Time, limit int) ([]Record, error) {
	rows, err := repository.pool.Query(ctx, ownerSelect+` WHERE status IN ('CREATING','PENDING','VERIFIED') AND COALESCE(last_checked_at,created_at)<=$1 ORDER BY COALESCE(last_checked_at,created_at),sequence LIMIT $2`, before, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := []Record{}
	for rows.Next() {
		value, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}
func (repository *PostgresRepository) Checked(ctx context.Context, scope Scope, id string, now time.Time) error {
	_, err := repository.pool.Exec(ctx, `UPDATE local_verticals.owner_verification_sessions SET last_checked_at=GREATEST(COALESCE(last_checked_at,$1),$1) WHERE id=$2 AND tenant_id=$3 AND country=$4 AND owner_identity_id=$5`, now, id, scope.TenantID, scope.Country, scope.Subject)
	return err
}

func (repository *PostgresRepository) Expire(ctx context.Context, now time.Time, limit int) (int, error) {
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, ownerSelect+` WHERE ((status IN ('CREATING','PENDING') AND expires_at<=$1) OR (status='VERIFIED' AND (valid_until IS NULL OR valid_until<=$1))) ORDER BY updated_at,sequence LIMIT $2 FOR UPDATE SKIP LOCKED`, now, limit)
	if err != nil {
		return 0, err
	}
	expired := []Record{}
	for rows.Next() {
		value, err := scanRecord(rows)
		if err != nil {
			rows.Close()
			return 0, err
		}
		expired = append(expired, value)
	}
	rows.Close()
	if rows.Err() != nil {
		return 0, rows.Err()
	}
	for _, record := range expired {
		if _, err := tx.Exec(ctx, `UPDATE local_verticals.owner_verification_sessions SET status='EXPIRED',revision=revision+1,valid_until=NULL,updated_at=$1 WHERE id=$2`, now, record.ID); err != nil {
			return 0, err
		}
		record.Status, record.UpdatedAt = "EXPIRED", now
		if err := ownerEvent(ctx, tx, record, record.Revision+1); err != nil {
			return 0, err
		}
	}
	// Historical rows with no attested validity are invalid; never invent a TTL.
	result, err := tx.Exec(ctx, `WITH candidates AS(SELECT tenant_id,country,owner_identity_id FROM local_verticals.owner_verifications WHERE status='VERIFIED' AND (valid_until IS NULL OR valid_until<=$1) ORDER BY verified_at LIMIT $2 FOR UPDATE SKIP LOCKED) UPDATE local_verticals.owner_verifications v SET status='EXPIRED' FROM candidates c WHERE v.tenant_id=c.tenant_id AND v.country=c.country AND v.owner_identity_id=c.owner_identity_id`, now, limit)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return len(expired) + int(result.RowsAffected()), nil
}
