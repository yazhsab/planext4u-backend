package qcommerce

import "context"

// Explicit paired startup only; the embedded geography authority also denies
// unavailable vendors/customers on prospective route authorization.
func (s *Service) EnableNewActivity(ctx context.Context) error {
	if e := s.geo.EnableNewActivity(ctx); e != nil {
		return e
	}
	s.newActivity = true
	return nil
}
