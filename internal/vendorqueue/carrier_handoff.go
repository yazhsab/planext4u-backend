package vendorqueue

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// CarrierHandoff is the vendor's exact approval and optional committed binding.
// The response carries no customer, provider account or consignment details.
type CarrierHandoff struct {
	ApprovalID string     `json:"approval_id"`
	ExpiresAt  time.Time  `json:"expires_at"`
	BindingID  string     `json:"binding_id,omitempty"`
	BoundAt    *time.Time `json:"bound_at,omitempty"`
}

func (s *CarrierBindingService) HandoffReady(ctx context.Context) error {
	var available bool
	const probe = `SELECT COALESCE(has_function_privilege(to_regprocedure(
		'ordering.read_vendor_carrier_handoff(uuid,text,uuid,uuid,uuid,bigint)'),'EXECUTE'),false)`
	if err := s.pool.QueryRow(ctx, probe).Scan(&available); err != nil || !available {
		return ErrUnavailable
	}
	return nil
}

func (s *CarrierBindingService) CarrierHandoff(ctx context.Context, scope Scope, input CarrierBindingRequest) (CarrierHandoff, error) {
	if !validCarrierTarget(scope, input) {
		return CarrierHandoff{}, ErrInvalid
	}
	const query = `SELECT approval_id::text,expires_at,COALESCE(binding_id::text,''),bound_at,authority_id,generation_id::text
		FROM ordering.read_vendor_carrier_handoff($1,$2,$3,$4,NULLIF($5,'')::uuid,$6)`
	var handoff CarrierHandoff
	var authority, generation string
	if err := s.pool.QueryRow(ctx, query, scope.TenantID, scope.Country, scope.VendorID, input.OrderID, input.ShipmentID,
		input.ExpectedRevision).Scan(&handoff.ApprovalID, &handoff.ExpiresAt, &handoff.BindingID, &handoff.BoundAt, &authority, &generation); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return CarrierHandoff{}, ErrNotFound
		}
		return CarrierHandoff{}, ErrUnavailable
	}
	if !s.binder.CarrierAuthorityActive(authority, generation, scope.TenantID, scope.Country) {
		return CarrierHandoff{}, ErrNotFound
	}
	return handoff, nil
}

func validCarrierTarget(scope Scope, input CarrierBindingRequest) bool {
	return carrierScopeID(scope.TenantID) && carrierScopeID(scope.VendorID) && (scope.Country == "IN" || scope.Country == "NG") &&
		carrierScopeID(input.OrderID) && (input.ShipmentID == "" || carrierScopeID(input.ShipmentID)) &&
		input.ExpectedRevision >= 1 && input.ExpectedRevision <= 9007199254740991
}
