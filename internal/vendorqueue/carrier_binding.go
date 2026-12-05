package vendorqueue

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/carrier"
	"github.com/yazhsab/planext4u-backend/internal/participantguard"
)

type CarrierBindingRequest struct {
	OrderID          string
	ShipmentID       string
	ApprovalID       string
	ExpectedRevision int64
}

// CarrierBindingService may consume a separately approved Product consignment.
// It cannot author an approval or select a carrier on the vendor's behalf.
type CarrierBindingService struct {
	pool   *pgxpool.Pool
	binder *carrier.Binder
}

func NewCarrierBindingService(pool *pgxpool.Pool, binder *carrier.Binder) (*CarrierBindingService, error) {
	if pool == nil || binder == nil {
		return nil, ErrUnavailable
	}
	return &CarrierBindingService{pool: pool, binder: binder}, nil
}

func (s *CarrierBindingService) Ready(ctx context.Context) error {
	var ready bool
	const probe = `SELECT COALESCE(has_function_privilege(to_regprocedure(
		'ordering.find_approved_vendor_carrier_consignment(uuid,text,uuid,uuid,uuid,bigint,uuid)'),'EXECUTE')
		AND NOT has_table_privilege(to_regclass('ordering.carrier_product_custody_authorizations'),'SELECT,INSERT,UPDATE,DELETE,TRUNCATE'),false)`
	if err := s.pool.QueryRow(ctx, probe).Scan(&ready); err != nil || !ready {
		return ErrUnavailable
	}
	return participantguard.NewActivityReady(ctx, s.pool)
}

func (s *CarrierBindingService) BindApprovedCarrier(ctx context.Context, scope Scope, input CarrierBindingRequest) (carrier.Status, error) {
	if !validCarrierTarget(scope, input) || !carrierScopeID(input.ApprovalID) {
		return carrier.Status{}, ErrInvalid
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return carrier.Status{}, ErrUnavailable
	}
	defer tx.Rollback(ctx)
	if err := participantguard.AuthorizeNewActivity(ctx, tx, scope.TenantID, scope.Country, scope.VendorID); err != nil {
		if errors.Is(err, participantguard.ErrDenied) {
			return carrier.Status{}, ErrForbidden
		}
		return carrier.Status{}, ErrUnavailable
	}
	var approved bool
	const vendor = `SELECT true FROM supply.vendor_applications
		WHERE (tenant_id,country,vendor_identity_id)=($1,$2,$3) AND status='APPROVED' AND verified FOR SHARE NOWAIT`
	if err := tx.QueryRow(ctx, vendor, scope.TenantID, scope.Country, scope.VendorID).Scan(&approved); err != nil || !approved {
		if errors.Is(err, pgx.ErrNoRows) {
			return carrier.Status{}, ErrForbidden
		}
		return carrier.Status{}, ErrUnavailable
	}

	request := carrier.CustodyRequest{
		Scope: carrier.ShipmentScope{TenantID: scope.TenantID, Country: scope.Country, VendorID: scope.VendorID,
			OrderID: input.OrderID, ShipmentID: input.ShipmentID},
		ExpectedRevision: input.ExpectedRevision,
	}
	const resolve = `SELECT customer_identity_id::text,authority_id,generation_id::text,consignment_reference
		FROM ordering.find_approved_vendor_carrier_consignment($1,$2,$3,$4,NULLIF($5,'')::uuid,$6,$7)`
	if err := tx.QueryRow(ctx, resolve, scope.TenantID, scope.Country, scope.VendorID, input.OrderID, input.ShipmentID,
		input.ExpectedRevision, input.ApprovalID).Scan(&request.Scope.CustomerID, &request.AuthorityID, &request.GenerationID,
		&request.ConsignmentReference); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return carrier.Status{}, ErrNotFound
		}
		return carrier.Status{}, ErrUnavailable
	}

	bound, err := s.binder.BindForDeliveryInTransaction(ctx, tx, request)
	switch {
	case errors.Is(err, carrier.ErrNotFound), errors.Is(err, carrier.ErrUnauthorized):
		return carrier.Status{}, ErrNotFound
	case errors.Is(err, carrier.ErrConflict):
		return carrier.Status{}, ErrConflict
	case err != nil:
		return carrier.Status{}, ErrUnavailable
	}
	if err := tx.Commit(ctx); err != nil {
		return carrier.Status{}, ErrUnavailable
	}
	return bound, nil
}

func carrierScopeID(raw string) bool {
	value, err := uuid.Parse(raw)
	return err == nil && value != uuid.Nil && value.String() == raw
}
