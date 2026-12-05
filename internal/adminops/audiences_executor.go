package adminops

import (
	"context"
	"encoding/json"
	"github.com/yazhsab/planext4u-backend/internal/audiences"
	"time"
)

type AudiencesExecutor struct {
	service  *audiences.Service
	fallback Executor
	clock    func() time.Time
}

func NewAudiencesExecutor(service *audiences.Service, fallback Executor, clock func() time.Time) (*AudiencesExecutor, error) {
	if service == nil || fallback == nil || clock == nil {
		return nil, ErrInvalidRequest
	}
	return &AudiencesExecutor{service, fallback, clock}, nil
}
func (e *AudiencesExecutor) Execute(p Principal, c Change) error {
	if c.Command.Domain != DomainPolicy {
		return e.fallback.Execute(p, c)
	}
	switch c.Command.Action {
	case audiences.Create, audiences.Update, audiences.Deactivate, audiences.SetMembers, audiences.Recompute:
		if !validPrincipal(p) || !fresh(p, e.clock().UTC()) || !mfaSatisfied(p) || !p.Capabilities[CapabilityPolicy] || p.TenantID != c.TenantID || p.Country != c.Country || p.SubjectID == c.RequestedBy || c.Status != StatusPending {
			return ErrForbidden
		}
		body, err := json.Marshal(c.Command.Payload)
		if err != nil {
			return ErrInvalidRequest
		}
		ctx, cancel := context.WithTimeout(context.Background(), adminOperationTimeout)
		defer cancel()
		return e.service.Apply(ctx, audiences.Authorization{TenantID: p.TenantID, Country: p.Country, ChangeID: c.ID, RequestedBy: c.RequestedBy, ApprovedBy: p.SubjectID, Reason: c.Command.Reason}, c.Command.Action, c.Command.TargetID, body)
	default:
		return e.fallback.Execute(p, c)
	}
}
