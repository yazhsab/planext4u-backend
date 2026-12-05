package wallet

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Creator privacy and budget locks precede wallet account/device locks. Ordinary
// engagement retains its existing transaction and needs no creator schema.
func (s *PostgresService) beginEngagementAccount(ctx context.Context, scope Scope, creator bool) (pgx.Tx, int64, error) {
	if !creator {
		return s.beginAccount(ctx, scope)
	}
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return nil, 0, e
	}
	for _, key := range []string{"commercialgeo:" + scope.TenantID, "telemetry:" + scope.TenantID, "social-audience:" + scope.TenantID + ":" + scope.Country, "social-policy:" + scope.TenantID + ":" + scope.Country} {
		if _, e = tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, key); e != nil {
			tx.Rollback(ctx)
			return nil, 0, e
		}
	}
	if _, e = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "creator-budget:"+scope.TenantID+":"+scope.Country+":"+scope.CustomerID); e != nil {
		tx.Rollback(ctx)
		return nil, 0, e
	}
	balance, e := lockWalletAccount(ctx, tx, scope, s.clock().UTC())
	if e != nil {
		tx.Rollback(ctx)
		return nil, 0, fmt.Errorf("lock creator wallet account: %w", e)
	}
	return tx, balance, nil
}

// completeCreatorCredit executes inside the exact append transaction. A lost
// application ACK cannot leave a real credit as an unreserved/expired claim.
func completeCreatorCredit(ctx context.Context, tx pgx.Tx, scope Scope, key, event, entry string) error {
	_, e := tx.Exec(ctx, `SELECT social.complete_creator_award($1,$2,$3,$4,$5,$6)`, scope.TenantID, scope.Country, scope.CustomerID, key, event, entry)
	return e
}
func (s *PostgresService) CreatorThresholdReady(ctx context.Context) error {
	var ready bool
	e := s.pool.QueryRow(ctx, `SELECT COALESCE(has_function_privilege(to_regprocedure('social.complete_creator_award(text,text,text,text,text,text)'),'EXECUTE'),false)AND social.creator_reward_credit_ready()`).Scan(&ready)
	if e != nil {
		return e
	}
	if !ready {
		return ErrInvalidRequest
	}
	return nil
}
