package adminops

import (
	"context"
	"encoding/json"
	"github.com/yazhsab/planext4u-backend/internal/classifiedgeo"
	"time"
)

type ClassifiedGeoAuthority interface {
	Apply(context.Context, classifiedgeo.Authorization, string, string, []byte) error
}
type ClassifiedGeoExecutor struct {
	authority ClassifiedGeoAuthority
	fallback  Executor
	clock     func() time.Time
}

func NewClassifiedGeoExecutor(authority ClassifiedGeoAuthority, fallback Executor, clock func() time.Time) (*ClassifiedGeoExecutor, error) {
	if authority == nil || fallback == nil || clock == nil {
		return nil, ErrInvalidRequest
	}
	return &ClassifiedGeoExecutor{authority, fallback, clock}, nil
}
func (e *ClassifiedGeoExecutor) Execute(p Principal, c Change) error {
	if c.Command.Domain != DomainCountry {
		return e.fallback.Execute(p, c)
	}
	switch c.Command.Action {
	case classifiedgeo.CreateArea, classifiedgeo.UpdateArea, classifiedgeo.AssignDistrict:
	default:
		return e.fallback.Execute(p, c)
	}
	if !validPrincipal(p) || !fresh(p, e.clock().UTC()) || !mfaSatisfied(p) || !p.Capabilities[CapabilityCountry] || p.TenantID != c.TenantID || p.Country != c.Country || p.SubjectID == c.RequestedBy || c.Status != StatusPending {
		return ErrForbidden
	}
	raw, err := json.Marshal(c.Command.Payload)
	if err != nil {
		return ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(context.Background(), adminOperationTimeout)
	defer cancel()
	return e.authority.Apply(ctx, classifiedgeo.Authorization{TenantID: p.TenantID, Country: p.Country, ChangeID: c.ID, RequestedBy: c.RequestedBy, ApprovedBy: p.SubjectID, Reason: c.Command.Reason}, c.Command.Action, c.Command.TargetID, raw)
}
