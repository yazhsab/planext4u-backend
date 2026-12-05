package adminops

import (
	"errors"
	"time"
)

var (
	ErrInvalidRequest   = errors.New("invalid admin operation")
	ErrForbidden        = errors.New("admin operation forbidden")
	ErrFreshMFARequired = errors.New("fresh MFA is required")
	ErrFourEyesRequired = errors.New("a different approver is required")
	ErrChangeNotFound   = errors.New("admin change not found")
	ErrRevisionConflict = errors.New("admin change revision conflict")
	ErrInvalidState     = errors.New("invalid admin change state")
	ErrExecutionFailed  = errors.New("admin operation execution failed")
)

type Domain string

const (
	DomainCatalog      Domain = "CATALOG"
	DomainOrder        Domain = "ORDER"
	DomainPayment      Domain = "PAYMENT"
	DomainWallet       Domain = "WALLET"
	DomainCampaign     Domain = "CAMPAIGN"
	DomainCMS          Domain = "CMS"
	DomainSupport      Domain = "SUPPORT"
	DomainReporting    Domain = "REPORTING"
	DomainSupply       Domain = "SUPPLY"
	DomainRestaurant   Domain = "RESTAURANT"
	DomainDispatch     Domain = "DISPATCH"
	DomainSettlement   Domain = "SETTLEMENT"
	DomainFranchise    Domain = "FRANCHISE"
	DomainContent      Domain = "CONTENT"
	DomainPolicy       Domain = "POLICY"
	DomainCountry      Domain = "COUNTRY"
	DomainEmergency    Domain = "EMERGENCY"
	DomainIntelligence Domain = "INTELLIGENCE"
)

const (
	ActionCatalogUpsert       = "UPSERT"
	ActionCatalogPublish      = "PUBLISH"
	ActionCatalogUnpublish    = "UNPUBLISH"
	ActionCatalogApprove      = "APPROVE"
	ActionCatalogReject       = "REJECT"
	ActionOrderCancel         = "CANCEL"
	ActionOrderOverride       = "STATUS_OVERRIDE"
	ActionOrderRefundApprove  = "REFUND_APPROVE"
	ActionPaymentRefund       = "REFUND"
	ActionPaymentReconcile    = "RECONCILE"
	ActionPaymentCODCollect   = "MARK_COD_COLLECTED"
	ActionWalletAdjust        = "ADJUST"
	ActionWalletReverse       = "REVERSE"
	ActionWalletFreeze        = "FREEZE"
	ActionCampaignUpsert      = "UPSERT"
	ActionCampaignActivate    = "ACTIVATE"
	ActionCampaignPause       = "PAUSE"
	ActionCMSUpsert           = "UPSERT"
	ActionCMSPublish          = "PUBLISH"
	ActionCMSRollback         = "ROLLBACK"
	ActionSupportUpdate       = "UPDATE_CASE"
	ActionSupportEscalate     = "ESCALATE"
	ActionSupportResolve      = "RESOLVE"
	ActionReportingExport     = "EXPORT"
	ActionSupplyApprove       = "APPROVE_VENDOR"
	ActionSupplyReject        = "REJECT_VENDOR"
	ActionSupplyVisitVerify   = "VERIFY_FIELD_VISIT"
	ActionRestaurantApprove   = "APPROVE_RESTAURANT"
	ActionRestaurantSuspend   = "SUSPEND_RESTAURANT"
	ActionRestaurantOverride  = "ORDER_OVERRIDE"
	ActionDispatchOffer       = "OFFER_TASK"
	ActionDispatchReassign    = "REASSIGN_TASK"
	ActionDispatchSuspend     = "SUSPEND_RIDER"
	ActionSettlementApprove   = "APPROVE_PAYOUT"
	ActionSettlementReconcile = "RECONCILE"
	ActionSettlementRetry     = "RETRY_PAYOUT"
	ActionSettlementCancel    = "CANCEL_PAYOUT"
	ActionFranchiseAssign     = "ASSIGN_TERRITORY"
	ActionFranchiseSLA        = "UPDATE_SLA"
	ActionFranchiseCheckIn    = "CHECKIN_OVERRIDE"
	ActionContentModerate     = "MODERATE"
	ActionContentRestore      = "RESTORE"
	ActionPolicyUpsert        = "UPSERT"
	ActionPolicyPublish       = "PUBLISH"
	ActionCountryUpdate       = "UPDATE"
	ActionEmergencyEscalate   = "ESCALATE"
	ActionEmergencySLA        = "SLA_OVERRIDE"
	ActionIntelligencePublish = "PUBLISH"
	ActionIntelligenceDismiss = "DISMISS"
)

