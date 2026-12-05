package adcashevidence

import (
	"context"
	"sort"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/financial"
)

const (
	splitRemittancePath  = "/v1/advertising-cash/split-remittances/lookup"
	splitCreditPath      = "/v1/advertising-cash/split-credit-confirmations/lookup"
	splitRemittanceFinal = "FINAL_SPLIT_REMITTANCE"
	splitCreditFinal     = "FINAL_SPLIT_CREDIT_CONFIRMATION"
	maxSplitCredits      = 50
)

// SplitTransfer is one publisher-issued transfer belonging to a single final
// remittance. Its reference is not a bank movement or a separate earning.
type SplitTransfer struct {
	Reference   string    `json:"reference"`
	AmountMinor int64     `json:"amount_minor"`
	IssuedAt    time.Time `json:"issued_at"`
}

// SplitRemittanceClaims inventories the complete set of issued transfers.
// Gross earnings equal their actual cash total plus explicit prior corrections.
// Separate fees, withholding and currency conversions are outside this version.
type SplitRemittanceClaims struct {
	Scope            Scope              `json:"scope"`
	AuthorityID      string             `json:"authority_id"`
	Reference        string             `json:"reference"`
	Currency         string             `json:"currency"`
	AmountMinor      int64              `json:"amount_minor"`
	GrossAmountMinor int64              `json:"gross_amount_minor"`
	Transfers        []SplitTransfer    `json:"transfers"`
	Deductions       []NettingDeduction `json:"deductions"`
	FinalizedAt      time.Time          `json:"finalized_at"`
}

type SplitRemittance struct {
	SplitRemittanceClaims
	ObservedAt     time.Time
	EvidenceSHA256 string
}

// SplitCredit correlates one issued transfer to one actual settled credit in
// the independently configured account. A movement cannot fund two transfers.
type SplitCredit struct {
	TransferReference     string    `json:"transfer_reference"`
	BankMovementReference string    `json:"bank_movement_reference"`
	AmountMinor           int64     `json:"amount_minor"`
	SettledAt             time.Time `json:"settled_at"`
}

// SplitCreditConfirmationClaims confirms the complete credit set against the
// exact publisher evidence hash. There is no aggregate bank movement reference.
type SplitCreditConfirmationClaims struct {
	Scope                        Scope         `json:"scope"`
	AuthorityID                  string        `json:"authority_id"`
	Reference                    string        `json:"reference"`
	PublisherAuthorityID         string        `json:"publisher_authority_id"`
	PublisherRemittanceReference string        `json:"publisher_remittance_reference"`
	PublisherEvidenceSHA256      string        `json:"publisher_evidence_sha256"`
	Currency                     string        `json:"currency"`
	AmountMinor                  int64         `json:"amount_minor"`
	Credits                      []SplitCredit `json:"credits"`
	FinalizedAt                  time.Time     `json:"finalized_at"`
}

type SplitCreditConfirmation struct {
	SplitCreditConfirmationClaims
	ObservedAt     time.Time
	EvidenceSHA256 string
}

type SplitCreditReader interface {
	ReadSplitRemittance(context.Context, Lookup) (SplitRemittance, error)
	ReadSplitCreditConfirmation(context.Context, Lookup) (SplitCreditConfirmation, error)
}

var _ SplitCreditReader = (*Client)(nil)

func (r SplitRemittance) ValidFor(l Lookup) bool {
	if r.Scope.CountryCode != "IN" || r.Currency != "INR" ||
		!validReceipt(l, r.Scope, r.AuthorityID, r.Reference, r.Currency, r.AmountMinor, r.FinalizedAt, r.ObservedAt, r.EvidenceSHA256) ||
		r.GrossAmountMinor < r.AmountMinor || r.GrossAmountMinor > financial.MaxSafeMinor ||
		len(r.Transfers) < 2 || len(r.Transfers) > maxSplitCredits || r.Deductions == nil || len(r.Deductions) > maxNettingDeductions {
		return false
	}
	// All references in one publisher namespace remain distinct, including
	// original remittances, transfers and corrections. Original remittances may
	// legitimately have more than one distinct correction in this settlement.
	used := map[string]bool{r.Reference: true}
	for _, d := range r.Deductions {
		if !ValidReference(d.OriginalRemittanceReference) || d.OriginalRemittanceReference == r.Reference {
			return false
		}
		used[d.OriginalRemittanceReference] = true
	}
	remaining := r.AmountMinor
	for _, t := range r.Transfers {
		if !ValidReference(t.Reference) || used[t.Reference] || t.AmountMinor < 1 || t.AmountMinor > remaining ||
			t.IssuedAt.IsZero() || t.IssuedAt.After(r.FinalizedAt) {
			return false
		}
		used[t.Reference] = true
		remaining -= t.AmountMinor
	}
	if remaining != 0 {
		return false
	}
	remaining = r.GrossAmountMinor - r.AmountMinor
	for _, d := range r.Deductions {
		if !ValidReference(d.Reference) || used[d.Reference] || d.AmountMinor < 1 || d.AmountMinor > remaining ||
			d.FinalizedAt.IsZero() || d.FinalizedAt.After(r.FinalizedAt) {
			return false
		}
		used[d.Reference] = true
		remaining -= d.AmountMinor
	}
	return remaining == 0
}

