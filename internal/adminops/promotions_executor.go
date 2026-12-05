package adminops

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/promotions"
)

type PromotionPolicyAuthorizer interface {
	AuthorizePromotion(context.Context, pgx.Tx, Principal, Change) error
}
type PromotionsExecutor struct {
	service *promotions.Service
	policy  PromotionPolicyAuthorizer
	enabled bool
	clock   func() time.Time
}

func NewPromotionsExecutor(service *promotions.Service, policy PromotionPolicyAuthorizer, enabled bool, clock func() time.Time) (*PromotionsExecutor, error) {
	if service == nil || policy == nil || clock == nil {
		return nil, ErrInvalidRequest
	}
	return &PromotionsExecutor{service, policy, enabled, clock}, nil
}
func (e *PromotionsExecutor) Execute(p Principal, c Change) error {
	if !e.enabled || !validPrincipal(p) || !fresh(p, e.clock().UTC()) || !mfaSatisfied(p) || !p.PolicyEvaluated || !p.Capabilities[CapabilityCampaign] || p.TenantID != c.TenantID || p.Country != c.Country || c.Command.Domain != DomainCampaign {
		return ErrForbidden
	}
	if c.Command.Action == ActionCampaignUpsert {
		if c.Status != StatusExecuted || !p.PolicyPermissions["COMMUNICATIONS:CREATE"] || !p.PolicyPermissions["COMMUNICATIONS:UPDATE"] {
			return ErrForbidden
		}
	} else if (c.Command.Action != ActionCampaignActivate && c.Command.Action != ActionCampaignPause) || c.Status != StatusPending || p.SubjectID == c.RequestedBy || !p.PolicyPermissions["COMMUNICATIONS:PUBLISH"] {
		return ErrForbidden
	}
	raw, err := json.Marshal(c.Command.Payload)
	if err != nil {
		return ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(context.Background(), adminOperationTimeout)
	defer cancel()
	return e.service.Apply(ctx, promotions.Authorization{Scope: promotions.Scope{TenantID: p.TenantID, Country: p.Country}, ChangeID: c.ID, RequestedBy: c.RequestedBy, ApprovedBy: p.SubjectID, Reason: c.Command.Reason}, c.Command.Action, c.Command.TargetID, raw, func(ctx context.Context, tx pgx.Tx) error { return e.policy.AuthorizePromotion(ctx, tx, p, c) })
}
