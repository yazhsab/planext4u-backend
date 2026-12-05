package fulfillment

import (
	"context"
	"github.com/yazhsab/planext4u-backend/internal/bankverification"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/franchisepayout"
	"regexp"
	"unicode/utf8"
)

type PayoutAuthorization struct{ TenantID, Country, ChangeID, RequestedBy, ApprovedBy, Reason string }
type PayoutRevisionInput struct {
	PayoutID         string `json:"payout_id"`
	ExpectedRevision int64  `json:"expected_revision"`
}
type PayoutDestination struct {
	TenantID               string `json:"tenant_id"`
	Country                string `json:"country"`
	AccountID              string `json:"account_id"`
	ApplicationRole        string `json:"application_role"`
	BankReference          string `json:"bank_reference"`
	VerificationID         string `json:"verification_id"`
	ProviderVerificationID string `json:"provider_verification_id"`
	DestinationReference   string `json:"destination_reference"`
	ExpectedHolderName     string `json:"expected_holder_name"`
}
type PayoutDestinationProof struct {
	PayoutDestination
	Verified    bool   `json:"verified"`
	NameMatched bool   `json:"name_matched"`
	HolderName  string `json:"holder_name"`
}
type PayoutTransfer struct {
	PayoutDestination
	PayoutID    string `json:"payout_id"`
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
}
type PayoutReceipt struct {
	PayoutTransfer
	ProviderReference   string `json:"provider_reference"`
	ReceiptID           string `json:"receipt_id"`
	Status              string `json:"status"`
	Sequence            int64  `json:"sequence"`
	SettlementReference string `json:"settlement_reference,omitempty"`
}
type PayoutProvider interface {
	VerifyDestination(context.Context, PayoutDestination) (PayoutDestinationProof, error)
	Submit(context.Context, PayoutTransfer) (PayoutReceipt, error)
	Status(context.Context, PayoutTransfer) (PayoutReceipt, error)
}
type SettlementHTTPProviderConfig = franchisepayout.HTTPProviderConfig
type settlementHTTPProvider struct{ transport *franchisepayout.HTTPProvider }

func NewSettlementHTTPProvider(config SettlementHTTPProviderConfig) (PayoutProvider, error) {
	transport, err := franchisepayout.NewHTTPProvider(config)
	if err != nil {
		return nil, ErrInvalidRequest
	}
	return &settlementHTTPProvider{transport}, nil
}
func (p *settlementHTTPProvider) VerifyDestination(ctx context.Context, d PayoutDestination) (PayoutDestinationProof, error) {
	var proof PayoutDestinationProof
	if !validPayoutDestination(d) {
		return proof, ErrInvalidRequest
	}
	err := p.transport.SettlementCall(ctx, "/v1/settlement-payout-destinations/verify", d, "", &proof)
	if err != nil {
		return proof, ErrPayoutUnavailable
	}
	if proof.PayoutDestination != d || !proof.Verified || !proof.NameMatched || bankverification.NormalizeName(proof.HolderName) != bankverification.NormalizeName(d.ExpectedHolderName) {
		return proof, ErrPayoutAuthority
	}
	return proof, nil
}
func (p *settlementHTTPProvider) Submit(ctx context.Context, t PayoutTransfer) (PayoutReceipt, error) {
	var receipt PayoutReceipt
	if !validPayoutTransfer(t) {
		return receipt, ErrInvalidRequest
	}
	if err := p.transport.SettlementCall(ctx, "/v1/settlement-payouts", t, "settlement-payout:"+t.PayoutID, &receipt); err != nil {
		return receipt, ErrPayoutUnavailable
	}
	if err := validatePayoutReceipt(t, receipt); err != nil || receipt.Status == "NOT_FOUND" {
		return receipt, ErrPayoutAuthority
	}
	return receipt, nil
}
func (p *settlementHTTPProvider) Status(ctx context.Context, t PayoutTransfer) (PayoutReceipt, error) {
	var receipt PayoutReceipt
	if !validPayoutTransfer(t) {
		return receipt, ErrInvalidRequest
	}
	if err := p.transport.SettlementCall(ctx, "/v1/settlement-payouts/lookup", t, "", &receipt); err != nil {
		return receipt, ErrPayoutUnavailable
	}
	return receipt, validatePayoutReceipt(t, receipt)
}
func payoutOpaque(s string) bool {
	return len(s) > 0 && len(s) <= 256 && regexp.MustCompile(`^[A-Za-z0-9._:/-]+$`).MatchString(s)
}
func validPayoutDestination(d PayoutDestination) bool {
	return fulfillmentIsUUID(d.TenantID) && regexp.MustCompile(`^[A-Z]{2}$`).MatchString(d.Country) && fulfillmentIsUUID(d.AccountID) && (d.ApplicationRole == "VENDOR" || d.ApplicationRole == "RIDER") && regexp.MustCompile(`^bankref_[A-Za-z0-9_-]{8,128}$`).MatchString(d.BankReference) && fulfillmentIsUUID(d.VerificationID) && payoutOpaque(d.ProviderVerificationID) && payoutOpaque(d.DestinationReference) && len(bankverification.NormalizeName(d.ExpectedHolderName)) >= 2 && utf8.RuneCountInString(d.ExpectedHolderName) <= 120
}
func validPayoutTransfer(t PayoutTransfer) bool {
	return validPayoutDestination(t.PayoutDestination) && fulfillmentIsUUID(t.PayoutID) && t.AmountMinor > 0 && t.AmountMinor <= financial.MaxSafeMinor && map[string]string{"IN": "INR", "NG": "NGN"}[t.Country] == t.Currency
}
func validatePayoutReceipt(t PayoutTransfer, r PayoutReceipt) error {
	if !validPayoutTransfer(t) || r.PayoutTransfer != t {
		return ErrPayoutAuthority
	}
	if r.Status == "NOT_FOUND" {
		if r.Sequence != 0 || r.ProviderReference != "" || r.ReceiptID != "" || r.SettlementReference != "" {
			return ErrPayoutAuthority
		}
		return nil
	}
	if r.Status != "PENDING" && r.Status != "SUCCEEDED" && r.Status != "FAILED" || r.Sequence < 1 || !payoutOpaque(r.ProviderReference) || !payoutOpaque(r.ReceiptID) || len(r.ReceiptID) < 8 {
		return ErrPayoutAuthority
	}
	if r.Status == "SUCCEEDED" && (!payoutOpaque(r.SettlementReference) || len(r.SettlementReference) < 8) || r.Status != "SUCCEEDED" && r.SettlementReference != "" {
		return ErrPayoutAuthority
	}
	return nil
}