func (r SplitCreditConfirmation) ValidFor(l Lookup) bool {
	if r.Scope.CountryCode != "IN" || r.Currency != "INR" || r.AmountMinor > financial.MaxSafeMinor ||
		!validReceipt(l, r.Scope, r.AuthorityID, r.Reference, r.Currency, r.AmountMinor, r.FinalizedAt, r.ObservedAt, r.EvidenceSHA256) ||
		!ValidReference(r.PublisherAuthorityID) || r.AuthorityID == r.PublisherAuthorityID ||
		!ValidReference(r.PublisherRemittanceReference) || !digestPattern.MatchString(r.PublisherEvidenceSHA256) ||
		len(r.Credits) < 2 || len(r.Credits) > maxSplitCredits {
		return false
	}
	transfers := map[string]bool{r.PublisherRemittanceReference: true}
	movements := map[string]bool{r.Reference: true}
	remaining := r.AmountMinor
	for _, c := range r.Credits {
		if !ValidReference(c.TransferReference) || transfers[c.TransferReference] ||
			!ValidReference(c.BankMovementReference) || movements[c.BankMovementReference] ||
			c.AmountMinor < 1 || c.AmountMinor > remaining || c.SettledAt.IsZero() || c.SettledAt.After(r.FinalizedAt) {
			return false
		}
		transfers[c.TransferReference], movements[c.BankMovementReference] = true, true
		remaining -= c.AmountMinor
	}
	return remaining == 0
}

func canonicalSplitRemittance(v SplitRemittanceClaims) SplitRemittanceClaims {
	v.FinalizedAt = v.FinalizedAt.UTC()
	v.Transfers = append([]SplitTransfer(nil), v.Transfers...)
	if v.Deductions != nil {
		v.Deductions = append([]NettingDeduction{}, v.Deductions...)
	}
	for i := range v.Transfers {
		v.Transfers[i].IssuedAt = v.Transfers[i].IssuedAt.UTC()
	}
	for i := range v.Deductions {
		v.Deductions[i].FinalizedAt = v.Deductions[i].FinalizedAt.UTC()
	}
	sort.Slice(v.Transfers, func(i, j int) bool { return v.Transfers[i].Reference < v.Transfers[j].Reference })
	sort.Slice(v.Deductions, func(i, j int) bool { return v.Deductions[i].Reference < v.Deductions[j].Reference })
	return v
}

func canonicalSplitConfirmation(v SplitCreditConfirmationClaims) SplitCreditConfirmationClaims {
	v.FinalizedAt = v.FinalizedAt.UTC()
	v.Credits = append([]SplitCredit(nil), v.Credits...)
	for i := range v.Credits {
		v.Credits[i].SettledAt = v.Credits[i].SettledAt.UTC()
	}
	sort.Slice(v.Credits, func(i, j int) bool { return v.Credits[i].TransferReference < v.Credits[j].TransferReference })
	return v
}

func (r SplitRemittance) CanonicalClaims() SplitRemittanceClaims {
	return canonicalSplitRemittance(r.SplitRemittanceClaims)
}

func (r SplitCreditConfirmation) CanonicalClaims() SplitCreditConfirmationClaims {
	return canonicalSplitConfirmation(r.SplitCreditConfirmationClaims)
}

func SplitRemittanceFingerprint(v SplitRemittanceClaims) (string, error) {
	return evidenceDigest(splitRemittanceFinal, canonicalSplitRemittance(v))
}

func SplitCreditConfirmationFingerprint(v SplitCreditConfirmationClaims) (string, error) {
	return evidenceDigest(splitCreditFinal, canonicalSplitConfirmation(v))
}

// SplitDeposit contains independent final publisher and account evidence. Each
// credit has its own bank identity; only the publisher remittance earns revenue.
type SplitDeposit struct {
	Publisher SplitRemittance
	Account   SplitCreditConfirmation
}

func (s SplitDeposit) ValidFor(publisher, account Lookup) bool {
	p, a := s.Publisher, s.Account
	if !p.ValidFor(publisher) || !a.ValidFor(account) || publisher.Scope != account.Scope ||
		a.PublisherAuthorityID != p.AuthorityID || a.PublisherRemittanceReference != p.Reference ||
		a.PublisherEvidenceSHA256 != p.EvidenceSHA256 || a.Currency != p.Currency || a.AmountMinor != p.AmountMinor ||
		a.FinalizedAt.Before(p.FinalizedAt) || len(a.Credits) != len(p.Transfers) {
		return false
	}
	transfers := make(map[string]SplitTransfer, len(p.Transfers))
	for _, t := range p.Transfers {
		transfers[t.Reference] = t
	}
	for _, credit := range a.Credits {
		t, found := transfers[credit.TransferReference]
		if !found || credit.AmountMinor != t.AmountMinor || credit.SettledAt.Before(t.IssuedAt) {
			return false
		}
	}
	return true
}

