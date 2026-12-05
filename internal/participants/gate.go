package participants

import (
	"context"
	"github.com/jackc/pgx/v5"
)

// WithOperational holds the same tenant lock as participant lifecycle writes
// across a bounded external dispatch. Callers must supply a deadline and use the
// passed context for the provider request; an authority outage never invokes fn.
func (s *Service) WithOperational(ctx context.Context, tenant, region, subject string, fn func(context.Context) error) (bool, error) {
	if !validScope(tenant, region) || !identifier.MatchString(subject) || fn == nil {
		return false, ErrInvalid
	}
	if _, ok := ctx.Deadline(); !ok {
		return false, ErrInvalid
	}
	if s.pool.Config().MaxConns < 2 {
		return false, ErrUnavailable
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, "commercialgeo:"+tenant); err != nil {
		return false, err
	}
	var eligible bool
	if err = tx.QueryRow(ctx, `SELECT identity.participant_is_operational($1,$2,$3)`, tenant, region, subject).Scan(&eligible); err != nil {
		return false, err
	}
	if !eligible {
		return false, nil
	}
	if err = fn(ctx); err != nil {
		return true, err
	}
	return true, tx.Commit(ctx)
}
