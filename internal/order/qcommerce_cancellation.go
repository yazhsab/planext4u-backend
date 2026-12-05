package order

import (
	"context"
	"github.com/jackc/pgx/v5"
)

func qcommerceMutationLock(ctx context.Context, tx pgx.Tx, value Order) error {
	if value.Snapshot.FulfillmentMode != "Q_COMMERCE" {
		return nil
	}
	_, e := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "qcommerce-order:"+value.scope.TenantID+":"+value.scope.Country+":"+value.ID)
	return e
}
func qcommerceCancellationAllowed(ctx context.Context, tx pgx.Tx, value Order, before Status, shipments map[string]Status) error {
	if value.Snapshot.FulfillmentMode != "Q_COMMERCE" {
		return nil
	}
	ids := []string{}
	all := false
	if len(value.Shipments) == 0 {
		if value.Status != StatusCancelRequested || before == StatusCancelRequested {
			return nil
		}
		all = true
	} else {
		for _, s := range value.Shipments {
			if s.Status == StatusCancelRequested && shipments[s.ID] != StatusCancelRequested {
				ids = append(ids, s.ID)
			}
		}
		if len(ids) == 0 {
			return nil
		}
	}
	var present bool
	if e := tx.QueryRow(ctx, `SELECT to_regclass('fulfillment.qcommerce_order_task_states') IS NOT NULL`).Scan(&present); e != nil {
		return e
	}
	if !present {
		return ErrInvalidTransition
	}
	var assigned bool
	e := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM fulfillment.qcommerce_order_task_states WHERE tenant_id=$1 AND country=$2 AND order_id=$3 AND ($4 OR COALESCE(shipment_id::text,'')=ANY($5::text[])) AND status IN('ASSIGNED','PICKED_UP','DELIVERED'))`, value.scope.TenantID, value.scope.Country, value.ID, all, ids).Scan(&assigned)
	if e != nil {
		return e
	}
	if assigned {
		return ErrInvalidTransition
	}
	return nil
}
