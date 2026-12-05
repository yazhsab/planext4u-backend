package adminpolicy

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
)

func (s *Service) AuthorizeAdCashMutation(ctx context.Context, tx pgx.Tx, p adminops.Principal, c adminops.Change) error {
	if tx == nil || !scope(p.TenantID, p.Country) || !identifier(p.SubjectID) || !identifier(c.RequestedBy) ||
		p.TenantID != c.TenantID || p.Country != c.Country || p.SubjectID == c.RequestedBy || c.Status != adminops.StatusPending ||
		!adminops.IsAdCashReconciliation(c.Command) {
		return adminops.ErrForbidden
	}
	return s.authorizeLiveOperation(ctx, tx, p, c)
}

func (s *Service) AuthorizeAdCashRead(ctx context.Context, tx pgx.Tx, p adminops.Principal) error {
	if tx == nil || !scope(p.TenantID, p.Country) || !identifier(p.SubjectID) {
		return adminops.ErrForbidden
	}
	if err := lockLivePolicy(ctx, tx, p.TenantID, p.Country); err != nil {
		return err
	}
	a, err := evaluate(ctx, tx, p.TenantID, p.Country, p.SubjectID, p.Roles)
	if err != nil {
		return err
	}
	if !a.Capabilities[adminops.CapabilityPolicy] || !a.Allows(ProgramSetup, Read) {
		return adminops.ErrForbidden
	}
	return nil
}
