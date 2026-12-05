package booking

import (
	"context"
	"github.com/yazhsab/planext4u-backend/internal/participantguard"
)

func (s *PostgresService) EnableNewActivity(ctx context.Context) error {
	if e := s.newActivityReady(ctx); e != nil {
		return e
	}
	s.newActivity = true
	return nil
}
func (s *PostgresService) newActivityReady(ctx context.Context) error {
	return participantguard.NewActivityReady(ctx, s.pool)
}
