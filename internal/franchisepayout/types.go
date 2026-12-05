// Package franchisepayout reserves accrued entitlements and settles them only
// from an authenticated provider receipt. No administrator can mark a payout paid.
package franchisepayout

import (
	"context"
	"errors"
	"time"
)

var (
	ErrInvalid      = errors.New("invalid franchise payout request")
	ErrForbidden    = errors.New("franchise payout authority required")
	ErrConflict     = errors.New("franchise payout changed")
	ErrUnavailable  = errors.New("franchise payout provider unavailable")
	ErrUnverified   = errors.New("franchise payout evidence is not verified")
	ErrInsufficient = errors.New("insufficient reconciled franchise entitlement")
)

const (
	RequestPayout = "REQUEST_PAYOUT"
	CancelPayout  = "CANCEL_PAYOUT"
	RetryPayout   = "RETRY_PAYOUT"
	Queued        = "QUEUED"
	Dispatching   = "DISPATCHING"
	Unknown       = "UNKNOWN"
	Pending       = "PENDING"
	Paid          = "PAID"
	Failed        = "FAILED"
	Cancelled     = "CANCELLED"
	Review        = "REQUIRES_REVIEW"
)

type Request struct {
	HolderID      string `json:"holder_id"`
	BankReference string `json:"bank_reference"`
	AmountMinor   int64  `json:"amount_minor"`
	Currency      string `json:"currency"`
}

type RevisionCommand struct {
	PayoutID         string `json:"payout_id"`
	ExpectedRevision int64  `json:"expected_revision"`
}

type Payout struct {
	ID                     string    `json:"id"`
	Revision               int64     `json:"revision"`
	HolderID               string    `json:"holder_id"`
	BankReference          string    `json:"bank_reference"`
	AmountMinor            int64     `json:"amount_minor"`
	Currency               string    `json:"currency"`
	Status                 string    `json:"status"`
	ProviderReference      string    `json:"provider_reference,omitempty"`
	SettlementReference    string    `json:"settlement_reference,omitempty"`
	AttemptCount           int64     `json:"attempt_count"`
	RequiresReconciliation bool      `json:"requires_reconciliation"`
	CanCancel              bool      `json:"can_cancel"`
	CanRetry               bool      `json:"can_retry"`
	CreatedAt              time.Time `json:"created_at"`
	UpdatedAt              time.Time `json:"updated_at"`
}

type Account struct {
	HolderID               string `json:"holder_id"`
	HolderName             string `json:"holder_name,omitempty"`
	Currency               string `json:"currency"`
	EarnedMinor            int64  `json:"earned_minor"`
	PaidMinor              int64  `json:"paid_minor"`
	ReservedMinor          int64  `json:"reserved_minor"`
	AvailableMinor         int64  `json:"available_minor"`
	DebtMinor              int64  `json:"debt_minor"`
	RequiresReconciliation bool   `json:"requires_reconciliation"`
	BankReady              bool   `json:"bank_ready"`
	BankReference          string `json:"bank_reference,omitempty"`
}

type Workspace struct {
	ProviderConfigured bool      `json:"provider_configured"`
	Accounts           []Account `json:"accounts"`
	Payouts            []Payout  `json:"payouts"`
}

// Destination carries only scoped identity information and opaque tokens from
// the authenticated hosted verification authority; it is never a public DTO.
type Destination struct {
	TenantID               string `json:"tenant_id"`
	Country                string `json:"country"`
	HolderID               string `json:"holder_id"`
	BankReference          string `json:"bank_reference"`
	VerificationID         string `json:"verification_id"`
	ProviderVerificationID string `json:"provider_verification_id"`
	DestinationReference   string `json:"destination_reference"`
	ExpectedHolderName     string `json:"expected_holder_name"`
}

type DestinationProof struct {
	Destination
	Verified    bool   `json:"verified"`
	NameMatched bool   `json:"name_matched"`
	HolderName  string `json:"holder_name"`
}

type Transfer struct {
	Destination
	PayoutID    string `json:"payout_id"`
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
}

// Receipt.Status is NOT_FOUND, PENDING, SUCCEEDED or FAILED. A terminal receipt
// is immutable at its sequence. NOT_FOUND never releases an ambiguous transfer.
type Receipt struct {
	Transfer
	ProviderReference   string `json:"provider_reference"`
	ReceiptID           string `json:"receipt_id"`
	Status              string `json:"status"`
	Sequence            int64  `json:"sequence"`
	SettlementReference string `json:"settlement_reference,omitempty"`
}

type Provider interface {
	VerifyDestination(context.Context, Destination) (DestinationProof, error)
	Submit(context.Context, Transfer) (Receipt, error)
	Status(context.Context, Transfer) (Receipt, error)
}
