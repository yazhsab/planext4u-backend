package audiences

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// RunOnce owns an entire generation in one transaction. Row locking with SKIP
// LOCKED prevents concurrent recomputation; a crash before commit leaves the
// previous complete generation and persisted due time for another process.
func (s *Service) RunOnce(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	now := s.clock().UTC()
	var id, tenant, country string
	err = tx.QueryRow(ctx, `SELECT id::text,tenant_id::text,country FROM configuration.audience_groups WHERE enabled AND kind='DYNAMIC' AND next_run_at<=$1 ORDER BY next_run_at,id LIMIT 1 FOR UPDATE SKIP LOCKED`, now).Scan(&id, &tenant, &country)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	g, err := readGroup(ctx, tx, tenant, country, id, false)
	if err != nil {
		return true, err
	}
	if g.Rule == nil {
		return true, ErrUnavailable
	}
	members, err := evaluate(ctx, tx, tenant, country, *g.Rule, now)
	if err == nil {
		err = replaceMembers(ctx, tx, tenant, country, g, members, "scheduled", now)
	}
	if err == nil {
		return true, tx.Commit(ctx)
	}
	tx.Rollback(ctx)
	// A failure never publishes stale members as a successful generation. A
	// bounded durable backoff avoids a tight failing cron loop after restart.
	recordCtx, recordCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer recordCancel()
	if failureErr := s.recordFailure(recordCtx, tenant, country, g, now); failureErr != nil {
		return true, failureErr
	}
	return true, ErrUnavailable
}
func (s *Service) recordFailure(ctx context.Context, tenant, country string, g Audience, now time.Time) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Releasing the failed evaluation can let a different worker claim the
	// same due time. Only the first worker to reschedule it records a failure.
	result, err := tx.Exec(ctx, `UPDATE configuration.audience_groups
		SET last_error_code='EVALUATION_FAILED',next_run_at=$4,updated_at=$5
		WHERE tenant_id=$1 AND country=$2 AND id=$3 AND enabled AND kind='DYNAMIC'
		AND revision=$6 AND membership_revision=$7 AND next_run_at=$8 AND next_run_at<=$5`,
		tenant, country, g.ID, now.Add(time.Minute), now, g.Revision, g.MembershipRevision, g.NextRunAt)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return nil
	}
	_, err = tx.Exec(ctx, `INSERT INTO configuration.audience_runs(id,audience_id,tenant_id,country,rule_revision,generation,status,member_count,added_count,removed_count,error_code,change_id,computed_at) VALUES($1,$2,$3,$4,$5,$6,'FAILED',0,0,0,'EVALUATION_FAILED','scheduled',$7)`, uuid.NewString(), g.ID, tenant, country, g.Revision, g.MembershipRevision, now)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}
