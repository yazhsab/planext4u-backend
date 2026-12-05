package adcashevidence

import (
	"context"
	"sort"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/financial"
)

const (
	feeTaxStatementPath        = "/v1/advertising-cash/fee-tax-statements/lookup"
	feeTaxConfirmationPath     = "/v1/advertising-cash/fee-tax-confirmations/lookup"
	feeTaxStatementFinal       = "FINAL_FEE_TAX_STATEMENT"
	feeTaxConfirmationFinal    = "FINAL_FEE_TAX_CONFIRMATION"
	feeTaxMaxBody              = 64 << 10
	feeTaxMaxCharges           = 50
	FeeTaxCashRecognitionBasis = "NET_SETTLED_CASH"
)

// FeeTaxSource binds a complete statement to previously verified settlement
// evidence. AccountingAmountMinor is the original basis before later physical
// or netted corrections. The source's actual cash remains a separate fact.
type FeeTaxSource struct {
	Kind                    string    `json:"kind"`
	PublisherAuthorityID    string    `json:"publisher_authority_id"`
	PublisherReference      string    `json:"publisher_reference"`
	PublisherEvidenceSHA256 string    `json:"publisher_evidence_sha256"`
	AccountAuthorityID      string    `json:"account_authority_id"`
	AccountReference        string    `json:"account_reference"`
	AccountEvidenceSHA256   string    `json:"account_evidence_sha256"`
	CashAmountMinor         int64     `json:"cash_amount_minor"`
	AccountingAmountMinor   int64     `json:"accounting_amount_minor"`
	CreditCount             int64     `json:"credit_count"`
	PublisherFinalizedAt    time.Time `json:"publisher_finalized_at"`
	AccountFinalizedAt      time.Time `json:"account_finalized_at"`
}

func (v FeeTaxSource) valid() bool {
	if !ValidReference(v.PublisherAuthorityID) || !ValidReference(v.AccountAuthorityID) || v.PublisherAuthorityID == v.AccountAuthorityID ||
		!ValidReference(v.PublisherReference) || !ValidReference(v.AccountReference) || !digestPattern.MatchString(v.PublisherEvidenceSHA256) || !digestPattern.MatchString(v.AccountEvidenceSHA256) ||
		v.CashAmountMinor < 0 || v.AccountingAmountMinor < 1 || v.CashAmountMinor > v.AccountingAmountMinor || v.AccountingAmountMinor > financial.MaxSafeMinor ||
		v.PublisherFinalizedAt.IsZero() || v.PublisherFinalizedAt.UnixMicro() < 1 || v.PublisherFinalizedAt.UnixMicro() > financial.MaxSafeMinor || v.AccountFinalizedAt.IsZero() || v.AccountFinalizedAt.UnixMicro() < 1 || v.AccountFinalizedAt.UnixMicro() > financial.MaxSafeMinor {
		return false
	}
	switch v.Kind {
	case "CASH_RECEIPT":
		return v.CreditCount == 1 && v.CashAmountMinor == v.AccountingAmountMinor
	case "NETTED_DEPOSIT":
		return v.CreditCount == 1 && v.CashAmountMinor > 0 && v.CashAmountMinor < v.AccountingAmountMinor
	case "ZERO_CASH_SETTLEMENT":
		return v.CreditCount == 0 && v.CashAmountMinor == 0
	case "SPLIT_CREDIT_SETTLEMENT":
		return v.CreditCount >= 2 && v.CreditCount <= 50 && v.CashAmountMinor >= v.CreditCount
	default:
		return false
	}
}

// A tax line's expense or recoverable-asset treatment is an explicit source
// assertion that must be independently confirmed under an accounting policy.
// No statutory rate or tax credit is inferred from an India country code.
type FeeTaxCharge struct {
	Reference         string    `json:"reference"`
	Kind              string    `json:"kind"`
	Treatment         string    `json:"treatment"`
	DocumentReference string    `json:"document_reference"`
	TaxJurisdiction   string    `json:"tax_jurisdiction,omitempty"`
	AmountMinor       int64     `json:"amount_minor"`
	AssessedAt        time.Time `json:"assessed_at"`
}

