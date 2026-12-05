package qcommercedispatch

import (
	"context"
	"encoding/json"
	"errors"
)

func (s *Service) Workspace(ctx context.Context, tenant, country string) (Workspace, error) {
	w := Workspace{Country: country, Policies: []Policy{}, Jobs: []Job{}}
	if ctx == nil || !scope(tenant, country) {
		return w, ErrForbidden
	}
	rows, e := s.pool.Query(ctx, `SELECT snapshot FROM configuration.qcommerce_dispatch_policies WHERE tenant_id=$1 AND country=$2 ORDER BY currency,id LIMIT 101`, tenant, country)
	if e != nil {
		return w, e
	}
	for rows.Next() {
		var raw []byte
		var p Policy
		if e = rows.Scan(&raw); e == nil {
			e = json.Unmarshal(raw, &p)
		}
		if e != nil {
			rows.Close()
			return w, e
		}
		w.Policies = append(w.Policies, p)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return w, e
	}
	if len(w.Policies) > 100 {
		w.Policies = w.Policies[:100]
		w.HasMore = true
	}
	rows, e = s.pool.Query(ctx, `SELECT id::text,order_id::text,COALESCE(shipment_id::text,''),COALESCE(task_id::text,''),state,COALESCE(setup_reason,''),attempts,created_at,updated_at FROM ordering.qcommerce_ready_dispatches WHERE tenant_id=$1 AND country=$2 ORDER BY created_at DESC,id DESC LIMIT 501`, tenant, country)
	if e != nil {
		return w, e
	}
	for rows.Next() {
		var j Job
		if e = rows.Scan(&j.ID, &j.OrderID, &j.ShipmentID, &j.TaskID, &j.State, &j.SetupReason, &j.Attempts, &j.CreatedAt, &j.UpdatedAt); e != nil {
			rows.Close()
			return w, e
		}
		w.Jobs = append(w.Jobs, j)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return w, e
	}
	if len(w.Jobs) > 500 {
		w.Jobs = w.Jobs[:500]
		w.HasMore = true
	}
	return w, nil
}
func (s *Service) CustomerCodes(ctx context.Context, scope CustomerScope, orderID string) ([]Code, error) {
	if ctx == nil || !customerScopeValid(scope) || !id(orderID) {
		return nil, ErrForbidden
	}
	if e := activeCustomer(ctx, s.pool, scope); e != nil {
		return nil, e
	}
	var owned bool
	e := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ordering.qcommerce_dispatch_orders WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND id=$4)`, scope.TenantID, scope.Country, scope.CustomerID, orderID).Scan(&owned)
	if e != nil {
		return nil, e
	}
	if !owned {
		return nil, ErrNotFound
	}
	rows, e := s.pool.Query(ctx, `SELECT o.task_id::text FROM fulfillment.qcommerce_task_otps o JOIN fulfillment.delivery_tasks t ON t.id=o.task_id AND t.tenant_id=o.tenant_id AND t.country=o.country WHERE o.tenant_id=$1 AND o.country=$2 AND o.customer_id=$3 AND t.order_id=$4 AND t.status IN('READY_FOR_DISPATCH','OFFERED','REASSIGNMENT_REQUIRED','ASSIGNED','PICKED_UP') ORDER BY t.id LIMIT 101`, scope.TenantID, scope.Country, scope.CustomerID, orderID)
	if e != nil {
		return nil, e
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			rows.Close()
			return nil, e
		}
		ids = append(ids, id)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return nil, e
	}
	if len(ids) > 100 {
		return nil, ErrConflict
	}
	out := []Code{}
	for _, task := range ids {
		v, e := s.CustomerOTP(ctx, scope, task)
		if errors.Is(e, ErrCodeExpired) {
			o, x := loadTaskOTP(ctx, s.pool, scope, task)
			if x != nil {
				return nil, x
			}
			state := "EXPIRED"
			if o.Attempts >= 5 {
				state = "LOCKED"
			}
			v = Code{State: state, TaskID: o.Task, OrderID: o.Order, Revision: o.Revision, ExpiresAt: o.Expires}
			e = nil
		}
		if e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, nil
}
