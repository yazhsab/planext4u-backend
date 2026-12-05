package adminops

import (
	"context"
	"encoding/json"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/franchise"
	"github.com/yazhsab/planext4u-backend/internal/franchisepayout"
	"sync"
	"time"
)

type FranchiseExecutor struct {
	retainedPolicyMu sync.RWMutex
	retainedPolicy   RetainedCostAuthorizer
	service          *franchise.Service
	fallback         Executor
	clock            func() time.Time
	payouts          interface {
		Apply(context.Context, franchise.Authorization, string, string, []byte) error
	}
}

type RetainedCostAuthorizer interface {
	AuthorizeRetainedCosts(context.Context, pgx.Tx, Principal, Change) error
}

func (e *FranchiseExecutor) SetRetainedCostAuthorizer(policy RetainedCostAuthorizer) {
	e.retainedPolicyMu.Lock()
	defer e.retainedPolicyMu.Unlock()
	e.retainedPolicy = policy
}

func NewFranchiseExecutor(service *franchise.Service, fallback Executor, clock func() time.Time) (*FranchiseExecutor, error) {
	if service == nil || fallback == nil || clock == nil {
		return nil, ErrInvalidRequest
	}
	return &FranchiseExecutor{service: service, fallback: fallback, clock: clock}, nil
}
func NewFranchiseExecutorWithPayouts(service *franchise.Service, payouts *franchisepayout.Service, fallback Executor, clock func() time.Time) (*FranchiseExecutor, error) {
	if payouts == nil {
		return nil, ErrInvalidRequest
	}
	executor, err := NewFranchiseExecutor(service, fallback, clock)
	if err != nil {
		return nil, err
	}
	executor.payouts = payouts
	return executor, nil
}
func (e *FranchiseExecutor) Execute(p Principal, c Change) error {
	if !validPrincipal(p) || !fresh(p, e.clock().UTC()) || !mfaSatisfied(p) || !p.Capabilities[CapabilityFranchise] || p.TenantID != c.TenantID || p.Country != c.Country || p.SubjectID == c.RequestedBy || c.Status != StatusPending || c.Command.Domain != DomainFranchise {
		return ErrForbidden
	}
	switch c.Command.Action {
	case franchise.ApproveRetainedCosts, franchise.RevokeRetainedCosts:
		permission := "INTEGRATION_HUB:PUBLISH"
		if c.Command.Action == franchise.RevokeRetainedCosts {
			permission = "INTEGRATION_HUB:DELETE"
		}
		// The new financial authority cannot use legacy session-era capability
		// fallback. Adminops rechecks both participants immediately at dispatch.
		if !p.PolicyEvaluated || !p.PolicyPermissions[permission] {
			return ErrForbidden
		}
		e.retainedPolicyMu.RLock()
		policy := e.retainedPolicy
		e.retainedPolicyMu.RUnlock()
		if policy == nil {
			return ErrForbidden
		}
		payload, err := json.Marshal(c.Command.Payload)
		if err != nil {
			return ErrInvalidRequest
		}
		ctx, cancel := context.WithTimeout(context.Background(), adminOperationTimeout)
		defer cancel()
		return e.service.ApplyRetainedGuarded(ctx, franchise.Authorization{TenantID: p.TenantID, Country: p.Country, ChangeID: c.ID, RequestedBy: c.RequestedBy, ApprovedBy: p.SubjectID, Reason: c.Command.Reason}, c.Command.Action, c.Command.TargetID, payload, func(ctx context.Context, tx pgx.Tx) error { return policy.AuthorizeRetainedCosts(ctx, tx, p, c) })
	case franchisepayout.RequestPayout, franchisepayout.CancelPayout, franchisepayout.RetryPayout:
		if e.payouts == nil {
			return ErrForbidden
		}
		payload, err := json.Marshal(c.Command.Payload)
		if err != nil {
			return ErrInvalidRequest
		}
		ctx, cancel := context.WithTimeout(context.Background(), adminOperationTimeout)
		defer cancel()
		return e.payouts.Apply(ctx, franchise.Authorization{TenantID: p.TenantID, Country: p.Country, ChangeID: c.ID, RequestedBy: c.RequestedBy, ApprovedBy: p.SubjectID, Reason: c.Command.Reason}, c.Command.Action, c.Command.TargetID, payload)
	case franchise.PublishRules, franchise.CreateCenter, franchise.UpdateRadius, franchise.GrantLicense, franchise.RevokeLicense, franchise.RecordProfit, franchise.AmendProfit, franchise.PostDistribution, franchise.ReverseDistribution:
		payload, err := json.Marshal(c.Command.Payload)
		if err != nil {
			return ErrInvalidRequest
		}
		ctx, cancel := context.WithTimeout(context.Background(), adminOperationTimeout)
		defer cancel()
		return e.service.Apply(ctx, franchise.Authorization{TenantID: p.TenantID, Country: p.Country, ChangeID: c.ID, RequestedBy: c.RequestedBy, ApprovedBy: p.SubjectID, Reason: c.Command.Reason}, c.Command.Action, c.Command.TargetID, payload)
	default:
		return e.fallback.Execute(p, c)
	}
}
