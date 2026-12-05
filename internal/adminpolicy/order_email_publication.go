package adminpolicy

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
)

func (s *Service) AuthorizeOrderEmailPublication(ctx context.Context, tx pgx.Tx, p adminops.Principal, c adminops.Change) error {
	if tx == nil || p.Country != "IN" || !scope(p.TenantID, p.Country) || !identifier(p.SubjectID) ||
		p.TenantID != c.TenantID || p.Country != c.Country || p.SubjectID == c.RequestedBy ||
		!adminops.IsOrderEmailPublication(c.Command) || c.Status != adminops.StatusPending {
		return adminops.ErrForbidden
	}
	return s.authorizeLiveOperation(ctx, tx, p, c)
}
