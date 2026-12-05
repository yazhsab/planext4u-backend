package notification

import (
	"context"
	"errors"
	"sync"
	"time"
)

var ErrAuthorityUnavailable = errors.New("notification participant authority unavailable")

// ParticipantGuard serializes the authoritative decision and callback against
// lifecycle changes. Security/account-recovery messages deliberately bypass it.
type ParticipantGuard interface {
	WithOperational(context.Context, string, string, string, func(context.Context) error) (bool, error)
}
type participantGateState struct {
	mu         sync.RWMutex
	configured bool
	guard      ParticipantGuard
}

func (s *Service) SetParticipantGuard(guard ParticipantGuard) {
	s.participantGate.mu.Lock()
	defer s.participantGate.mu.Unlock()
	s.participantGate.configured = true
	s.participantGate.guard = guard
}
func (s *Service) withParticipant(ctx context.Context, purpose Purpose, tenant, region, subject string, fn func(context.Context) error) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if purpose == PurposeSecurity {
		return true, fn(ctx)
	}
	s.participantGate.mu.RLock()
	configured, guard := s.participantGate.configured, s.participantGate.guard
	s.participantGate.mu.RUnlock()
	// Legacy constructors remain usable in isolated tests; production installs an
	// explicit guard and an explicitly nil guard always fails closed.
	if !configured {
		return true, fn(ctx)
	}
	if guard == nil {
		return false, ErrAuthorityUnavailable
	}
	entered := false
	eligible, err := guard.WithOperational(ctx, tenant, region, subject, func(ctx context.Context) error { entered = true; return fn(ctx) })
	if err != nil && !entered {
		return false, ErrAuthorityUnavailable
	}
	return eligible, err
}
