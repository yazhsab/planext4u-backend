package adminpolicy

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
)

// AuthorizeRetainedCosts runs on the already-held franchise transaction. Shared
// policy locks keep both current decisions stable through the financial commit.
func (s *Service) AuthorizeRetainedCosts(ctx context.Context, tx pgx.Tx, p adminops.Principal, c adminops.Change) error {
	if tx == nil || !scope(p.TenantID, p.Country) || !identifier(p.SubjectID) || p.TenantID != c.TenantID || p.Country != c.Country || p.SubjectID == c.RequestedBy || c.Status != adminops.StatusPending || c.Command.Domain != adminops.DomainFranchise || c.Command.Action != "APPROVE_RETAINED_RETURN_COSTS" && c.Command.Action != "REVOKE_RETAINED_RETURN_COSTS" {
		return adminops.ErrForbidden
	}
	for _, key := range []string{"admin-policy:GLOBAL:*", "admin-policy:" + p.TenantID + ":" + p.Country} {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, key); err != nil {
			return err
		}
	}
	now := s.clock().UTC()
	var dbNow time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&dbNow); err != nil {
		return err
	}
	if dbNow.After(now) {
		now = dbNow
	}
	mfa := false
	for _, method := range p.AuthMethods {
		if strings.EqualFold(method, "mfa") || strings.EqualFold(method, "webauthn") || strings.EqualFold(method, "totp") {
			mfa = true
		}
	}
	age := now.Sub(p.AuthenticatedAt.UTC())
	if !mfa || age < -time.Minute || age > 5*time.Minute {
		return adminops.ErrFreshMFARequired
	}
	var saved []byte
	err := tx.QueryRow(ctx, `SELECT command FROM configuration.admin_authorization_snapshots WHERE change_id=$1 AND tenant_id=$2 AND country=$3 AND subject_id=$4`, c.ID, p.TenantID, p.Country, c.RequestedBy).Scan(&saved)
	if errors.Is(err, pgx.ErrNoRows) {
		return adminops.ErrForbidden
	}
	if err != nil {
		return err
	}
	expected, _ := json.Marshal(c.Command)
	if !sameJSON(saved, expected) {
		return adminops.ErrForbidden
	}
	requester, err := requesterAccess(ctx, tx, c)
	if err != nil {
		return err
	}
	approver, err := evaluate(ctx, tx, p.TenantID, p.Country, p.SubjectID, p.Roles)
	if err != nil {
		return err
	}
	if !permits(requester, c.Command, false) || !permits(approver, c.Command, false) {
		return adminops.ErrForbidden
	}
	return nil
}
