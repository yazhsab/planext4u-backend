package adminpolicy

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
)

func (s *Service) AuthorizeCarrierConsignment(ctx context.Context, tx pgx.Tx, p adminops.Principal, c adminops.Change) error {
	if tx == nil || !scope(p.TenantID, p.Country) || !identifier(p.SubjectID) || !identifier(c.RequestedBy) ||
		p.TenantID != c.TenantID || p.Country != c.Country || p.SubjectID == c.RequestedBy ||
		c.Risk != adminops.RiskHigh || c.Status != adminops.StatusPending || !adminops.IsCarrierConsignmentApproval(c.Command) {
		return adminops.ErrForbidden
	}
	return s.authorizeLiveOperation(ctx, tx, p, c)
}
