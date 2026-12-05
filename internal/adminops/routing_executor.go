package adminops

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
)

type RoutingExecutor struct {
	fallback Executor
	routes   map[Domain]Executor
}

func NewRoutingExecutor(fallback Executor, routes map[Domain]Executor) (*RoutingExecutor, error) {
	if fallback == nil {
		return nil, ErrInvalidRequest
	}
	cloned := make(map[Domain]Executor, len(routes))
	for domain, executor := range routes {
		if executor == nil {
			return nil, ErrInvalidRequest
		}
		cloned[domain] = executor
	}
	return &RoutingExecutor{fallback: fallback, routes: cloned}, nil
}

func (executor *RoutingExecutor) Execute(principal Principal, change Change) error {
	if routed := executor.routes[change.Command.Domain]; routed != nil {
		return routed.Execute(principal, change)
	}
	return executor.fallback.Execute(principal, change)
}

// Only the dedicated POLICY route may perform an atomic registry approval.
func (executor *RoutingExecutor) executeErasureApproval(p Principal, c Change, finalize erasurepolicy.Guard) error {
	routed, ok := executor.routes[DomainPolicy].(erasureApprovalExecutor)
	if !ok {
		return ErrForbidden
	}
	return routed.executeErasureApproval(p, c, finalize)
}

func (executor *RoutingExecutor) executeVendorPromotionApproval(p Principal, c Change, finalize func(context.Context, pgx.Tx) error) error {
	routed, ok := executor.routes[DomainCampaign].(vendorPromotionApprovalExecutor)
	if !ok {
		return ErrForbidden
	}
	return routed.executeVendorPromotionApproval(p, c, finalize)
}

func (executor *RoutingExecutor) executeAdCashApproval(p Principal, c Change, finalize func(context.Context, pgx.Tx) error) error {
	routed, ok := executor.routes[DomainPolicy].(advertisingCashApprovalExecutor)
	if !ok || !IsAdCashReconciliation(c.Command) {
		return ErrForbidden
	}
	return routed.executeAdCashApproval(p, c, finalize)
}

func (executor *RoutingExecutor) adCashBinding(tenantID, country string) (AdvertisingCashBinding, bool) {
	if routed, ok := executor.routes[DomainPolicy].(advertisingCashApprovalExecutor); ok {
		return routed.adCashBinding(tenantID, country)
	}
	return AdvertisingCashBinding{}, false
}
