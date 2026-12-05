package adminops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
	"github.com/yazhsab/planext4u-backend/internal/adgeography"
	"github.com/yazhsab/planext4u-backend/internal/adreconciliation"
)

const (
	ActionReconcileAdCash           = "RECONCILE_AD_CASH_RECEIPT"
	ActionReconcileAdCashAdjustment = "RECONCILE_AD_CASH_ADJUSTMENT"
	ActionReconcileAdCashNetting    = "RECONCILE_AD_CASH_NETTING"
	ActionReconcileAdZeroCash       = "RECONCILE_AD_ZERO_CASH_SETTLEMENT"
	ActionReconcileAdSplitCredits   = "RECONCILE_AD_SPLIT_CREDIT_SETTLEMENT"
	ActionReconcileAdSplitDebit     = "RECONCILE_AD_SPLIT_CREDIT_DEBIT"
	ActionReconcileAdFeeTax         = "RECONCILE_AD_FEE_TAX_STATEMENT"
	ActionAttributeAdGeography      = "ATTRIBUTE_AD_GEOGRAPHIC_REVENUE"
	AdCashTarget                    = "advertising-cash-receipt"
	AdZeroCashTarget                = "advertising-zero-cash-settlement"
	AdSplitCreditTarget             = "advertising-split-credit-settlement"
)

var (
	ErrAdCashEvidence = errors.New("advertising cash receipt evidence does not match")
	ErrAdCashConflict = errors.New("advertising cash receipt evidence is already recorded or the request changed")
)

func IsAdCashReconciliation(c Command) bool {
	return c.Domain == DomainPolicy && (c.Action == ActionReconcileAdCash || c.Action == ActionReconcileAdCashAdjustment || c.Action == ActionReconcileAdCashNetting || c.Action == ActionReconcileAdZeroCash || c.Action == ActionReconcileAdSplitCredits || c.Action == ActionReconcileAdSplitDebit || c.Action == ActionReconcileAdFeeTax || c.Action == ActionAttributeAdGeography)
}

func adCashReferences(c Command, bound bool) (string, string, bool) {
	if c.Action == ActionReconcileAdFeeTax {
		p, a, _, ok := adFeeTaxTerms(c, bound)
		return p, a, ok
	}
	if c.Action == ActionAttributeAdGeography {
		ref, _, ok := adGeographyTerms(c, bound)
		return ref, "", ok
	}
	length := 2
	if bound {
		length++
	}
	if !IsAdCashReconciliation(c) || len(c.Payload) != length {
		return "", "", false
	}
	publisherKey, bankKey := "remittance_reference", "bank_movement_reference"
	if c.Action == ActionReconcileAdCashAdjustment || c.Action == ActionReconcileAdSplitDebit {
		if !adreconciliation.ValidChangeID(c.TargetID) {
			return "", "", false
		}
		publisherKey, bankKey = "publisher_adjustment_reference", "bank_debit_reference"
	} else if c.Action == ActionReconcileAdZeroCash {
		if c.TargetID != AdZeroCashTarget {
			return "", "", false
		}
		publisherKey, bankKey = "publisher_settlement_reference", "account_confirmation_reference"
	} else if c.Action == ActionReconcileAdSplitCredits {
		if c.TargetID != AdSplitCreditTarget {
			return "", "", false
		}
		publisherKey, bankKey = "publisher_remittance_reference", "account_confirmation_reference"
	} else if c.TargetID != AdCashTarget {
		return "", "", false
	}
	remittance, _ := c.Payload[publisherKey].(string)
	bank, _ := c.Payload[bankKey].(string)
	return remittance, bank, adcashevidence.ValidReference(remittance) && adcashevidence.ValidReference(bank)
}

// AdvertisingCashBinding is configured outside the admin request. The fingerprint
// prevents an existing proposal from being applied to a different evidence source
// or account when a process restarts with new bindings.
type AdvertisingCashBinding struct {
	Scope                                  adcashevidence.Scope
	RemittanceAuthorityID, BankAuthorityID string
	AdjustmentsEnabled                     bool   `json:"-"`
	NettingEnabled                         bool   `json:"-"`
	ZeroCashEnabled                        bool   `json:"-"`
	SplitCreditsEnabled                    bool   `json:"-"`
	SplitDebitsEnabled                     bool   `json:"-"`
	FeeTaxEnabled                          bool   `json:"-"`
	GeographicAuthorityID                  string `json:"-"`
}

