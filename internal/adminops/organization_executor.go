package adminops

import (
	"context"
	"encoding/json"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/organization"
)

const CapabilityCountryGlobal = "admin.country.global"

type OrganizationExecutor struct {
	service  *organization.Service
	fallback Executor
	clock    func() time.Time
}

func NewOrganizationExecutor(service *organization.Service, fallback Executor, clock func() time.Time) (*OrganizationExecutor, error) {
	if service == nil || fallback == nil || clock == nil {
		return nil, ErrInvalidRequest
	}
	return &OrganizationExecutor{service: service, fallback: fallback, clock: clock}, nil
}

func (e *OrganizationExecutor) Execute(p Principal, c Change) error {
	if c.Command.Domain != DomainCountry {
		return e.fallback.Execute(p, c)
	}
	switch c.Command.Action {
	case organization.CreateGeography, organization.UpdateGeography, organization.ReparentGeography, organization.CreateReportingNode, organization.UpdateReportingNode, organization.ReparentReportingNode, organization.AssignReportingMember, organization.EndReportingMember:
		if !validPrincipal(p) || !fresh(p, e.clock().UTC()) || !mfaSatisfied(p) || !p.Capabilities[CapabilityCountry] || p.TenantID != c.TenantID || p.Country != c.Country || p.SubjectID == c.RequestedBy || c.Status != StatusPending {
			return ErrForbidden
		}
		raw, err := json.Marshal(c.Command.Payload)
		if err != nil {
			return ErrInvalidRequest
		}
		ctx, cancel := context.WithTimeout(context.Background(), adminOperationTimeout)
		defer cancel()
		return e.service.Apply(ctx, organization.Authorization{TenantID: p.TenantID, Country: p.Country, ChangeID: c.ID, RequestedBy: c.RequestedBy, ApprovedBy: p.SubjectID, Reason: c.Command.Reason, GlobalAuthority: p.Capabilities[CapabilityCountryGlobal]}, c.Command.Action, c.Command.TargetID, raw)
	default:
		return e.fallback.Execute(p, c)
	}
}