const (
	CapabilityCatalog      = "admin.catalog.manage"
	CapabilityOrder        = "admin.order.manage"
	CapabilityPayment      = "admin.payment.manage"
	CapabilityWallet       = "admin.wallet.manage"
	CapabilityCampaign     = "admin.campaign.manage"
	CapabilityCMS          = "admin.config.manage"
	CapabilitySupport      = "admin.support.manage"
	CapabilityReporting    = "admin.reporting.export"
	CapabilitySupply       = "admin.supply.manage"
	CapabilityRestaurant   = "admin.restaurant.manage"
	CapabilityDispatch     = "admin.dispatch.manage"
	CapabilitySettlement   = "admin.settlement.manage"
	CapabilityFranchise    = "admin.franchise.manage"
	CapabilityContent      = "admin.content.manage"
	CapabilityPolicy       = "admin.policy.manage"
	CapabilityCountry      = "admin.country.manage"
	CapabilityEmergency    = "admin.emergency.manage"
	CapabilityIntelligence = "admin.intelligence.manage"
)

type Principal struct {
	Roles             []string
	PolicyPermissions map[string]bool
	PolicyEvaluated   bool
	TenantID          string
	Country           string
	SubjectID         string
	Capabilities      map[string]bool
	AuthMethods       []string
	AuthenticatedAt   time.Time
}

type Command struct {
	Domain        Domain         `json:"domain"`
	Action        string         `json:"action"`
	TargetID      string         `json:"target_id"`
	Reason        string         `json:"reason"`
	Payload       map[string]any `json:"payload"`
	CorrelationID string         `json:"correlation_id"`
}

type Risk string

const (
	RiskStandard Risk = "STANDARD"
	RiskHigh     Risk = "HIGH"
)

type Status string

const (
	StatusPending  Status = "PENDING_APPROVAL"
	StatusExecuted Status = "EXECUTED"
	StatusRejected Status = "REJECTED"
)

type Change struct {
	ID          string    `json:"id"`
	Revision    int64     `json:"revision"`
	TenantID    string    `json:"tenant_id"`
	Country     string    `json:"country"`
	Command     Command   `json:"command"`
	Risk        Risk      `json:"risk"`
	Status      Status    `json:"status"`
	RequestedBy string    `json:"requested_by"`
	ApprovedBy  string    `json:"approved_by,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type AuditEvent struct {
	Sequence      int64     `json:"sequence"`
	TenantID      string    `json:"tenant_id"`
	Country       string    `json:"country"`
	ActorID       string    `json:"actor_id"`
	Action        string    `json:"action"`
	TargetID      string    `json:"target_id"`
	Outcome       string    `json:"outcome"`
	Reason        string    `json:"reason"`
	CorrelationID string    `json:"correlation_id"`
	CreatedAt     time.Time `json:"created_at"`
}

// Executor applies an approved command to its owning domain. Implementations
// must use Change.ID as their idempotency key because approval delivery may be
// retried after a timeout.
type Executor interface {
	Execute(Principal, Change) error
}

type ExecuteFunc func(Principal, Change) error

func (function ExecuteFunc) Execute(principal Principal, change Change) error {
	return function(principal, change)
}
