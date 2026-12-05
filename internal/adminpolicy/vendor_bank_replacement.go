package adminpolicy

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
)

func (s *Service) AuthorizeVendorBankReplacement(ctx context.Context, tx pgx.Tx, p adminops.Principal, c adminops.Change) error {
	if tx == nil || p.Country != "IN" || c.Country != p.Country || c.TenantID != p.TenantID ||
		!scope(p.TenantID, p.Country) || !identifier(p.SubjectID) || !identifier(c.RequestedBy) ||
		c.Status != adminops.StatusPending || p.SubjectID == c.RequestedBy ||
		p.SubjectID == c.Command.TargetID || c.RequestedBy == c.Command.TargetID ||
		!adminops.IsVendorBankReplacement(c.Command) {
		return adminops.ErrForbidden
	}
	return s.authorizeLiveOperation(ctx, tx, p, c)
}
