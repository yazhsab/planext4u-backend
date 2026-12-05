package adminops

import (
	"context"
	"encoding/json"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/onboardingreward"
	"github.com/yazhsab/planext4u-backend/internal/social"
)

type RegistrationRewardPolicyAuthority interface {
	Apply(context.Context, onboardingreward.Authorization, string, string, []byte) error
}

type CreatorRewardPolicyAuthority interface {
	ApplyRewardPolicy(context.Context, social.RewardAuthorization, string, string, []byte) error
}

// RewardPoliciesExecutor dispatches only independently approved policy changes.
// Neither an app enrollment nor a policy publication credits a wallet.
type RewardPoliciesExecutor struct {
	registration RegistrationRewardPolicyAuthority
	creator      CreatorRewardPolicyAuthority
	fallback     Executor
	clock        func() time.Time
}

func NewRewardPoliciesExecutor(registration RegistrationRewardPolicyAuthority, creator CreatorRewardPolicyAuthority, fallback Executor, clock func() time.Time) (*RewardPoliciesExecutor, error) {
	if registration == nil || creator == nil || fallback == nil || clock == nil {
		return nil, ErrInvalidRequest
	}
	return &RewardPoliciesExecutor{registration, creator, fallback, clock}, nil
}

func (e *RewardPoliciesExecutor) Execute(p Principal, c Change) error {
	if c.Command.Domain != DomainPolicy || c.Command.Action != onboardingreward.PublishPolicy && c.Command.Action != social.SetRewardPolicy {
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
	if c.Command.Action == onboardingreward.PublishPolicy {
		return e.registration.Apply(ctx, onboardingreward.Authorization{TenantID: p.TenantID, Country: p.Country, ChangeID: c.ID, RequestedBy: c.RequestedBy, ApprovedBy: p.SubjectID, Reason: c.Command.Reason}, c.Command.Action, c.Command.TargetID, raw)
	}
	return e.creator.ApplyRewardPolicy(ctx, social.RewardAuthorization{TenantID: p.TenantID, Country: p.Country, ChangeID: c.ID, RequestedBy: c.RequestedBy, ApprovedBy: p.SubjectID, Reason: c.Command.Reason}, c.Command.Action, c.Command.TargetID, raw)
}