// BankMovements derives each actual credit's existing SETTLED_CREDIT evidence
// fingerprint from the authenticated account bundle. It never creates a single
// synthetic aggregate movement. The caller must also validate the publisher pair.
func (r SplitCreditConfirmation) BankMovements() ([]BankMovement, error) {
	if !r.ValidFor(Lookup{Scope: r.Scope, Reference: r.Reference}) {
		return nil, ErrInvalid
	}
	claims := r.CanonicalClaims()
	result := make([]BankMovement, 0, len(claims.Credits))
	for _, credit := range claims.Credits {
		v := bankMovementClaims{commonClaims: commonClaims{Scope: claims.Scope, AuthorityID: claims.AuthorityID,
			Reference: credit.BankMovementReference, Currency: claims.Currency, AmountMinor: credit.AmountMinor},
			RemittanceAuthorityID: claims.PublisherAuthorityID, RemittanceReference: claims.PublisherRemittanceReference, SettledAt: credit.SettledAt}
		digest, err := evidenceDigest(bankCredit, v)
		if err != nil {
			return nil, err
		}
		result = append(result, BankMovement{Scope: v.Scope, AuthorityID: v.AuthorityID, Reference: v.Reference,
			RemittanceAuthorityID: v.RemittanceAuthorityID, RemittanceReference: v.RemittanceReference,
			Currency: v.Currency, AmountMinor: v.AmountMinor, SettledAt: v.SettledAt, ObservedAt: r.ObservedAt, EvidenceSHA256: digest})
	}
	return result, nil
}

func (c *Client) ReadSplitRemittance(ctx context.Context, lookup Lookup) (SplitRemittance, error) {
	if ctx == nil || !lookup.Valid() || lookup.Scope.CountryCode != "IN" {
		return SplitRemittance{}, ErrInvalid
	}
	if c == nil || c.http == nil {
		return SplitRemittance{}, ErrUnavailable
	}
	var reply wireResponse[SplitRemittanceClaims]
	window, err := lookupAt(ctx, c.http, c.remittance.withPath(splitRemittancePath), lookup, &reply, nettingMaxBody)
	if err != nil {
		return SplitRemittance{}, err
	}
	claims := canonicalSplitRemittance(reply.Receipt)
	digest, err := SplitRemittanceFingerprint(claims)
	result := SplitRemittance{claims, reply.ObservedAt.UTC(), digest}
	if err != nil || reply.Status != splitRemittanceFinal || claims.AuthorityID != c.remittance.id ||
		!window.contains(reply.ObservedAt) || !result.ValidFor(lookup) {
		return SplitRemittance{}, ErrUnavailable
	}
	return result, nil
}

func (c *Client) ReadSplitCreditConfirmation(ctx context.Context, lookup Lookup) (SplitCreditConfirmation, error) {
	if ctx == nil || !lookup.Valid() || lookup.Scope.CountryCode != "IN" {
		return SplitCreditConfirmation{}, ErrInvalid
	}
	if c == nil || c.http == nil {
		return SplitCreditConfirmation{}, ErrUnavailable
	}
	var reply wireResponse[SplitCreditConfirmationClaims]
	window, err := lookupAt(ctx, c.http, c.bankMovement.withPath(splitCreditPath), lookup, &reply, nettingMaxBody)
	if err != nil {
		return SplitCreditConfirmation{}, err
	}
	claims := canonicalSplitConfirmation(reply.Receipt)
	digest, err := SplitCreditConfirmationFingerprint(claims)
	result := SplitCreditConfirmation{claims, reply.ObservedAt.UTC(), digest}
	if err != nil || reply.Status != splitCreditFinal || claims.AuthorityID != c.bankMovement.id || claims.PublisherAuthorityID != c.remittance.id ||
		!window.contains(reply.ObservedAt) || !result.ValidFor(lookup) {
		return SplitCreditConfirmation{}, ErrUnavailable
	}
	return result, nil
}

// ReadSplitDeposit reads two bounded signed receipts, without holding a database
// connection or issuing one network request for every bank credit.
func (c *Client) ReadSplitDeposit(ctx context.Context, publisher, account Lookup) (SplitDeposit, error) {
	if ctx == nil || !publisher.Valid() || !account.Valid() || publisher.Scope != account.Scope || publisher.Scope.CountryCode != "IN" {
		return SplitDeposit{}, ErrInvalid
	}
	p, err := c.ReadSplitRemittance(ctx, publisher)
	if err != nil {
		return SplitDeposit{}, err
	}
	a, err := c.ReadSplitCreditConfirmation(ctx, account)
	if err != nil {
		return SplitDeposit{}, err
	}
	result := SplitDeposit{p, a}
	if !result.ValidFor(publisher, account) {
		return SplitDeposit{}, ErrUnavailable
	}
	return result, nil
}
