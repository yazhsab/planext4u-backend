//go:build integration

package booking

import (
	"context"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

// Test-only authority isolates booking persistence tests from media HTTP tests.
type bookingMediaAuthorityFunc func(context.Context, string, string, string, string, media.Purpose, ...string) error

func (authority bookingMediaAuthorityFunc) Validate(ctx context.Context, tenant, country, owner, id string, purpose media.Purpose, resources ...string) error {
	return authority(ctx, tenant, country, owner, id, purpose, resources...)
}
