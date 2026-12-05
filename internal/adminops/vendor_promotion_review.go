package adminops

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/supply"
)

const (
	ActionVendorPromotionApprove = "APPROVE_VENDOR_PROMOTION_REVIEW"
	ActionVendorPromotionReject  = "REJECT_VENDOR_PROMOTION_REVIEW"
)

func IsVendorPromotionReview(c Command) bool {
	return c.Domain == DomainCampaign && (c.Action == ActionVendorPromotionApprove || c.Action == ActionVendorPromotionReject)
}

func vendorPromotionDecision(c Command) (supply.PromotionReviewDecision, error) {
	if !IsVendorPromotionReview(c) || uuid.Validate(c.TargetID) != nil {
		return supply.PromotionReviewDecision{}, ErrInvalidRequest
	}
	decision := supply.PromotionReviewDecision{PromotionID: c.TargetID, Approve: c.Action == ActionVendorPromotionApprove}
	rawRevision, err := json.Marshal(c.Payload["expected_revision"])
	if err != nil || json.Unmarshal(rawRevision, &decision.Revision) != nil || decision.Revision != 2 {
		return supply.PromotionReviewDecision{}, ErrInvalidRequest
	}
	if decision.Approve {
		if len(c.Payload) != 1 {
			return supply.PromotionReviewDecision{}, ErrInvalidRequest
		}
		decision.Code = supply.PromotionPlanningApproved
	} else {
		if len(c.Payload) != 2 {
			return supply.PromotionReviewDecision{}, ErrInvalidRequest
		}
		decision.Code, _ = c.Payload["reason_code"].(string)
	}
	if !supply.ValidPromotionReviewDecision(decision.Approve, decision.Code) {
		return supply.PromotionReviewDecision{}, ErrInvalidRequest
	}
	return decision, nil
}

type vendorPromotionApprovalExecutor interface {
	executeVendorPromotionApproval(Principal, Change, func(context.Context, pgx.Tx) error) error
}

type VendorPromotionReviewExecutor struct {
	service  *supply.PostgresService
	policy   PromotionPolicyAuthorizer
	fallback Executor
	clock    func() time.Time
}

func NewVendorPromotionReviewExecutor(service *supply.PostgresService, policy PromotionPolicyAuthorizer, fallback Executor, clock func() time.Time) (*VendorPromotionReviewExecutor, error) {
	if service == nil || policy == nil || fallback == nil || clock == nil {
		return nil, ErrInvalidRequest
	}
	return &VendorPromotionReviewExecutor{service: service, policy: policy, fallback: fallback, clock: clock}, nil
}

func (e *VendorPromotionReviewExecutor) Execute(p Principal, c Change) error {
	if IsVendorPromotionReview(c.Command) {
		return ErrForbidden
	}
	return e.fallback.Execute(p, c)
}

func (e *VendorPromotionReviewExecutor) executeVendorPromotionApproval(p Principal, c Change, finalize func(context.Context, pgx.Tx) error) error {
	if !validPrincipal(p) || !p.PolicyEvaluated || !p.Capabilities[CapabilityCampaign] ||
		!p.PolicyPermissions["COMMUNICATIONS:PUBLISH"] || c.Status != StatusPending ||
		p.TenantID != c.TenantID || p.Country != c.Country || p.SubjectID == c.RequestedBy {
		return ErrForbidden
	}
	if !fresh(p, e.clock().UTC()) || !mfaSatisfied(p) {
		return ErrFreshMFARequired
	}
	decision, err := vendorPromotionDecision(c.Command)
	if err != nil {
		return err
	}
	decision.Tenant, decision.Country = p.TenantID, p.Country
	decision.Requester, decision.Approver = c.RequestedBy, p.SubjectID
	ctx, cancel := context.WithTimeout(context.Background(), adminOperationTimeout)
	defer cancel()
	err = e.service.ReviewPromotion(ctx, decision, func(ctx context.Context, tx pgx.Tx) error {
		return e.policy.AuthorizePromotion(ctx, tx, p, c)
	}, finalize)
	switch {
	case errors.Is(err, supply.ErrForbidden):
		return ErrForbidden
	case errors.Is(err, supply.ErrInvalidRequest):
		return ErrInvalidRequest
	case errors.Is(err, supply.ErrNotFound):
		return ErrChangeNotFound
	case errors.Is(err, supply.ErrConflict):
		return ErrRevisionConflict
	case err == nil, errors.Is(err, ErrForbidden), errors.Is(err, ErrFreshMFARequired), errors.Is(err, ErrRevisionConflict):
		return err
	default:
		return ErrExecutionFailed
	}
}
