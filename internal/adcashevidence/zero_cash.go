package adcashevidence

import (
	"context"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/financial"
)

const (
	zeroCashPublisherPath  = "/v1/advertising-cash/zero-cash-settlements/lookup"
	zeroCashAccountPath    = "/v1/advertising-cash/non-cash-confirmations/lookup"
	zeroCashPublisherFinal = "FINAL_ZERO_CASH_SETTLEMENT"
	zeroCashAccountFinal   = "FINAL_NON_CASH_CONFIRMATION"
	zeroCashBasis          = "FULLY_OFFSET_NO_TRANSFER"
)

// ZeroCashClaims is a final issued settlement whose entire gross amount was
// recovered against earlier earnings. It cannot establish an incoming credit.
// A zero account balance, missing bank movement or failed lookup is insufficient.
type ZeroCashClaims NettedRemittanceClaims

type ZeroCashSettlement struct {
	ZeroCashClaims
	ObservedAt     time.Time
	EvidenceSHA256 string
}

type NonCashConfirmationClaims struct {
	Scope                        Scope     `json:"scope"`
	AuthorityID                  string    `json:"authority_id"`
	Reference                    string    `json:"reference"`
	Basis                        string    `json:"basis"`
	PublisherAuthorityID         string    `json:"publisher_authority_id"`
	PublisherSettlementReference string    `json:"publisher_settlement_reference"`
	PublisherEvidenceSHA256      string    `json:"publisher_evidence_sha256"`
	Currency                     string    `json:"currency"`
	CashAmountMinor              int64     `json:"cash_amount_minor"`
	FinalizedAt                  time.Time `json:"finalized_at"`
}

// NonCashConfirmation is an independently authenticated, final accounting
// acknowledgement that the exact publisher settlement requires no transfer.
// The authority must derive this disposition from its authoritative settlement
// record; an empty statement or a 404 cannot be converted into this receipt.
type NonCashConfirmation struct {
	NonCashConfirmationClaims
	ObservedAt     time.Time
	EvidenceSHA256 string
}

type ZeroCashReader interface {
	ReadZeroCashSettlement(context.Context, Lookup) (ZeroCashSettlement, error)
	ReadNonCashConfirmation(context.Context, Lookup) (NonCashConfirmation, error)
}

var _ ZeroCashReader = (*Client)(nil)

func (r ZeroCashSettlement) ValidFor(l Lookup) bool {
	if !l.Valid() || r.Scope != l.Scope || r.Reference != l.Reference || r.Scope.CountryCode != "IN" || r.Currency != "INR" ||
		!ValidReference(r.AuthorityID) || r.AmountMinor != 0 || r.GrossAmountMinor < 1 || r.GrossAmountMinor > financial.MaxSafeMinor ||
		r.FinalizedAt.IsZero() || r.ObservedAt.IsZero() || r.FinalizedAt.After(r.ObservedAt) || !digestPattern.MatchString(r.EvidenceSHA256) ||
		len(r.Deductions) < 1 || len(r.Deductions) > maxNettingDeductions {
		return false
	}
	remaining := r.GrossAmountMinor
	originals := map[string]bool{r.Reference: true}
	for _, d := range r.Deductions {
		if !ValidReference(d.OriginalRemittanceReference) || d.OriginalRemittanceReference == r.Reference {
			return false
		}
		originals[d.OriginalRemittanceReference] = true
	}
	used := map[string]bool{}
	for _, d := range r.Deductions {
		if !ValidReference(d.Reference) || originals[d.Reference] || used[d.Reference] || d.AmountMinor < 1 || d.AmountMinor > remaining ||
			d.FinalizedAt.IsZero() || d.FinalizedAt.After(r.FinalizedAt) {
			return false
		}
		used[d.Reference] = true
		remaining -= d.AmountMinor
	}
	return remaining == 0
}

func (r NonCashConfirmation) ValidFor(l Lookup) bool {
	return l.Valid() && r.Scope == l.Scope && r.Reference == l.Reference && r.Scope.CountryCode == "IN" && r.Currency == "INR" &&
		ValidReference(r.AuthorityID) && ValidReference(r.PublisherAuthorityID) && r.AuthorityID != r.PublisherAuthorityID &&
		ValidReference(r.PublisherSettlementReference) && digestPattern.MatchString(r.PublisherEvidenceSHA256) && r.CashAmountMinor == 0 &&
		r.Basis == zeroCashBasis && !r.FinalizedAt.IsZero() && !r.ObservedAt.IsZero() && !r.FinalizedAt.After(r.ObservedAt) && digestPattern.MatchString(r.EvidenceSHA256)
}

