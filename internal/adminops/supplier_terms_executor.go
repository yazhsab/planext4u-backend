package adminops

import (
	"context"
	"encoding/json"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/supplierterms"
)

type SupplierTermsAuthority interface {
	Apply(context.Context, supplierterms.Authorization, string, string, []byte) error
}
type SupplierTermsExecutor struct {
	service  SupplierTermsAuthority
	fallback Executor
	clock    func() time.Time
}

func NewSupplierTermsExecutor(service SupplierTermsAuthority, fallback Executor, clock func() time.Time) (*SupplierTermsExecutor, error) {
	if service == nil || fallback == nil || clock == nil {
		return nil, ErrInvalidRequest
	}
	return &SupplierTermsExecutor{service, fallback, clock}, nil
}
func (e *SupplierTermsExecutor) Execute(p Principal, c Change) error {
	if c.Command.Domain != DomainSettlement || c.Command.Action != supplierterms.PublishPolicy {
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
	return e.service.Apply(ctx, supplierterms.Authorization{TenantID: p.TenantID, Country: p.Country, ChangeID: c.ID, RequestedBy: c.RequestedBy, ApprovedBy: p.SubjectID, Reason: c.Command.Reason}, c.Command.Action, c.Command.TargetID, raw)
}
