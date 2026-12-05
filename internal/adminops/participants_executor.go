package adminops

import (
	"context"
	"encoding/json"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/participants"
)

// ParticipantsExecutor routes governed participant lifecycle commands without
// treating reporting membership or job roles as administrative authority.
type ParticipantsExecutor struct {
	service  *participants.Service
	fallback Executor
	clock    func() time.Time
}

func NewParticipantsExecutor(service *participants.Service, fallback Executor, clock func() time.Time) (*ParticipantsExecutor, error) {
	if service == nil || fallback == nil || clock == nil {
		return nil, ErrInvalidRequest
	}
	return &ParticipantsExecutor{service, fallback, clock}, nil
}
func (e *ParticipantsExecutor) Execute(p Principal, c Change) error {
	if c.Command.Domain != DomainPolicy {
		return e.fallback.Execute(p, c)
	}
	switch c.Command.Action {
	case participants.Register, participants.Update, participants.SetStatus:
		if !validPrincipal(p) || !fresh(p, e.clock().UTC()) || !mfaSatisfied(p) || !p.Capabilities[CapabilityPolicy] || p.TenantID != c.TenantID || p.Country != c.Country || p.SubjectID == c.RequestedBy || c.Status != StatusPending {
			return ErrForbidden
		}
		raw, err := json.Marshal(c.Command.Payload)
		if err != nil {
			return ErrInvalidRequest
		}
		ctx, cancel := context.WithTimeout(context.Background(), adminOperationTimeout)
		defer cancel()
		return e.service.Apply(ctx, participants.Authorization{TenantID: p.TenantID, Country: p.Country, ChangeID: c.ID, RequestedBy: c.RequestedBy, ApprovedBy: p.SubjectID, Reason: c.Command.Reason}, c.Command.Action, c.Command.TargetID, raw)
	default:
		return e.fallback.Execute(p, c)
	}
}