func (r ZeroCashSettlement) CanonicalClaims() ZeroCashClaims {
	return ZeroCashClaims(canonicalNettedRemittance(NettedRemittanceClaims(r.ZeroCashClaims)))
}

func ZeroCashFingerprint(v ZeroCashClaims) (string, error) {
	return evidenceDigest(zeroCashPublisherFinal, ZeroCashClaims(canonicalNettedRemittance(NettedRemittanceClaims(v))))
}

func NonCashConfirmationFingerprint(v NonCashConfirmationClaims) (string, error) {
	v.FinalizedAt = v.FinalizedAt.UTC()
	return evidenceDigest(zeroCashAccountFinal, v)
}

type ConfirmedZeroCashSettlement struct {
	Publisher ZeroCashSettlement
	Account   NonCashConfirmation
}

// A missing amount must not become an implicit zero during JSON decoding.
type zeroCashWireClaims struct {
	ZeroCashClaims
	AmountMinor *int64 `json:"amount_minor"`
}
type nonCashWireClaims struct {
	NonCashConfirmationClaims
	CashAmountMinor *int64 `json:"cash_amount_minor"`
}

func (s ConfirmedZeroCashSettlement) ValidFor(publisher, account Lookup) bool {
	return s.Publisher.ValidFor(publisher) && s.Account.ValidFor(account) && publisher.Scope == account.Scope &&
		s.Account.PublisherAuthorityID == s.Publisher.AuthorityID && s.Account.PublisherSettlementReference == s.Publisher.Reference &&
		s.Account.PublisherEvidenceSHA256 == s.Publisher.EvidenceSHA256 && !s.Account.FinalizedAt.Before(s.Publisher.FinalizedAt)
}

func (c *Client) ReadZeroCashSettlement(ctx context.Context, lookup Lookup) (ZeroCashSettlement, error) {
	if ctx == nil || !lookup.Valid() || lookup.Scope.CountryCode != "IN" {
		return ZeroCashSettlement{}, ErrInvalid
	}
	if c == nil || c.http == nil {
		return ZeroCashSettlement{}, ErrUnavailable
	}
	var reply wireResponse[zeroCashWireClaims]
	window, err := lookupAt(ctx, c.http, c.remittance.withPath(zeroCashPublisherPath), lookup, &reply, nettingMaxBody)
	if err != nil {
		return ZeroCashSettlement{}, err
	}
	if reply.Receipt.AmountMinor == nil {
		return ZeroCashSettlement{}, ErrUnavailable
	}
	reply.Receipt.ZeroCashClaims.AmountMinor = *reply.Receipt.AmountMinor
	claims := ZeroCashClaims(canonicalNettedRemittance(NettedRemittanceClaims(reply.Receipt.ZeroCashClaims)))
	digest, err := ZeroCashFingerprint(claims)
	result := ZeroCashSettlement{claims, reply.ObservedAt.UTC(), digest}
	if err != nil || reply.Status != zeroCashPublisherFinal || claims.AuthorityID != c.remittance.id || !window.contains(reply.ObservedAt) || !result.ValidFor(lookup) {
		return ZeroCashSettlement{}, ErrUnavailable
	}
	return result, nil
}

func (c *Client) ReadNonCashConfirmation(ctx context.Context, lookup Lookup) (NonCashConfirmation, error) {
	if ctx == nil || !lookup.Valid() || lookup.Scope.CountryCode != "IN" {
		return NonCashConfirmation{}, ErrInvalid
	}
	if c == nil || c.http == nil {
		return NonCashConfirmation{}, ErrUnavailable
	}
	var reply wireResponse[nonCashWireClaims]
	window, err := lookupAt(ctx, c.http, c.bankMovement.withPath(zeroCashAccountPath), lookup, &reply, maxBody)
	if err != nil {
		return NonCashConfirmation{}, err
	}
	if reply.Receipt.CashAmountMinor == nil {
		return NonCashConfirmation{}, ErrUnavailable
	}
	claims := reply.Receipt.NonCashConfirmationClaims
	claims.CashAmountMinor = *reply.Receipt.CashAmountMinor
	claims.FinalizedAt = claims.FinalizedAt.UTC()
	digest, err := NonCashConfirmationFingerprint(claims)
	result := NonCashConfirmation{claims, reply.ObservedAt.UTC(), digest}
	if err != nil || reply.Status != zeroCashAccountFinal || claims.AuthorityID != c.bankMovement.id || claims.PublisherAuthorityID != c.remittance.id || !window.contains(reply.ObservedAt) || !result.ValidFor(lookup) {
		return NonCashConfirmation{}, ErrUnavailable
	}
	return result, nil
}
