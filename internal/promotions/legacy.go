package promotions

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// LegacyReady permits an unchanged legacy installation before the first
// governed publication. Publication is a durable compatibility boundary: an
// OFF restart must not revive a coincident legacy code after it was paused.
func (s *Service) LegacyReady(ctx context.Context) error {
	return legacyAllowed(ctx, s.pool, Scope{})
}

func LegacyAllowedInTransaction(ctx context.Context, tx pgx.Tx, scope Scope) error {
	if tx == nil || !validScope(scope) {
		return ErrInvalid
	}
	var installed bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('commerce.promotion_campaign_heads') IS NOT NULL OR to_regclass('commerce.promotion_publication_scopes') IS NOT NULL`).Scan(&installed); err != nil {
		return err
	}
	if !installed {
		return nil
	}
	if err := lock(ctx, tx, scope, false); err != nil {
		return err
	}
	return legacyAllowed(ctx, tx, scope)
}

type legacyQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func legacyAllowed(ctx context.Context, q legacyQuerier, scope Scope) error {
	var installed, allowed bool
	if err := q.QueryRow(ctx, `SELECT to_regclass('commerce.promotion_campaign_heads') IS NOT NULL OR to_regclass('commerce.promotion_publication_scopes') IS NOT NULL`).Scan(&installed); err != nil {
		return err
	}
	if !installed {
		return nil
	}
	if err := q.QueryRow(ctx, `SELECT NOT EXISTS(SELECT 1 FROM commerce.promotion_publication_scopes WHERE $1='' OR tenant_id::text=$1 AND country=$2)`, scope.TenantID, scope.Country).Scan(&allowed); err != nil {
		return err
	}
	if !allowed {
		return ErrInactive
	}
	return nil
}
