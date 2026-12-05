package fulfillment

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/participantguard"
)

func (s *PostgresService) EnableNewActivity(ctx context.Context) error {
	if e := participantguard.NewActivityReady(ctx, s.pool); e != nil {
		return e
	}
	s.newActivity = true
	return nil
}
func (s *PostgresService) lockNewActivity(ctx context.Context, tx pgx.Tx, a Actor) error {
	if !s.newActivity {
		return nil
	}
	for _, key := range []string{"organization:" + a.TenantID, "commercialgeo:" + a.TenantID} {
		if _, e := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, key); e != nil {
			return e
		}
	}
	return nil
}
func (s *PostgresService) authorizeNewActivity(ctx context.Context, tx pgx.Tx, a Actor) error {
	if !s.newActivity {
		return nil
	}
	e := participantguard.AuthorizeNewActivity(ctx, tx, a.TenantID, a.Country, a.Subject)
	if errors.Is(e, participantguard.ErrDenied) {
		return ErrForbidden
	}
	return e
}

func (s *PostgresService) newActivityReady(ctx context.Context) error {
	return participantguard.NewActivityReady(ctx, s.pool)
}
