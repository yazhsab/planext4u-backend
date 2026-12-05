package booking

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/participantguard"
)

// SetParticipantAuthority is installed at startup by the production runtime.
func (s *PostgresService) SetParticipantAuthority(a participantguard.Authorizer) error {
	if a == nil {
		return ErrInvalidRequest
	}
	s.participants = a
	return nil
}
func (s *PostgresService) authorizeParticipants(ctx context.Context, tx pgx.Tx, t, c string, subjects ...string) error {
	if s.newActivity {
		if e := participantguard.AuthorizeNewActivity(ctx, tx, t, c, subjects...); e != nil {
			if errors.Is(e, participantguard.ErrDenied) {
				return ErrForbidden
			}
			return e
		}
	}
	if s.participants == nil {
		return nil
	}
	e := s.participants(ctx, tx, t, c, subjects...)
	if errors.Is(e, participantguard.ErrDenied) {
		return ErrForbidden
	}
	return e
}