type FeeTaxStatementClaims struct {
	Scope            Scope          `json:"scope"`
	AuthorityID      string         `json:"authority_id"`
	Reference        string         `json:"reference"`
	Currency         string         `json:"currency"`
	Original         FeeTaxSource   `json:"original"`
	GrossAmountMinor int64          `json:"gross_amount_minor"`
	Charges          []FeeTaxCharge `json:"charges"`
	FinalizedAt      time.Time      `json:"finalized_at"`
}

// These are arithmetic components, not permission to recognize profit or pay a
// franchise. Recoverable tax is not cash; an expense must not be counted twice.
type FeeTaxTotals struct {
	GrossAmountMinor          int64
	CashAmountMinor           int64
	RecoveredCorrectionsMinor int64
	FeeExpenseMinor           int64
	TaxExpenseMinor           int64
	TaxReceivableMinor        int64
	NetAfterExpenseMinor      int64
}

func (v FeeTaxStatementClaims) Totals() (FeeTaxTotals, error) {
	if !v.Scope.Valid() || v.Scope.CountryCode != "IN" || v.Currency != "INR" || !ValidReference(v.AuthorityID) || !ValidReference(v.Reference) ||
		!v.Original.valid() || v.AuthorityID != v.Original.PublisherAuthorityID || v.FinalizedAt.IsZero() || v.FinalizedAt.UnixMicro() < 1 ||
		v.FinalizedAt.UnixMicro() > financial.MaxSafeMinor || v.Original.PublisherFinalizedAt.After(v.FinalizedAt) ||
		v.GrossAmountMinor < v.Original.AccountingAmountMinor || v.GrossAmountMinor > financial.MaxSafeMinor || v.Charges == nil || len(v.Charges) > feeTaxMaxCharges {
		return FeeTaxTotals{}, ErrInvalid
	}
	result := FeeTaxTotals{GrossAmountMinor: v.GrossAmountMinor, CashAmountMinor: v.Original.CashAmountMinor, RecoveredCorrectionsMinor: v.Original.AccountingAmountMinor - v.Original.CashAmountMinor}
	remaining := v.GrossAmountMinor - v.Original.AccountingAmountMinor
	used := make(map[string]bool, len(v.Charges))
	for _, line := range v.Charges {
		if !ValidReference(line.Reference) || used[line.Reference] || !ValidReference(line.DocumentReference) || line.AmountMinor < 1 || line.AmountMinor > remaining ||
			line.AssessedAt.IsZero() || line.AssessedAt.UnixMicro() < 1 || line.AssessedAt.After(v.FinalizedAt) {
			return FeeTaxTotals{}, ErrInvalid
		}
		used[line.Reference] = true
		switch line.Kind {
		case "FEE":
			if line.Treatment != "EXPENSE" || line.TaxJurisdiction != "" {
				return FeeTaxTotals{}, ErrInvalid
			}
			result.FeeExpenseMinor += line.AmountMinor
		case "TAX":
			if !countryPattern.MatchString(line.TaxJurisdiction) {
				return FeeTaxTotals{}, ErrInvalid
			}
			switch line.Treatment {
			case "EXPENSE":
				result.TaxExpenseMinor += line.AmountMinor
			case "RECOVERABLE_ASSET":
				result.TaxReceivableMinor += line.AmountMinor
			default:
				return FeeTaxTotals{}, ErrInvalid
			}
		default:
			return FeeTaxTotals{}, ErrInvalid
		}
		remaining -= line.AmountMinor
	}
	if remaining != 0 {
		return FeeTaxTotals{}, ErrInvalid
	}
	result.NetAfterExpenseMinor = v.GrossAmountMinor - result.FeeExpenseMinor - result.TaxExpenseMinor
	return result, nil
}

type FeeTaxStatement struct {
	FeeTaxStatementClaims
	ObservedAt     time.Time
	EvidenceSHA256 string
}

func (v FeeTaxStatement) ValidFor(l Lookup) bool {
	if !l.Valid() || v.Scope != l.Scope || v.Reference != l.Reference || v.ObservedAt.IsZero() || v.FinalizedAt.After(v.ObservedAt) ||
		v.Original.AccountFinalizedAt.After(v.ObservedAt) || !digestPattern.MatchString(v.EvidenceSHA256) {
		return false
	}
	if _, err := v.FeeTaxStatementClaims.Totals(); err != nil {
		return false
	}
	h, err := FeeTaxStatementFingerprint(v.FeeTaxStatementClaims)
	return err == nil && h == v.EvidenceSHA256
}

