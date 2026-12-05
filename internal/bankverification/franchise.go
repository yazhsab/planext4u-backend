package bankverification

import "context"

func (repository *PostgresRepository) EligibleFranchiseHolder(ctx context.Context, scope Scope) (bool, error) {
	if !validScope(scope) || scope.Role != "FRANCHISE" {
		return false, ErrForbidden
	}
	var eligible bool
	err := repository.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM fulfillment.franchise_bank_holders h
 JOIN identity.franchise_license_holders i ON i.tenant_id=h.tenant_id::text AND i.id=h.subject_id::text
 WHERE h.tenant_id=$1 AND h.country=$2 AND h.subject_id=$3
 AND identity.participant_is_operational(h.tenant_id::text,h.country::text,h.subject_id::text))`, scope.TenantID, scope.Country, scope.Subject).Scan(&eligible)
	return eligible, err
}
