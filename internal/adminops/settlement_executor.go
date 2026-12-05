package adminops

import (
	"context"
	"encoding/json"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
)

type SettlementAuthority interface {
	ApplyPayout(context.Context, fulfillment.PayoutAuthorization, string, string, []byte) error
}

type SettlementExecutor struct {
	service  SettlementAuthority
	fallback Executor
	clock    func() time.Time
}

func NewSettlementExecutor(service SettlementAuthority, fallback Executor, clock func() time.Time) (*SettlementExecutor, error) {
	if service == nil || fallback == nil || clock == nil {
		return nil, ErrInvalidRequest
	}
	return &SettlementExecutor{service, fallback, clock}, nil
}

func (e *SettlementExecutor) Execute(p Principal, c Change) error {
	if c.Command.Domain != DomainSettlement {
		return e.fallback.Execute(p, c)
	}
	// Reconciliation comes from authenticated provider facts. A generic operator
	// payload must never acknowledge an outgoing bank transfer as reconciled.
	switch c.Command.Action {
	case ActionSettlementApprove, ActionSettlementRetry, ActionSettlementCancel:
	default:
		return ErrInvalidRequest
	}
	if !validPrincipal(p) || !fresh(p, e.clock().UTC()) || !mfaSatisfied(p) || !p.Capabilities[CapabilitySettlement] || p.TenantID != c.TenantID || p.Country != c.Country || p.SubjectID == c.RequestedBy || c.Status != StatusPending {
		return ErrForbidden
	}
	raw, err := json.Marshal(c.Command.Payload)
	if err != nil {
		return ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(context.Background(), adminOperationTimeout)
	defer cancel()
	return e.service.ApplyPayout(ctx, fulfillment.PayoutAuthorization{TenantID: p.TenantID, Country: p.Country, ChangeID: c.ID, RequestedBy: c.RequestedBy, ApprovedBy: p.SubjectID, Reason: c.Command.Reason}, c.Command.Action, c.Command.TargetID, raw)
}