type FeeTaxConfirmationClaims struct {
	Scope                     Scope     `json:"scope"`
	AuthorityID               string    `json:"authority_id"`
	Reference                 string    `json:"reference"`
	PublisherAuthorityID      string    `json:"publisher_authority_id"`
	StatementReference        string    `json:"statement_reference"`
	StatementEvidenceSHA256   string    `json:"statement_evidence_sha256"`
	AccountingPolicyReference string    `json:"accounting_policy_reference"`
	RecognitionBasis          string    `json:"recognition_basis"`
	Currency                  string    `json:"currency"`
	ConfirmedAt               time.Time `json:"confirmed_at"`
}

type FeeTaxConfirmation struct {
	FeeTaxConfirmationClaims
	ObservedAt     time.Time
	EvidenceSHA256 string
}

func (v FeeTaxConfirmation) ValidFor(l Lookup) bool {
	if !l.Valid() || l.Scope.CountryCode != "IN" || v.Scope != l.Scope || v.Reference != l.Reference || v.Currency != "INR" ||
		!ValidReference(v.AuthorityID) || !ValidReference(v.PublisherAuthorityID) || v.AuthorityID == v.PublisherAuthorityID || !ValidReference(v.StatementReference) ||
		!digestPattern.MatchString(v.StatementEvidenceSHA256) || !ValidReference(v.AccountingPolicyReference) || v.RecognitionBasis != FeeTaxCashRecognitionBasis || !digestPattern.MatchString(v.EvidenceSHA256) ||
		v.ConfirmedAt.IsZero() || v.ConfirmedAt.UnixMicro() < 1 || v.ConfirmedAt.UnixMicro() > financial.MaxSafeMinor || v.ObservedAt.IsZero() || v.ConfirmedAt.After(v.ObservedAt) {
		return false
	}
	h, err := FeeTaxConfirmationFingerprint(v.FeeTaxConfirmationClaims)
	return err == nil && h == v.EvidenceSHA256
}

func canonicalFeeTaxStatement(v FeeTaxStatementClaims) FeeTaxStatementClaims {
	v.FinalizedAt = v.FinalizedAt.UTC()
	v.Original.PublisherFinalizedAt = v.Original.PublisherFinalizedAt.UTC()
	v.Original.AccountFinalizedAt = v.Original.AccountFinalizedAt.UTC()
	if v.Charges != nil {
		v.Charges = append([]FeeTaxCharge{}, v.Charges...)
	}
	for i := range v.Charges {
		v.Charges[i].AssessedAt = v.Charges[i].AssessedAt.UTC()
	}
	sort.Slice(v.Charges, func(i, j int) bool { return v.Charges[i].Reference < v.Charges[j].Reference })
	return v
}

func (v FeeTaxStatement) CanonicalClaims() FeeTaxStatementClaims {
	return canonicalFeeTaxStatement(v.FeeTaxStatementClaims)
}
func (v FeeTaxConfirmation) CanonicalClaims() FeeTaxConfirmationClaims {
	v.ConfirmedAt = v.ConfirmedAt.UTC()
	return v.FeeTaxConfirmationClaims
}
func FeeTaxStatementFingerprint(v FeeTaxStatementClaims) (string, error) {
	return evidenceDigest(feeTaxStatementFinal, canonicalFeeTaxStatement(v))
}
func FeeTaxConfirmationFingerprint(v FeeTaxConfirmationClaims) (string, error) {
	v.ConfirmedAt = v.ConfirmedAt.UTC()
	return evidenceDigest(feeTaxConfirmationFinal, v)
}

type FeeTaxReader interface {
	ReadFeeTaxStatement(context.Context, Lookup) (FeeTaxStatement, error)
	ReadFeeTaxConfirmation(context.Context, Lookup) (FeeTaxConfirmation, error)
}

var _ FeeTaxReader = (*Client)(nil)

