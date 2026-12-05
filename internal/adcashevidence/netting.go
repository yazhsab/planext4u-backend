package adcashevidence

import (
	"context"
	"sort"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/financial"
)

const (
	nettedRemittancePath  = "/v1/advertising-cash/netted-remittances/lookup"
	nettedRemittanceFinal = "FINAL_NETTED_REMITTANCE"
	nettingMaxBody        = 64 << 10
	maxNettingDeductions  = 50
)

// NettingDeduction is a publisher correction recovered from this remittance.
// It identifies the earlier remittance, without asserting a bank debit.
type NettingDeduction struct {
	OriginalRemittanceReference string    `json:"original_remittance_reference"`
	Reference                   string    `json:"reference"`
	AmountMinor                 int64     `json:"amount_minor"`
	FinalizedAt                 time.Time `json:"finalized_at"`
}

// NettedRemittanceClaims separates the actual incoming cash from the current
// period's gross amount. Gross must equal cash plus the listed recoveries.
// Fees, withholding and estimates cannot be substituted for these recoveries.
type NettedRemittanceClaims struct {
	Scope            Scope              `json:"scope"`
	AuthorityID      string             `json:"authority_id"`
	Reference        string             `json:"reference"`
	Currency         string             `json:"currency"`
	AmountMinor      int64              `json:"amount_minor"`
	GrossAmountMinor int64              `json:"gross_amount_minor"`
	Deductions       []NettingDeduction `json:"deductions"`
	FinalizedAt      time.Time          `json:"finalized_at"`
}

type NettedRemittance struct {
	NettedRemittanceClaims
	ObservedAt     time.Time
	EvidenceSHA256 string
}

type NettingReader interface {
	ReadNettedRemittance(context.Context, Lookup) (NettedRemittance, error)
}

var _ NettingReader = (*Client)(nil)

func (r NettedRemittance) ValidFor(lookup Lookup) bool {
	if r.Scope.CountryCode != "IN" || r.Currency != "INR" ||
		!validReceipt(lookup, r.Scope, r.AuthorityID, r.Reference, r.Currency,
			r.AmountMinor, r.FinalizedAt, r.ObservedAt, r.EvidenceSHA256) ||
		r.GrossAmountMinor > financial.MaxSafeMinor || r.GrossAmountMinor <= r.AmountMinor ||
		len(r.Deductions) == 0 || len(r.Deductions) > maxNettingDeductions {
		return false
	}
	remaining := r.GrossAmountMinor - r.AmountMinor
	originals := map[string]bool{r.Reference: true}
	for _, d := range r.Deductions {
		if !ValidReference(d.OriginalRemittanceReference) || d.OriginalRemittanceReference == r.Reference {
			return false
		}
		originals[d.OriginalRemittanceReference] = true
	}
	used := make(map[string]bool, len(r.Deductions))
	for _, d := range r.Deductions {
		if !ValidReference(d.Reference) || originals[d.Reference] || used[d.Reference] ||
			d.AmountMinor <= 0 || d.AmountMinor > remaining || d.FinalizedAt.IsZero() || d.FinalizedAt.After(r.FinalizedAt) {
			return false
		}
		used[d.Reference] = true
		remaining -= d.AmountMinor
	}
	return remaining == 0
}

func canonicalNettedRemittance(v NettedRemittanceClaims) NettedRemittanceClaims {
	v.FinalizedAt = v.FinalizedAt.UTC()
	v.Deductions = append([]NettingDeduction(nil), v.Deductions...)
	for i := range v.Deductions {
		v.Deductions[i].FinalizedAt = v.Deductions[i].FinalizedAt.UTC()
	}
	sort.Slice(v.Deductions, func(i, j int) bool { return v.Deductions[i].Reference < v.Deductions[j].Reference })
	return v
}

// NettedRemittanceFingerprint preserves semantic evidence across lookup nonces,
// source ordering and equivalent India/UTC timestamps. Existing cash digests
// retain their original status and field format.
func NettedRemittanceFingerprint(v NettedRemittanceClaims) (string, error) {
	return evidenceDigest(nettedRemittanceFinal, canonicalNettedRemittance(v))
}

func (r NettedRemittance) CanonicalClaims() NettedRemittanceClaims {
	return canonicalNettedRemittance(r.NettedRemittanceClaims)
}

func (c *Client) ReadNettedRemittance(ctx context.Context, lookup Lookup) (NettedRemittance, error) {
	if ctx == nil || !lookup.Valid() || lookup.Scope.CountryCode != "IN" {
		return NettedRemittance{}, ErrInvalid
	}
	if c == nil || c.http == nil {
		return NettedRemittance{}, ErrUnavailable
	}
	var reply wireResponse[NettedRemittanceClaims]
	window, err := lookupAt(ctx, c.http, c.remittance.withPath(nettedRemittancePath), lookup, &reply, nettingMaxBody)
	if err != nil {
		return NettedRemittance{}, err
	}
	claims := canonicalNettedRemittance(reply.Receipt)
	digest, err := NettedRemittanceFingerprint(claims)
	result := NettedRemittance{NettedRemittanceClaims: claims, ObservedAt: reply.ObservedAt.UTC(), EvidenceSHA256: digest}
	if err != nil || reply.Status != nettedRemittanceFinal || claims.AuthorityID != c.remittance.id ||
		!window.contains(reply.ObservedAt) || !result.ValidFor(lookup) {
		return NettedRemittance{}, ErrUnavailable
	}
	return result, nil
}

// NettedDeposit includes one actual incoming bank credit. Deductions are
// publisher recoveries and must never be passed to the settled-debit workflow.
type NettedDeposit struct {
	Remittance NettedRemittance
	Bank       BankMovement
}

func (d NettedDeposit) ValidFor(remittanceLookup, bankLookup Lookup) bool {
	return d.Remittance.ValidFor(remittanceLookup) && d.Bank.ValidFor(bankLookup) &&
		remittanceLookup.Scope == bankLookup.Scope && d.Bank.Currency == d.Remittance.Currency &&
		d.Bank.AmountMinor == d.Remittance.AmountMinor &&
		d.Bank.RemittanceAuthorityID == d.Remittance.AuthorityID && d.Bank.RemittanceReference == d.Remittance.Reference
}

// ReadNettedDeposit reads independently authenticated publisher and bank facts.
// This method records no cash, earnings, corrections or administrative approval.
func (c *Client) ReadNettedDeposit(ctx context.Context, remittanceLookup, bankLookup Lookup) (NettedDeposit, error) {
	if ctx == nil || !remittanceLookup.Valid() || !bankLookup.Valid() ||
		remittanceLookup.Scope != bankLookup.Scope || remittanceLookup.Scope.CountryCode != "IN" {
		return NettedDeposit{}, ErrInvalid
	}
	remittance, err := c.ReadNettedRemittance(ctx, remittanceLookup)
	if err != nil {
		return NettedDeposit{}, err
	}
	bank, err := c.ReadBankMovement(ctx, bankLookup)
	if err != nil {
		return NettedDeposit{}, err
	}
	result := NettedDeposit{remittance, bank}
	if !result.ValidFor(remittanceLookup, bankLookup) {
		return NettedDeposit{}, ErrUnavailable
	}
	return result, nil
}
