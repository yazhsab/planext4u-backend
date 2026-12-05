package adminops

import (
	"context"
	"encoding/json"
	"github.com/yazhsab/planext4u-backend/internal/qcommerce"
	"time"
)

type QcommerceExecutor struct {
	service  *qcommerce.Service
	fallback Executor
	clock    func() time.Time
}

func NewQcommerceExecutor(service *qcommerce.Service, fallback Executor, clock func() time.Time) (*QcommerceExecutor, error) {
	if service == nil || fallback == nil || clock == nil {
		return nil, ErrInvalidRequest
	}
	return &QcommerceExecutor{service, fallback, clock}, nil
}
func (e *QcommerceExecutor) Execute(p Principal, c Change) error {
	if c.Command.Domain != DomainCountry {
		return e.fallback.Execute(p, c)
	}
	switch c.Command.Action {
	case qcommerce.SetFacility, qcommerce.ReceiveStock, qcommerce.TransferStock, qcommerce.ReconcileStock:
		if !validPrincipal(p) || !fresh(p, e.clock().UTC()) || !mfaSatisfied(p) || !p.Capabilities[CapabilityCountry] || p.TenantID != c.TenantID || p.Country != c.Country || p.SubjectID == c.RequestedBy || c.Status != StatusPending {
			return ErrForbidden
		}
		raw, err := json.Marshal(c.Command.Payload)
		if err != nil {
			return ErrInvalidRequest
		}
		ctx, cancel := context.WithTimeout(context.Background(), adminOperationTimeout)
		defer cancel()
		return e.service.Apply(ctx, qcommerce.Authorization{TenantID: p.TenantID, Country: p.Country, ChangeID: c.ID, RequestedBy: c.RequestedBy, ApprovedBy: p.SubjectID, Reason: c.Command.Reason}, c.Command.Action, c.Command.TargetID, raw)
	default:
		return e.fallback.Execute(p, c)
	}
}
