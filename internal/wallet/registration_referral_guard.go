package wallet

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"time"
)

// Install before serving requests when the registration reward rollout is
// enabled. The guard is server-derived and cannot be supplied by a customer.
func (s *PostgresService) SetRegistrationReferralGuard(g RegistrationReferralGuard) {
	s.registrationReferralGuard = g
}
func legacyReferralClaim(ctx context.Context, tx pgx.Tx, scope Scope, reference string, now time.Time) error {
	var exists bool
	if e := tx.QueryRow(ctx, `SELECT to_regclass('wallet.registration_referral_guards') IS NOT NULL`).Scan(&exists); e != nil {
		return e
	}
	if !exists {
		return nil
	}
	if _, e := tx.Exec(ctx, `INSERT INTO wallet.registration_referral_guards(tenant_id,customer_identity_id,country,origin_kind,source_reference,created_at) VALUES($1,$2,$3,'LEGACY',$4,$5) ON CONFLICT DO NOTHING`, scope.TenantID, scope.CustomerID, scope.Country, reference, now); e != nil {
		return e
	}
	var country, kind, source string
	e := tx.QueryRow(ctx, `SELECT country,origin_kind,source_reference FROM wallet.registration_referral_guards WHERE tenant_id=$1 AND customer_identity_id=$2`, scope.TenantID, scope.CustomerID).Scan(&country, &kind, &source)
	if e != nil {
		return e
	}
	if country != scope.Country || kind != "LEGACY" || source != reference {
		return ErrRewardNotEligible
	}
	return nil
}
func referralPreviouslyClaimed(ctx context.Context, tx pgx.Tx, scope Scope) (bool, error) {
	var exists bool
	if e := tx.QueryRow(ctx, `SELECT to_regclass('wallet.registration_referral_guards') IS NOT NULL`).Scan(&exists); e != nil {
		return false, e
	}
	if !exists {
		return false, nil
	}
	e := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM wallet.registration_referral_guards WHERE tenant_id=$1 AND customer_identity_id=$2)`, scope.TenantID, scope.CustomerID).Scan(&exists)
	if errors.Is(e, pgx.ErrNoRows) {
		return false, nil
	}
	return exists, e
}
