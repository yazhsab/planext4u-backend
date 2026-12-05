package order

import (
	"context"
	"errors"
	"fmt"
)

type CarrierRecoveryScope struct {
	TenantID     string
	Country      string
	AuthorityID  string
	GenerationID string
}

type CarrierRecoveryPage struct {
	NextCursor          string
	Acknowledged        int
	AlreadyAcknowledged int
	Deferred            int
}

func (a *PostgresCarrierDeliveryAcknowledger) Ready(ctx context.Context) error {
	var installed bool
	const probe = `SELECT COALESCE(
		has_function_privilege(to_regprocedure('ordering.prepare_carrier_delivery_ack(uuid,text,uuid,uuid,uuid,uuid,uuid,text,bigint)'),'EXECUTE')
		AND has_function_privilege(to_regprocedure('ordering.carrier_delivery_recovery_page(uuid,text,text,uuid,uuid,integer)'),'EXECUTE')
		AND to_regprocedure('fulfillment.read_verified_carrier_product_delivery(uuid,text,uuid,uuid,uuid,uuid,uuid,text)') IS NOT NULL
		AND to_regprocedure('fulfillment.carrier_delivery_recovery_candidates(uuid,text,text,uuid,uuid,integer)') IS NOT NULL
		AND NOT has_table_privilege(to_regclass('ordering.carrier_delivery_acknowledgments'),'SELECT,INSERT,UPDATE,DELETE,TRUNCATE')
		AND (SELECT count(*)=2 FROM pg_trigger t WHERE t.tgrelid=to_regclass('ordering.carrier_delivery_acknowledgments')
			AND t.tgname IN ('carrier_delivery_acknowledgments_immutable','carrier_delivery_ack_requires_transition')
			AND t.tgenabled='A' AND NOT t.tgisinternal),false)`
	if err := a.orders.pool.QueryRow(ctx, probe).Scan(&installed); err != nil || !installed {
		return ErrCarrierDeliveryUnavailable
	}
	return nil
}

// RecoverPage scans one bounded page of durable evidence. Its cursor belongs
// to the same configured provider generation. Reaching an empty cursor ends
// the pass; a later pass from the start retries deferred or new candidates.
func (a *PostgresCarrierDeliveryAcknowledger) RecoverPage(ctx context.Context, scope CarrierRecoveryScope, after string, limit int) (CarrierRecoveryPage, error) {
	if !validCarrierIdentity(scope.TenantID) || (scope.Country != "IN" && scope.Country != "NG") ||
		!validCarrierIdentity(scope.GenerationID) || !safeID(scope.AuthorityID) || (after != "" && !validCarrierIdentity(after)) ||
		limit < 1 || limit > 50 {
		return CarrierRecoveryPage{}, ErrInvalidRequest
	}
	if !a.authority.CarrierAuthorityActive(scope.AuthorityID, scope.GenerationID, scope.TenantID, scope.Country) {
		return CarrierRecoveryPage{}, ErrOrderNotFound
	}
	const list = `SELECT binding_id::text,COALESCE(customer_identity_id::text,''),COALESCE(vendor_identity_id::text,''),
		COALESCE(order_id::text,''),COALESCE(shipment_id::text,''),COALESCE(event_id,''),COALESCE(source_revision,0)
		FROM ordering.carrier_delivery_recovery_page($1,$2,$3,$4,NULLIF($5,'')::uuid,$6)`
	rows, err := a.orders.pool.Query(ctx, list, scope.TenantID, scope.Country, scope.AuthorityID, scope.GenerationID, after, limit)
	if err != nil {
		return CarrierRecoveryPage{}, carrierDeliveryDatabaseError(err)
	}
	defer rows.Close()
	requests := make([]CarrierDeliveryRequest, 0, limit)
	page := CarrierRecoveryPage{}
	var scanned int
	var last string
	for rows.Next() {
		var req CarrierDeliveryRequest
		if err := rows.Scan(&req.BindingID, &req.CustomerID, &req.VendorID, &req.OrderID, &req.ShipmentID, &req.EventID, &req.ExpectedRevision); err != nil {
			return CarrierRecoveryPage{}, carrierDeliveryDatabaseError(err)
		}
		if scanned == limit {
			page.NextCursor = last
			break
		}
		scanned++
		last = req.BindingID
		if req.EventID != "" {
			req.TenantID, req.Country = scope.TenantID, scope.Country
			requests = append(requests, req)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return CarrierRecoveryPage{}, carrierDeliveryDatabaseError(err)
	}
	for _, req := range requests {
		receipt, err := a.Acknowledge(ctx, req)
		switch {
		case err == nil && receipt.Replayed:
			page.AlreadyAcknowledged++
		case err == nil:
			page.Acknowledged++
		case ctx.Err() != nil:
			return page, ctx.Err()
		case errors.Is(err, ErrOrderNotFound) || errors.Is(err, ErrRevisionConflict) || errors.Is(err, ErrCarrierDeliveryUnavailable):
			page.Deferred++
		default:
			return page, fmt.Errorf("recover carrier delivery: %w", err)
		}
	}
	return page, nil
}
