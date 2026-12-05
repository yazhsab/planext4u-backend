package adminpolicy

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
)

// AuthorizeEmailDeliveryReview holds the current Communications decision
// through the restricted read. Policy writers take the corresponding locks.
func (s *Service) AuthorizeEmailDeliveryReview(ctx context.Context, tx pgx.Tx, p adminops.Principal) error {
	if tx == nil || p.Country != "IN" || !scope(p.TenantID, p.Country) || !identifier(p.SubjectID) {
		return adminops.ErrForbidden
	}
	if err := lockLivePolicy(ctx, tx, p.TenantID, p.Country); err != nil {
		return err
	}
	access, err := evaluate(ctx, tx, p.TenantID, p.Country, p.SubjectID, p.Roles)
	if err != nil {
		return err
	}
	if !access.Capabilities[adminops.CapabilitySupport] || !access.Allows(Communications, Read) {
		return adminops.ErrForbidden
	}
	return nil
}
