// Package adcashevidence reads final issued advertising remittances and
// settled incoming bank movements from independent authorities.
package adcashevidence

import (
	"context"
	"errors"
	"regexp"
	"time"
)

var (
	ErrInvalid     = errors.New("invalid advertising cash evidence configuration or lookup")
	ErrDenied      = errors.New("advertising cash evidence scope denied")
	ErrNotFound    = errors.New("advertising cash evidence receipt unavailable in scope")
	ErrUnavailable = errors.New("advertising cash evidence authority unavailable or returned unverifiable evidence")

	identifierPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	countryPattern    = regexp.MustCompile(`^[A-Z]{2}$`)
	currencyPattern   = regexp.MustCompile(`^[A-Z]{3}$`)
	digestPattern     = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// Scope identifies the registration at both authorities. SettlementAccountID
// is an opaque configured alias, never a routing number or bank account number.
type Scope struct {
	TenantID            string `json:"tenant_id"`
	CountryCode         string `json:"country_code"`
	Provider            string `json:"provider"`
	PublisherID         string `json:"publisher_id"`
	SettlementAccountID string `json:"settlement_account_id"`
}

func (s Scope) Valid() bool {
	return ValidReference(s.TenantID) && countryPattern.MatchString(s.CountryCode) &&
		ValidReference(s.Provider) && ValidReference(s.PublisherID) && ValidReference(s.SettlementAccountID)
}

func ValidScope(scope Scope) bool { return scope.Valid() }

// ValidReference checks the case-sensitive syntax of a canonical opaque ID.
func ValidReference(value string) bool { return identifierPattern.MatchString(value) }

// Lookup asks for exactly one authority-issued receipt in a registered scope.
type Lookup struct {
	Scope     Scope  `json:"scope"`
	Reference string `json:"reference"`
}

func (l Lookup) Valid() bool { return l.Scope.Valid() && ValidReference(l.Reference) }

type Remittance struct {
	Scope          Scope
	AuthorityID    string
	Reference      string
	Currency       string
	AmountMinor    int64
	FinalizedAt    time.Time
	ObservedAt     time.Time
	EvidenceSHA256 string
}

func (r Remittance) ValidFor(lookup Lookup) bool {
	return validReceipt(lookup, r.Scope, r.AuthorityID, r.Reference, r.Currency,
		r.AmountMinor, r.FinalizedAt, r.ObservedAt, r.EvidenceSHA256)
}

type BankMovement struct {
	Scope                 Scope
	AuthorityID           string
	Reference             string
	RemittanceAuthorityID string
	RemittanceReference   string
	Currency              string
	AmountMinor           int64
	SettledAt             time.Time
	ObservedAt            time.Time
	EvidenceSHA256        string
}

func (r BankMovement) ValidFor(lookup Lookup) bool {
	return r.RemittanceAuthorityID != r.AuthorityID && ValidReference(r.RemittanceAuthorityID) &&
		ValidReference(r.RemittanceReference) && validReceipt(lookup, r.Scope, r.AuthorityID,
		r.Reference, r.Currency, r.AmountMinor, r.SettledAt, r.ObservedAt, r.EvidenceSHA256)
}

func validReceipt(lookup Lookup, scope Scope, authorityID, reference, currency string,
	amount int64, effective, observed time.Time, digest string) bool {
	return lookup.Valid() && scope == lookup.Scope && reference == lookup.Reference &&
		ValidReference(authorityID) && currencyPattern.MatchString(currency) && amount > 0 &&
		!effective.IsZero() && !observed.IsZero() && !effective.After(observed) && digestPattern.MatchString(digest)
}

// Reader supplies authenticated source evidence. A caller must correlate both
// receipts before accounting for cash. EvidenceSHA256 is a stable fingerprint
// of authenticated claims, independent of the request nonce and observed time.
type Reader interface {
	ReadRemittance(context.Context, Lookup) (Remittance, error)
	ReadBankMovement(context.Context, Lookup) (BankMovement, error)
}