func (b AdvertisingCashBinding) fingerprint() string {
	raw, _ := json.Marshal(b)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (b AdvertisingCashBinding) commandFingerprint(c Command) string {
	if c.Action == ActionReconcileAdFeeTax {
		raw, _ := json.Marshal([]string{"advertising-fee-tax-binding-v1", b.fingerprint()})
		sum := sha256.Sum256(raw)
		return hex.EncodeToString(sum[:])
	}
	if c.Action == ActionReconcileAdSplitDebit {
		raw, _ := json.Marshal([]string{"advertising-split-credit-debit-binding-v1", b.fingerprint()})
		sum := sha256.Sum256(raw)
		return hex.EncodeToString(sum[:])
	}
	if c.Action == ActionReconcileAdSplitCredits {
		raw, _ := json.Marshal([]string{"advertising-split-credit-binding-v1", b.fingerprint()})
		sum := sha256.Sum256(raw)
		return hex.EncodeToString(sum[:])
	}
	if c.Action == ActionReconcileAdZeroCash {
		raw, _ := json.Marshal([]string{"advertising-zero-cash-binding-v1", b.fingerprint()})
		sum := sha256.Sum256(raw)
		return hex.EncodeToString(sum[:])
	}
	if c.Action == ActionReconcileAdCashNetting {
		raw, _ := json.Marshal([]string{"advertising-netting-binding-v1", b.fingerprint()})
		sum := sha256.Sum256(raw)
		return hex.EncodeToString(sum[:])
	}
	if c.Action != ActionAttributeAdGeography {
		return b.fingerprint()
	}
	raw, _ := json.Marshal([]string{"advertising-geography-binding-v1", b.fingerprint(), b.GeographicAuthorityID})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

type AdvertisingCashScopeLookup func(tenantID, country string) (AdvertisingCashBinding, bool)

type AdvertisingCashAuthorizer interface {
	AuthorizeAdCashMutation(context.Context, pgx.Tx, Principal, Change) error
}

type advertisingCashApprovalExecutor interface {
	adCashBinding(tenantID, country string) (AdvertisingCashBinding, bool)
	executeAdCashApproval(Principal, Change, func(context.Context, pgx.Tx) error) error
}

type AdvertisingCashExecutor struct {
	service   *adreconciliation.Service
	scopes    AdvertisingCashScopeLookup
	policy    AdvertisingCashAuthorizer
	fallback  Executor
	clock     func() time.Time
	geography *adgeography.Service
}

func NewAdvertisingCashExecutor(service *adreconciliation.Service, scopes AdvertisingCashScopeLookup, policy AdvertisingCashAuthorizer, fallback Executor, clock func() time.Time) (*AdvertisingCashExecutor, error) {
	if service == nil || scopes == nil || policy == nil || fallback == nil || clock == nil {
		return nil, ErrInvalidRequest
	}
	return &AdvertisingCashExecutor{service: service, scopes: scopes, policy: policy, fallback: fallback, clock: clock}, nil
}

// EnableGeography is called only while assembling the runtime, before serving.
func (e *AdvertisingCashExecutor) EnableGeography(service *adgeography.Service) error {
	if e == nil || service == nil {
		return ErrInvalidRequest
	}
	e.geography = service
	return nil
}

func (e *AdvertisingCashExecutor) Execute(p Principal, c Change) error {
	if IsAdCashReconciliation(c.Command) {
		return ErrForbidden
	}
	return e.fallback.Execute(p, c)
}

func (e *AdvertisingCashExecutor) adCashBinding(tenantID, country string) (AdvertisingCashBinding, bool) {
	b, ok := e.scopes(tenantID, country)
	return b, ok && (!b.AdjustmentsEnabled || e.service.SupportsAdjustments()) &&
		(!b.NettingEnabled || b.Scope.CountryCode == "IN" && e.service.SupportsNetting()) &&
		(!b.ZeroCashEnabled || b.Scope.CountryCode == "IN" && e.service.SupportsZeroCash()) &&
		(!b.SplitCreditsEnabled || b.Scope.CountryCode == "IN" && e.service.SupportsSplitCredits()) &&
		(!b.SplitDebitsEnabled || b.Scope.CountryCode == "IN" && e.service.SupportsSplitCreditAdjustments()) &&
		(!b.FeeTaxEnabled || b.Scope.CountryCode == "IN" && e.service.SupportsFeeTax()) &&
		adcashevidence.ValidScope(b.Scope) && b.Scope.TenantID == tenantID && b.Scope.CountryCode == country &&
		adcashevidence.ValidReference(b.RemittanceAuthorityID) && adcashevidence.ValidReference(b.BankAuthorityID) && b.RemittanceAuthorityID != b.BankAuthorityID &&
		(b.GeographicAuthorityID == "" || e.geography != nil && adcashevidence.ValidReference(b.GeographicAuthorityID) && b.GeographicAuthorityID != b.RemittanceAuthorityID && b.GeographicAuthorityID != b.BankAuthorityID)
}

func (e *AdvertisingCashExecutor) executeAdCashApproval(p Principal, c Change, finalize func(context.Context, pgx.Tx) error) error {
	if !IsAdCashReconciliation(c.Command) || finalize == nil || !validPrincipal(p) || !p.PolicyEvaluated ||
		!p.Capabilities[CapabilityPolicy] || !p.PolicyPermissions["PROGRAM_SETUP:PUBLISH"] || p.SubjectID == c.RequestedBy ||
		p.TenantID != c.TenantID || p.Country != c.Country || c.Status != StatusPending {
		return ErrForbidden
	}
	if !fresh(p, e.clock().UTC()) || !mfaSatisfied(p) {
		return ErrFreshMFARequired
	}
	binding, ok := e.adCashBinding(p.TenantID, p.Country)
	if !ok || (c.Command.Action == ActionReconcileAdCashAdjustment && !binding.AdjustmentsEnabled) ||
		(c.Command.Action == ActionReconcileAdCashNetting && !binding.NettingEnabled) || c.Command.Payload["binding_sha256"] != binding.commandFingerprint(c.Command) {
		return ErrForbidden
	}
	if c.Command.Action == ActionReconcileAdZeroCash && !binding.ZeroCashEnabled {
		return ErrForbidden
	}
	if c.Command.Action == ActionReconcileAdSplitCredits && !binding.SplitCreditsEnabled {
		return ErrForbidden
	}
	if c.Command.Action == ActionReconcileAdSplitDebit && !binding.SplitDebitsEnabled {
		return ErrForbidden
	}
	if c.Command.Action == ActionReconcileAdFeeTax {
		if !binding.FeeTaxEnabled {
			return ErrForbidden
		}
		return e.executeFeeTaxApproval(p, c, binding, finalize)
	}
	if c.Command.Action == ActionAttributeAdGeography {
		return e.executeGeographicApproval(p, c, binding, finalize)
	}
	scope := binding.Scope
	remittance, bank, ok := adCashReferences(c.Command, true)
	if !ok {
		return ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(context.Background(), adminOperationTimeout)
	defer cancel()
	request := adreconciliation.ApplyRequest{
		ChangeID: c.ID, RequestedBy: c.RequestedBy, ApprovedBy: p.SubjectID, Reason: c.Command.Reason,
		TenantID: scope.TenantID, CountryCode: scope.CountryCode, Provider: scope.Provider,
		PublisherID: scope.PublisherID, SettlementAccountID: scope.SettlementAccountID,
		RemittanceReference: remittance, BankMovementReference: bank,
	}
	guard := func(ctx context.Context, tx pgx.Tx) error {
		return e.policy.AuthorizeAdCashMutation(ctx, tx, p, c)
	}
	var err error
	if c.Command.Action == ActionReconcileAdSplitDebit {
		_, err = e.service.ApplySplitCreditAdjustment(ctx, adreconciliation.ApplyAdjustmentRequest{ApplyRequest: request, OriginalChangeID: c.Command.TargetID}, guard, finalize)
	} else if c.Command.Action == ActionReconcileAdCashAdjustment {
		_, err = e.service.ApplyAdjustment(ctx, adreconciliation.ApplyAdjustmentRequest{ApplyRequest: request, OriginalChangeID: c.Command.TargetID}, guard, finalize)
	} else if c.Command.Action == ActionReconcileAdCashNetting {
		_, err = e.service.ApplyNettedDeposit(ctx, request, guard, finalize)
	} else if c.Command.Action == ActionReconcileAdZeroCash {
		_, err = e.service.ApplyZeroCash(ctx, adreconciliation.ZeroCashRequest{ChangeID: request.ChangeID, TenantID: request.TenantID, CountryCode: request.CountryCode, RequestedBy: request.RequestedBy, ApprovedBy: request.ApprovedBy, Reason: request.Reason,
			Provider: request.Provider, PublisherID: request.PublisherID, SettlementAccountID: request.SettlementAccountID, PublisherSettlementReference: remittance, AccountConfirmationReference: bank}, guard, finalize)
	} else if c.Command.Action == ActionReconcileAdSplitCredits {
		_, err = e.service.ApplySplitCredits(ctx, adreconciliation.SplitCreditRequest{ChangeID: request.ChangeID, TenantID: request.TenantID, CountryCode: request.CountryCode, RequestedBy: request.RequestedBy, ApprovedBy: request.ApprovedBy, Reason: request.Reason,
			Provider: request.Provider, PublisherID: request.PublisherID, SettlementAccountID: request.SettlementAccountID, PublisherRemittanceReference: remittance, AccountConfirmationReference: bank}, guard, finalize)
	} else {
		_, err = e.service.Apply(ctx, request, guard, finalize)
	}
	switch {
	case errors.Is(err, adreconciliation.ErrInvalid):
		return ErrInvalidRequest
	case errors.Is(err, adreconciliation.ErrForbidden):
		return ErrForbidden
	case errors.Is(err, adreconciliation.ErrEvidence):
		return ErrAdCashEvidence
	case errors.Is(err, adreconciliation.ErrConflict):
		return ErrAdCashConflict
	case err == nil, errors.Is(err, ErrRevisionConflict), errors.Is(err, ErrForbidden), errors.Is(err, ErrFreshMFARequired):
		return err
	default:
		return ErrExecutionFailed
	}
}
