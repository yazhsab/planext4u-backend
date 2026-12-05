package adminops

import (
	"context"
	"encoding/json"
	"github.com/yazhsab/planext4u-backend/internal/advertising"
	"time"
)

type AdvertisingPolicyAuthority interface {
	Apply(context.Context, advertising.Authorization, string, string, json.RawMessage) error
}
type AdvertisingExecutor struct {
	authority AdvertisingPolicyAuthority
	fallback  Executor
	clock     func() time.Time
}

func NewAdvertisingExecutor(a AdvertisingPolicyAuthority, fallback Executor, clock func() time.Time) (*AdvertisingExecutor, error) {
	if a == nil || fallback == nil || clock == nil {
		return nil, ErrInvalidRequest
	}
	return &AdvertisingExecutor{a, fallback, clock}, nil
}
func (e *AdvertisingExecutor) Execute(p Principal, c Change) error {
	if c.Command.Domain != DomainPolicy || c.Command.Action != advertising.PublishPlacement {
		return e.fallback.Execute(p, c)
	}
	if !validPrincipal(p) || !fresh(p, e.clock().UTC()) || !mfaSatisfied(p) || !p.Capabilities[CapabilityPolicy] || p.TenantID != c.TenantID || p.Country != c.Country || p.SubjectID == c.RequestedBy || c.Status != StatusPending {
		return ErrForbidden
	}
	raw, err := json.Marshal(c.Command.Payload)
	if err != nil {
		return ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(context.Background(), adminOperationTimeout)
	defer cancel()
	return e.authority.Apply(ctx, advertising.Authorization{TenantID: p.TenantID, Country: p.Country, ChangeID: c.ID, RequestedBy: c.RequestedBy, ApprovedBy: p.SubjectID, Reason: c.Command.Reason}, c.Command.Action, c.Command.TargetID, raw)
}
