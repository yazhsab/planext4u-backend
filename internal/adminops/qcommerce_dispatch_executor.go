package adminops

import (
	"context"
	"encoding/json"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/qcommercedispatch"
)

type QCommerceDispatchExecutor struct {
	service  *qcommercedispatch.Service
	fallback Executor
	clock    func() time.Time
}

func NewQCommerceDispatchExecutor(service *qcommercedispatch.Service, fallback Executor, clock func() time.Time) (*QCommerceDispatchExecutor, error) {
	if service == nil || fallback == nil || clock == nil {
		return nil, ErrInvalidRequest
	}
	return &QCommerceDispatchExecutor{service, fallback, clock}, nil
}
func (e *QCommerceDispatchExecutor) Execute(p Principal, c Change) error {
	if c.Command.Domain != DomainSettlement || c.Command.Action != qcommercedispatch.SetPolicy {
		return e.fallback.Execute(p, c)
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
	return e.service.Apply(ctx, qcommercedispatch.Authorization{TenantID: p.TenantID, Country: p.Country, ChangeID: c.ID, RequestedBy: c.RequestedBy, ApprovedBy: p.SubjectID, Reason: c.Command.Reason}, c.Command.Action, c.Command.TargetID, raw)
}
