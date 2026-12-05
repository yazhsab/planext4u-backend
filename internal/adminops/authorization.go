package adminops

import (
	"context"
	"errors"
	"sync"
)

var ErrAuthorizationUnavailable = errors.New("live administrative authorization is unavailable")

// Authorizer replaces session-era roles/capabilities with a live, scoped
// decision. Implementations must never obtain authority from Command.Payload.
type Authorizer interface {
	Authorize(context.Context, string, Principal, Change) (Principal, error)
}

type authorizationState struct {
	mu         sync.RWMutex
	configured bool
	value      Authorizer
}

func (s *authorizationState) set(value Authorizer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.configured = true
	s.value = value
}
func (s *authorizationState) hasAuthorizer() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.value != nil
}
func (s *authorizationState) check(ctx context.Context, phase string, p Principal, c Change) (Principal, error) {
	s.mu.RLock()
	configured, value := s.configured, s.value
	s.mu.RUnlock()
	// Constructors retain legacy compatibility for isolated old tests. Production
	// explicitly installs a live authorizer; explicitly nil is always deny-all.
	if !configured {
		return p, nil
	}
	if value == nil {
		return p, ErrForbidden
	}
	current, err := value.Authorize(ctx, phase, p, c)
	if err != nil {
		if errors.Is(err, ErrForbidden) || errors.Is(err, ErrFreshMFARequired) || errors.Is(err, ErrInvalidRequest) {
			return p, err
		}
		return p, ErrAuthorizationUnavailable
	}
	if current.TenantID != p.TenantID || current.Country != p.Country || current.SubjectID != p.SubjectID || current.Capabilities == nil {
		return p, ErrForbidden
	}
	current.AuthenticatedAt = p.AuthenticatedAt
	current.AuthMethods = append([]string{}, p.AuthMethods...)
	return current, nil
}
func (s *Service) SetAuthorizer(value Authorizer)         { s.authz.set(value) }
func (s *PostgresService) SetAuthorizer(value Authorizer) { s.authz.set(value) }
