package adcashevidence

import (
	"sort"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/financial"
)

// SplitCreditDebit binds a physical bank debit to one actual credit within the
// original's complete independently confirmed inventory. Both signed hashes
// and effective times remain part of the geographic allocation fingerprint.
type SplitCreditDebit struct {
	Debit                         CashSource `json:"debit"`
	OriginalTransferReference     string     `json:"original_transfer_reference"`
	OriginalBankMovementReference string     `json:"original_bank_movement_reference"`
	PublisherEvidenceSHA256       string     `json:"publisher_evidence_sha256"`
	BankEvidenceSHA256            string     `json:"bank_evidence_sha256"`
	PublisherFinalizedAtUS        int64      `json:"publisher_finalized_at_us"`
	BankSettledAtUS               int64      `json:"bank_settled_at_us"`
}

func (a GeographicAllocation) splitCreditDebits(balance int64, used map[[2]string]bool) (int64, bool) {
	if a.SplitCreditDebits == nil {
		return balance, true
	}
	if a.SplitCreditOriginal == nil || a.Scope.CountryCode != "IN" || a.Currency != "INR" || len(a.SplitCreditDebits) == 0 || len(a.SplitCreditDebits) > 10000 || len(a.Adjustments) != 0 {
		return 0, false
	}
	parent := a.SplitCreditOriginal
	var total int64
	for _, v := range a.SplitCreditDebits {
		if !v.Debit.valid() || v.Debit.RemittanceAuthorityID != parent.PublisherAuthorityID || v.Debit.BankAuthorityID != parent.AccountAuthorityID ||
			!ValidReference(v.OriginalTransferReference) || !ValidReference(v.OriginalBankMovementReference) || v.OriginalTransferReference == parent.PublisherRemittanceReference ||
			v.OriginalTransferReference == v.Debit.RemittanceReference || v.OriginalBankMovementReference == parent.AccountConfirmationReference || v.OriginalBankMovementReference == v.Debit.BankMovementReference ||
			!digestPattern.MatchString(v.PublisherEvidenceSHA256) || !digestPattern.MatchString(v.BankEvidenceSHA256) ||
			v.PublisherFinalizedAtUS < parent.PublisherFinalizedAtUS || v.BankSettledAtUS < 1 ||
			v.PublisherFinalizedAtUS > financial.MaxSafeMinor || v.BankSettledAtUS > financial.MaxSafeMinor ||
			time.UnixMicro(v.PublisherFinalizedAtUS).After(a.FinalizedAt) || time.UnixMicro(v.BankSettledAtUS).After(a.FinalizedAt) ||
			v.Debit.AmountMinor > balance || v.Debit.AmountMinor > parent.CashAmountMinor-total {
			return 0, false
		}
		for _, key := range [][2]string{{v.Debit.RemittanceAuthorityID, v.Debit.RemittanceReference}, {v.Debit.BankAuthorityID, v.Debit.BankMovementReference}} {
			if used[key] {
				return 0, false
			}
			used[key] = true
		}
		balance -= v.Debit.AmountMinor
		total += v.Debit.AmountMinor
	}
	return balance, true
}

func canonicalSplitCreditDebits(v []SplitCreditDebit) []SplitCreditDebit {
	if v == nil {
		return nil
	}
	result := append([]SplitCreditDebit{}, v...)
	sort.Slice(result, func(i, j int) bool { return result[i].Debit.RemittanceReference < result[j].Debit.RemittanceReference })
	return result
}
