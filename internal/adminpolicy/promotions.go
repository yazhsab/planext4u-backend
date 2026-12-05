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

// AuthorizePromotion keeps both administrators' current policy decisions stable
// until the commerce owner mutation commits. Draft writing is not publication.
func (s *Service) AuthorizePromotion(ctx context.Context, tx pgx.Tx, p adminops.Principal, c adminops.Change) error {
	if tx == nil || !scope(p.TenantID, p.Country) || !identifier(p.SubjectID) || p.TenantID != c.TenantID || p.Country != c.Country || c.Command.Domain != adminops.DomainCampaign {
		return adminops.ErrForbidden
	}
	if c.Command.Action == adminops.ActionCampaignUpsert {
		if c.Status != adminops.StatusExecuted || p.SubjectID != c.RequestedBy {
			return adminops.ErrForbidden
		}
	} else if (c.Command.Action != adminops.ActionCampaignActivate && c.Command.Action != adminops.ActionCampaignPause &&
		!adminops.IsVendorPromotionReview(c.Command) && !adminops.IsVendorBoostRatePublication(c.Command)) || c.Status != adminops.StatusPending || p.SubjectID == c.RequestedBy {
		return adminops.ErrForbidden
	}
	return s.authorizeLiveOperation(ctx, tx, p, c)
}

func lockLivePolicy(ctx context.Context, tx pgx.Tx, tenant, country string) error {
	for _, key := range []string{"admin-policy:GLOBAL:*", "admin-policy:" + tenant + ":" + country} {
		if _, e := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, key); e != nil {
			return e
		}
	}
	return nil
}

func (s *Service) authorizeLiveOperation(ctx context.Context, tx pgx.Tx, p adminops.Principal, c adminops.Change) error {
	if e := lockLivePolicy(ctx, tx, p.TenantID, p.Country); e != nil {
		return e
	}
	now := s.clock().UTC()
	var database time.Time
	if e := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&database); e != nil {
		return e
	}
	if database.After(now) {
		now = database
	}
	mfa := false
	for _, v := range p.AuthMethods {
		if strings.EqualFold(v, "mfa") || strings.EqualFold(v, "webauthn") || strings.EqualFold(v, "totp") {
			mfa = true
		}
	}
	if age := now.Sub(p.AuthenticatedAt.UTC()); !mfa || age < -time.Minute || age > 5*time.Minute {
		return adminops.ErrFreshMFARequired
	}
	wanted, e := json.Marshal(c.Command)
	if e != nil {
		return adminops.ErrForbidden
	}
	var matches bool
	e = tx.QueryRow(ctx, `SELECT command = $5::jsonb FROM configuration.admin_authorization_snapshots WHERE change_id=$1 AND tenant_id=$2 AND country=$3 AND subject_id=$4`, c.ID, p.TenantID, p.Country, c.RequestedBy, wanted).Scan(&matches)
	if errors.Is(e, pgx.ErrNoRows) {
		return adminops.ErrForbidden
	}
	if e != nil {
		return e
	}
	if !matches {
		return adminops.ErrForbidden
	}
	requester, e := requesterAccess(ctx, tx, c)
	if e != nil {
		return e
	}
	current, e := evaluate(ctx, tx, p.TenantID, p.Country, p.SubjectID, p.Roles)
	if e != nil {
		return e
	}
	if !permits(requester, c.Command, false) || !permits(current, c.Command, false) {
		return adminops.ErrForbidden
	}
	return nil
}
