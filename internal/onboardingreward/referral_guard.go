package onboardingreward

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

// ReferralGuard keeps legacy first-purchase behavior only for identities that
// predate the new policy's immutable registration enrollment boundary. Turning
// the new policy off never enables a second, old-style reward for its members.
func ReferralGuard() wallet.RegistrationReferralGuard {
	return func(ctx context.Context, tx pgx.Tx, scope wallet.Scope, phase string) error {
		if !validID(scope.TenantID) || !validID(scope.CustomerID) || !validCountry(scope.Country) {
			return wallet.ErrRewardNotEligible
		}
		if e := scopeLock(ctx, tx, scope.TenantID, false); e != nil {
			return e
		}
		if phase == "APPLY" {
			var complete bool
			e := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM identity.registration_reward_completion_authority WHERE tenant_id=$1 AND identity_id=$2 AND event_kind='ONBOARDING')`, scope.TenantID, scope.CustomerID).Scan(&complete)
			if e != nil {
				return e
			}
			if complete {
				return wallet.ErrRewardNotEligible
			}
			return nil
		}
		if phase != "ACTIVATE" {
			return ErrInvalid
		}
		subj, e := subject(ctx, tx, scope)
		if e != nil {
			if errors.Is(e, ErrIneligible) {
				return wallet.ErrRewardNotEligible
			}
			return e
		}
		firstCountry := subj.country
		if firstCountry == "" {
			e = tx.QueryRow(ctx, `SELECT country FROM identity.registration_reward_session_authority WHERE tenant_id=$1 AND identity_id=$2 ORDER BY authenticated_at,id LIMIT 1`, scope.TenantID, scope.CustomerID).Scan(&firstCountry)
			if errors.Is(e, pgx.ErrNoRows) {
				return wallet.ErrRewardNotEligible
			}
			if e != nil {
				return e
			}
		}
		observed := subj.created
		if subj.enrolled != nil {
			observed = *subj.enrolled
		}
		var enrolled bool
		e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM configuration.registration_reward_heads WHERE tenant_id=$1 AND country=$2 AND eligible_created_from<=$3)`, scope.TenantID, firstCountry, observed).Scan(&enrolled)
		if e != nil {
			return e
		}
		if enrolled {
			return wallet.ErrRewardNotEligible
		}
		return nil
	}
}