func (c *Client) ReadFeeTaxStatement(ctx context.Context, l Lookup) (FeeTaxStatement, error) {
	if ctx == nil || !l.Valid() || l.Scope.CountryCode != "IN" {
		return FeeTaxStatement{}, ErrInvalid
	}
	if c == nil || c.http == nil {
		return FeeTaxStatement{}, ErrUnavailable
	}
	var reply wireResponse[FeeTaxStatementClaims]
	window, err := lookupAt(ctx, c.http, c.remittance.withPath(feeTaxStatementPath), l, &reply, feeTaxMaxBody)
	if err != nil {
		return FeeTaxStatement{}, err
	}
	claims := canonicalFeeTaxStatement(reply.Receipt)
	h, err := FeeTaxStatementFingerprint(claims)
	v := FeeTaxStatement{FeeTaxStatementClaims: claims, ObservedAt: reply.ObservedAt.UTC(), EvidenceSHA256: h}
	if err != nil || reply.Status != feeTaxStatementFinal || claims.AuthorityID != c.remittance.id || !window.contains(reply.ObservedAt) || !v.ValidFor(l) {
		return FeeTaxStatement{}, ErrUnavailable
	}
	return v, nil
}

func (c *Client) ReadFeeTaxConfirmation(ctx context.Context, l Lookup) (FeeTaxConfirmation, error) {
	if ctx == nil || !l.Valid() || l.Scope.CountryCode != "IN" {
		return FeeTaxConfirmation{}, ErrInvalid
	}
	if c == nil || c.http == nil {
		return FeeTaxConfirmation{}, ErrUnavailable
	}
	var reply wireResponse[FeeTaxConfirmationClaims]
	window, err := lookupAt(ctx, c.http, c.bankMovement.withPath(feeTaxConfirmationPath), l, &reply, feeTaxMaxBody)
	if err != nil {
		return FeeTaxConfirmation{}, err
	}
	claims := reply.Receipt
	claims.ConfirmedAt = claims.ConfirmedAt.UTC()
	h, err := FeeTaxConfirmationFingerprint(claims)
	v := FeeTaxConfirmation{FeeTaxConfirmationClaims: claims, ObservedAt: reply.ObservedAt.UTC(), EvidenceSHA256: h}
	if err != nil || reply.Status != feeTaxConfirmationFinal || claims.AuthorityID != c.bankMovement.id || !window.contains(reply.ObservedAt) || !v.ValidFor(l) {
		return FeeTaxConfirmation{}, ErrUnavailable
	}
	return v, nil
}

type FeeTaxBreakdown struct {
	Statement    FeeTaxStatement
	Confirmation FeeTaxConfirmation
}

func (v FeeTaxBreakdown) ValidFor(p, a Lookup) bool {
	return p.Scope == a.Scope && v.Statement.ValidFor(p) && v.Confirmation.ValidFor(a) && v.Confirmation.PublisherAuthorityID == v.Statement.AuthorityID &&
		v.Confirmation.AuthorityID == v.Statement.Original.AccountAuthorityID && v.Confirmation.StatementReference == v.Statement.Reference &&
		v.Confirmation.StatementEvidenceSHA256 == v.Statement.EvidenceSHA256 && !v.Confirmation.ConfirmedAt.Before(v.Statement.FinalizedAt) &&
		!v.Confirmation.ConfirmedAt.Before(v.Statement.Original.AccountFinalizedAt)
}

// ReadFeeTaxBreakdown records no money, cost approval, revenue or payout. The
// owner integration must correlate the complete descriptor with the immutable
// original and independently approve current accounting and geographic facts.
func (c *Client) ReadFeeTaxBreakdown(ctx context.Context, p, a Lookup) (FeeTaxBreakdown, error) {
	if ctx == nil || !p.Valid() || !a.Valid() || p.Scope != a.Scope || p.Scope.CountryCode != "IN" {
		return FeeTaxBreakdown{}, ErrInvalid
	}
	statement, err := c.ReadFeeTaxStatement(ctx, p)
	if err != nil {
		return FeeTaxBreakdown{}, err
	}
	confirmation, err := c.ReadFeeTaxConfirmation(ctx, a)
	if err != nil {
		return FeeTaxBreakdown{}, err
	}
	v := FeeTaxBreakdown{statement, confirmation}
	if !v.ValidFor(p, a) {
		return FeeTaxBreakdown{}, ErrUnavailable
	}
	return v, nil
}
