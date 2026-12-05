package adminops

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
)

type ErasurePolicyAuthorizer interface {
	AuthorizeErasureMutation(context.Context, pgx.Tx, Principal, Change, string) error
}

var ErrErasureExecutionBlocked = errors.New("erasure execution is not authorized by current owner evidence")

type ErasureExecutor struct {
	service  *erasurepolicy.Service
	policy   ErasurePolicyAuthorizer
	fallback Executor
	clock    func() time.Time
	enabled  bool
}

func NewErasureExecutor(service *erasurepolicy.Service, policy ErasurePolicyAuthorizer, fallback Executor, enabled bool, clock func() time.Time) (*ErasureExecutor, error) {
	if service == nil || policy == nil || fallback == nil || clock == nil {
		return nil, ErrInvalidRequest
	}
	return &ErasureExecutor{service, policy, fallback, clock, enabled}, nil
}

func (e *ErasureExecutor) Execute(p Principal, c Change) error {
	if c.Command.Domain != DomainPolicy || !erasurepolicy.IsAction(c.Command.Action) {
		return e.fallback.Execute(p, c)
	}
	// Registry changes require the atomic PostgreSQL approval path.
	return ErrForbidden
}

type erasureApprovalExecutor interface {
	executeErasureApproval(Principal, Change, erasurepolicy.Guard) error
}

func (e *ErasureExecutor) adCashBinding(tenantID, country string) (AdvertisingCashBinding, bool) {
	if executor, ok := e.fallback.(advertisingCashApprovalExecutor); ok {
		return executor.adCashBinding(tenantID, country)
	}
	return AdvertisingCashBinding{}, false
}

func (e *ErasureExecutor) executeAdCashApproval(p Principal, c Change, finalize func(context.Context, pgx.Tx) error) error {
	executor, ok := e.fallback.(advertisingCashApprovalExecutor)
	if !ok || !IsAdCashReconciliation(c.Command) {
		return ErrForbidden
	}
	return executor.executeAdCashApproval(p, c, finalize)
}

func (e *ErasureExecutor) executeErasureApproval(p Principal, c Change, finalize erasurepolicy.Guard) error {
	if c.Command.Domain != DomainPolicy || !erasurepolicy.IsAction(c.Command.Action) || finalize == nil {
		return ErrForbidden
	}
	if !e.enabled || !validPrincipal(p) || !p.PolicyEvaluated || !p.Capabilities[CapabilityPolicy] ||
		!p.PolicyPermissions["PROGRAM_SETUP:PUBLISH"] || p.TenantID != c.TenantID ||
		p.Country != c.Country || p.SubjectID == c.RequestedBy || c.Status != StatusPending {
		return ErrForbidden
	}
	if !fresh(p, e.clock().UTC()) || !mfaSatisfied(p) {
		return ErrFreshMFARequired
	}
	raw, err := json.Marshal(c.Command.Payload)
	if err != nil {
		return ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(context.Background(), adminOperationTimeout)
	defer cancel()
	a := erasurepolicy.Authorization{
		Scope:    erasurepolicy.Scope{TenantID: p.TenantID, IssuingCountry: p.Country},
		ChangeID: c.ID, RequestedBy: c.RequestedBy, ApprovedBy: p.SubjectID, Reason: c.Command.Reason,
	}
	err = e.service.Apply(ctx, a, c.Command.Action, c.Command.TargetID, raw, func(ctx context.Context, tx pgx.Tx, jurisdiction string) error {
		return e.policy.AuthorizeErasureMutation(ctx, tx, p, c, jurisdiction)
	}, finalize)
	switch {
	case errors.Is(err, erasurepolicy.ErrForbidden):
		return ErrForbidden
	case errors.Is(err, erasurepolicy.ErrInvalid):
		return ErrInvalidRequest
	case errors.Is(err, erasurepolicy.ErrExecutionBlocked):
		return ErrErasureExecutionBlocked
	case errors.Is(err, erasurepolicy.ErrConflict), errors.Is(err, erasurepolicy.ErrEvidence):
		return ErrRevisionConflict
	case err == nil, errors.Is(err, ErrRevisionConflict), errors.Is(err, ErrForbidden), errors.Is(err, ErrFreshMFARequired):
		return err
	default:
		return ErrExecutionFailed
	}
}
