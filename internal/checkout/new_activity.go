package checkout

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/participantguard"
)

func (s *PostgresStore) EnableNewActivity(ctx context.Context) error {
	if e := participantguard.NewActivityReady(ctx, s.pool); e != nil {
		return e
	}
	s.newActivity = true
	return nil
}
func (s *PostgresStore) authorizeNewActivity(ctx context.Context, tx pgx.Tx, scope Scope, q Quote) error {
	if !s.newActivity {
		return nil
	}
	subjects := []string{scope.CustomerID}
	for _, line := range q.Items {
		subjects = append(subjects, line.VendorID)
	}
	e := participantguard.AuthorizeNewActivity(ctx, tx, scope.TenantID, scope.Country, subjects...)
	if errors.Is(e, participantguard.ErrDenied) {
		return ErrCommercialTerms
	}
	return e
}

func (s *PostgresStore) newActivityReady(ctx context.Context) error {
	return participantguard.NewActivityReady(ctx, s.pool)
}
