package commercialgeo

import (
	"context"
	"github.com/yazhsab/planext4u-backend/internal/participantguard"
)

// EnableNewActivity is startup-only and fails closed on an unpaired schema.
func (s *Service) EnableNewActivity(ctx context.Context) error {
	if e := participantguard.NewActivityReady(ctx, s.pool); e != nil {
		return e
	}
	s.newActivity = true
	return nil
}
