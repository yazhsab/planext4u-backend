package adminpolicy

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
)

func (s *Service) AuthorizeVendorBankReplacementQueue(ctx context.Context, tx pgx.Tx, p adminops.Principal) error {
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
	command := adminops.Command{Domain: adminops.DomainPolicy, Action: adminops.ActionReplaceVendorBank}
	if !permits(access, command, true) {
		return adminops.ErrForbidden
	}
	return nil
}
