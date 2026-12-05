package identity

import (
	"context"
	"fmt"
	"github.com/jackc/pgx/v5"
	"time"
)

// Deletion denial is independent of a cleanup worker. An account cannot regain
// authority because the worker is delayed or an application clock is stale.
func rejectEffectiveDeletion(ctx context.Context, q queryRower, identityID string) error {
	var due bool
	if err := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM identity.account_deletion_requests WHERE identity_id=$1 AND(status='COMPLETED' OR status='SCHEDULED' AND effective_at<=clock_timestamp()))`, identityID).Scan(&due); err != nil {
		return fmt.Errorf("check effective account deletion: %w", err)
	}
	if due {
		return ErrForbidden
	}
	return nil
}

// Existing identity/privacy writers take this same tenant lock. Take it before
// session/refresh row locks to preserve a single order and re-read after waits.
func identityAuthenticationGate(ctx context.Context, tx pgx.Tx, tenant string, write bool) error {
	sql := `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`
	if write {
		sql = `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`
	}
	if _, err := tx.Exec(ctx, sql, "commercialgeo:"+tenant); err != nil {
		return fmt.Errorf("lock current identity authority: %w", err)
	}
	return nil
}
func (r *MemoryRepository) deletionEffectiveLocked(identityID string, now time.Time) bool {
	d, ok := r.deletions[identityID]
	return ok && (d.Status == "COMPLETED" || d.Status == "SCHEDULED" && !now.Before(d.EffectiveAt))
}
