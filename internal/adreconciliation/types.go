// Package adreconciliation records exact matches of advertising remittances
// and incoming bank credits from independent, authenticated authorities.
package adreconciliation

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
)

var (
	ErrInvalid     = errors.New("invalid advertising cash reconciliation request")
	ErrForbidden   = errors.New("advertising cash reconciliation authority required")
	ErrConflict    = errors.New("advertising cash reconciliation source or approval already used")
	ErrEvidence    = errors.New("independent advertising remittance and bank credit evidence must match exactly")
	ErrUnavailable = errors.New("advertising cash reconciliation evidence unavailable")
	ErrNotFound    = errors.New("original advertising cash receipt not found in scope")

	countryPattern = regexp.MustCompile(`^[A-Z]{2}$`)
	changePattern  = regexp.MustCompile(`^change-[a-f0-9]{64}$`)
)

// Guard evaluates current administrator authority or finalizes approval on the
// supplied transaction. An authority check can be called several times and
// must be safe in a read-only transaction. Both callbacks use this connection
// for all database work and cannot perform remote I/O.
type Guard func(context.Context, pgx.Tx) error

type ApplyRequest struct {
	ChangeID, RequestedBy, ApprovedBy, Reason  string
	TenantID, CountryCode                      string
	Provider, PublisherID, SettlementAccountID string
	RemittanceReference, BankMovementReference string
}

type ApplyAdjustmentRequest struct {
	ApplyRequest
	OriginalChangeID string
}

func ValidChangeID(value string) bool { return changePattern.MatchString(value) }

func (r ApplyRequest) scope() adcashevidence.Scope {
	return adcashevidence.Scope{
		TenantID: r.TenantID, CountryCode: r.CountryCode, Provider: r.Provider,
		PublisherID: r.PublisherID, SettlementAccountID: r.SettlementAccountID,
	}
}

func (r ApplyRequest) valid() bool {
	return validScope(r.TenantID, r.CountryCode) && r.scope().Valid() &&
		adcashevidence.ValidReference(r.ChangeID) && adcashevidence.ValidReference(r.RemittanceReference) &&
		adcashevidence.ValidReference(r.BankMovementReference) && validUUID(r.RequestedBy) && validUUID(r.ApprovedBy) &&
		r.RequestedBy != r.ApprovedBy && len(r.Reason) >= 8 && len(r.Reason) <= 500 &&
		utf8.ValidString(r.Reason) && strings.TrimSpace(r.Reason) == r.Reason && !strings.ContainsRune(r.Reason, 0)
}

func validUUID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

func validScope(tenantID, countryCode string) bool {
	return validUUID(tenantID) && countryPattern.MatchString(countryCode)
}

// Receipt captures an exact match of collected cash in its original currency.
type Receipt struct {
	ChangeID                 string    `json:"change_id"`
	TenantID                 string    `json:"tenant_id"`
	CountryCode              string    `json:"country_code"`
	Provider                 string    `json:"provider"`
	PublisherID              string    `json:"publisher_id"`
	SettlementAccountID      string    `json:"settlement_account_id"`
	RequestedBy              string    `json:"requested_by"`
	ApprovedBy               string    `json:"approved_by"`
	RemittanceAuthorityID    string    `json:"remittance_authority_id"`
	RemittanceReference      string    `json:"remittance_reference"`
	RemittanceEvidenceSHA256 string    `json:"remittance_evidence_sha256"`
	RemittanceFinalizedAt    time.Time `json:"remittance_finalized_at"`
	BankAuthorityID          string    `json:"bank_authority_id"`
	BankMovementReference    string    `json:"bank_movement_reference"`
	BankEvidenceSHA256       string    `json:"bank_evidence_sha256"`
	BankSettledAt            time.Time `json:"bank_settled_at"`
	Currency                 string    `json:"currency"`
	AmountMinor              int64     `json:"amount_minor"`
	RecordedAt               time.Time `json:"recorded_at"`
	AdjustedAmountMinor      int64     `json:"adjusted_amount_minor"`
	NettedInAmountMinor      int64     `json:"netted_in_amount_minor"`
}
