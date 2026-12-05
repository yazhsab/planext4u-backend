package adcashevidence

import (
	"regexp"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/financial"
)

var feeTaxChangeID = regexp.MustCompile(`^change-[a-f0-9]{64}$`)

// GeographicFeeTax binds the current owner-approved disclosure and policy to a
// geographic allocation. Costs withheld from NET_SETTLED_CASH are not deducted
// again. A tax receivable remains distinct from actual settled franchise cash.
type GeographicFeeTax struct {
	ChangeID                   string    `json:"change_id"`
	Revision                   int64     `json:"revision"`
	StatementAuthorityID       string    `json:"statement_authority_id"`
	StatementReference         string    `json:"statement_reference"`
	StatementEvidenceSHA256    string    `json:"statement_evidence_sha256"`
	ConfirmationAuthorityID    string    `json:"confirmation_authority_id"`
	ConfirmationReference      string    `json:"confirmation_reference"`
	ConfirmationEvidenceSHA256 string    `json:"confirmation_evidence_sha256"`
	AccountingPolicyReference  string    `json:"accounting_policy_reference"`
	RecognitionBasis           string    `json:"recognition_basis"`
	GrossAmountMinor           int64     `json:"gross_amount_minor"`
	CashAmountMinor            int64     `json:"cash_amount_minor"`
	AccountingAmountMinor      int64     `json:"accounting_amount_minor"`
	FeeExpenseMinor            int64     `json:"fee_expense_minor"`
	TaxExpenseMinor            int64     `json:"tax_expense_minor"`
	TaxReceivableMinor         int64     `json:"tax_receivable_minor"`
	StatementFinalizedAt       time.Time `json:"statement_finalized_at"`
	ConfirmedAt                time.Time `json:"confirmed_at"`
}

func (a GeographicAllocation) feeTaxValid(originalAccounting int64) bool {
	w := a.FeeTax
	if w == nil {
		return true
	}
	publisher, _, account, _ := a.originalIdentifiers()
	cash := a.Original.AmountMinor
	if a.SplitCreditOriginal != nil {
		cash = a.SplitCreditOriginal.CashAmountMinor
	}
	if a.Scope.CountryCode != "IN" || a.Currency != "INR" || !feeTaxChangeID.MatchString(w.ChangeID) || w.Revision < 1 || w.Revision > 10000 ||
		w.StatementAuthorityID != publisher || w.ConfirmationAuthorityID != account || !ValidReference(w.StatementReference) || !ValidReference(w.ConfirmationReference) ||
		!digestPattern.MatchString(w.StatementEvidenceSHA256) || !digestPattern.MatchString(w.ConfirmationEvidenceSHA256) || !ValidReference(w.AccountingPolicyReference) || w.RecognitionBasis != FeeTaxCashRecognitionBasis ||
		w.CashAmountMinor != cash || w.AccountingAmountMinor != originalAccounting || originalAccounting < 1 ||
		w.GrossAmountMinor < originalAccounting || w.GrossAmountMinor > financial.MaxSafeMinor ||
		w.StatementFinalizedAt.IsZero() || w.StatementFinalizedAt.UnixMicro() < 1 || w.StatementFinalizedAt.UnixMicro() > financial.MaxSafeMinor ||
		w.ConfirmedAt.IsZero() || w.ConfirmedAt.UnixMicro() < 1 || w.ConfirmedAt.UnixMicro() > financial.MaxSafeMinor ||
		w.StatementFinalizedAt.After(w.ConfirmedAt) || w.ConfirmedAt.After(a.FinalizedAt) {
		return false
	}
	remaining := w.GrossAmountMinor - originalAccounting
	for _, amount := range []int64{w.FeeExpenseMinor, w.TaxExpenseMinor, w.TaxReceivableMinor} {
		if amount < 0 || amount > remaining {
			return false
		}
		remaining -= amount
	}
	return remaining == 0
}

func canonicalGeographicFeeTax(w *GeographicFeeTax) *GeographicFeeTax {
	if w == nil {
		return nil
	}
	copy := *w
	copy.StatementFinalizedAt, copy.ConfirmedAt = copy.StatementFinalizedAt.UTC(), copy.ConfirmedAt.UTC()
	return &copy
}
