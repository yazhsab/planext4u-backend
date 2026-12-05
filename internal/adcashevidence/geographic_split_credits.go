package adcashevidence

import (
	"sort"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/financial"
)

// SplitCreditSource binds the complete independently confirmed credit set.
// AccountEvidenceSHA256 authenticates every credit and its transfer mapping;
// AccountConfirmationReference is a bundle reference, never a bank movement.
// Compact witnesses avoid repeating up to 50 credits for every later recovery.
type SplitCreditSource struct {
	Kind                         string `json:"kind"`
	PublisherAuthorityID         string `json:"publisher_authority_id"`
	PublisherRemittanceReference string `json:"publisher_remittance_reference"`
	AccountAuthorityID           string `json:"account_authority_id"`
	AccountConfirmationReference string `json:"account_confirmation_reference"`
	PublisherEvidenceSHA256      string `json:"publisher_evidence_sha256"`
	AccountEvidenceSHA256        string `json:"account_evidence_sha256"`
	CashAmountMinor              int64  `json:"cash_amount_minor"`
	GrossAmountMinor             int64  `json:"gross_amount_minor"`
	CreditCount                  int64  `json:"credit_count"`
	PublisherFinalizedAtUS       int64  `json:"publisher_finalized_at_us"`
	AccountFinalizedAtUS         int64  `json:"account_finalized_at_us"`
}

type SplitCreditRecovery struct {
	Settlement                  SplitCreditSource `json:"settlement"`
	OriginalRemittanceReference string            `json:"original_remittance_reference"`
	Reference                   string            `json:"reference"`
	AmountMinor                 int64             `json:"amount_minor"`
	FinalizedAtUS               int64             `json:"finalized_at_us"`
}

type GeographicSplitCreditRecoveries struct {
	Incoming []SplitCreditRecovery `json:"incoming"`
	Outgoing []SplitCreditRecovery `json:"outgoing"`
}

func (s SplitCreditSource) valid(finalized time.Time) bool {
	return s.Kind == "SPLIT_CREDIT_SETTLEMENT" && ValidReference(s.PublisherAuthorityID) && ValidReference(s.PublisherRemittanceReference) &&
		ValidReference(s.AccountAuthorityID) && ValidReference(s.AccountConfirmationReference) && s.PublisherAuthorityID != s.AccountAuthorityID &&
		digestPattern.MatchString(s.PublisherEvidenceSHA256) && digestPattern.MatchString(s.AccountEvidenceSHA256) &&
		s.CashAmountMinor > 0 && s.GrossAmountMinor >= s.CashAmountMinor && s.GrossAmountMinor <= financial.MaxSafeMinor &&
		s.CreditCount >= 2 && s.CreditCount <= maxSplitCredits && s.CreditCount <= s.CashAmountMinor && s.PublisherFinalizedAtUS > 0 && s.AccountFinalizedAtUS >= s.PublisherFinalizedAtUS &&
		s.AccountFinalizedAtUS <= financial.MaxSafeMinor && !time.UnixMicro(s.AccountFinalizedAtUS).After(finalized)
}

func (a GeographicAllocation) splitRecoveryValid(r SplitCreditRecovery, used map[[2]string]bool) bool {
	publisher, original, account, _ := a.originalIdentifiers()
	if !r.Settlement.valid(a.FinalizedAt) || r.Settlement.PublisherAuthorityID != publisher || r.Settlement.AccountAuthorityID != account ||
		!ValidReference(r.OriginalRemittanceReference) || !ValidReference(r.Reference) || r.Reference == original ||
		r.Reference == r.OriginalRemittanceReference || r.Reference == r.Settlement.PublisherRemittanceReference ||
		r.AmountMinor < 1 || r.AmountMinor > financial.MaxSafeMinor || r.FinalizedAtUS < 1 || r.FinalizedAtUS > r.Settlement.PublisherFinalizedAtUS {
		return false
	}
	key := [2]string{publisher, r.Reference}
	if used[key] {
		return false
	}
	used[key] = true
	return true
}

func (a GeographicAllocation) splitCreditIncoming(balance int64, used map[[2]string]bool) (int64, bool) {
	if a.SplitCreditRecoveries == nil {
		return balance, a.SplitCreditOriginal == nil || a.SplitCreditOriginal.GrossAmountMinor == a.SplitCreditOriginal.CashAmountMinor
	}
	v := a.SplitCreditRecoveries
	if a.Scope.CountryCode != "IN" || a.Currency != "INR" || len(v.Incoming) > 50 || len(v.Outgoing) > 10000 || len(v.Incoming)+len(v.Outgoing) == 0 ||
		a.SplitCreditOriginal == nil && len(v.Incoming) != 0 {
		return 0, false
	}
	var incoming int64
	for _, r := range v.Incoming {
		if !a.splitRecoveryValid(r, used) || a.SplitCreditOriginal == nil || r.Settlement != *a.SplitCreditOriginal ||
			r.OriginalRemittanceReference == a.SplitCreditOriginal.PublisherRemittanceReference || r.AmountMinor > financial.MaxSafeMinor-balance {
			return 0, false
		}
		balance += r.AmountMinor
		incoming += r.AmountMinor
	}
	if a.SplitCreditOriginal != nil && incoming != a.SplitCreditOriginal.GrossAmountMinor-a.SplitCreditOriginal.CashAmountMinor {
		return 0, false
	}
	return balance, true
}

func (a GeographicAllocation) splitCreditOutgoing(balance int64, used map[[2]string]bool) (int64, bool) {
	if a.SplitCreditRecoveries == nil {
		return balance, true
	}
	_, original, _, accountReference := a.originalIdentifiers()
	for _, r := range a.SplitCreditRecoveries.Outgoing {
		if !a.splitRecoveryValid(r, used) || r.OriginalRemittanceReference != original || r.Settlement.PublisherRemittanceReference == original ||
			r.Settlement.AccountConfirmationReference == accountReference || r.AmountMinor > balance {
			return 0, false
		}
		balance -= r.AmountMinor
	}
	return balance, true
}

func canonicalSplitCreditRecoveries(v *GeographicSplitCreditRecoveries) *GeographicSplitCreditRecoveries {
	if v == nil {
		return nil
	}
	result := &GeographicSplitCreditRecoveries{Incoming: append([]SplitCreditRecovery{}, v.Incoming...), Outgoing: append([]SplitCreditRecovery{}, v.Outgoing...)}
	sort.Slice(result.Incoming, func(i, j int) bool { return result.Incoming[i].Reference < result.Incoming[j].Reference })
	sort.Slice(result.Outgoing, func(i, j int) bool { return result.Outgoing[i].Reference < result.Outgoing[j].Reference })
	return result
}

func (a GeographicAllocation) boundedRecoveries() bool {
	incoming, outgoing := 0, 0
	if a.Netting != nil {
		incoming, outgoing = len(a.Netting.Incoming), len(a.Netting.Outgoing)
	}
	if a.ZeroCashRecoveries != nil {
		incoming += len(a.ZeroCashRecoveries.Incoming)
		outgoing += len(a.ZeroCashRecoveries.Outgoing)
	}
	if a.SplitCreditRecoveries != nil {
		incoming += len(a.SplitCreditRecoveries.Incoming)
		outgoing += len(a.SplitCreditRecoveries.Outgoing)
	}
	return incoming <= 50 && outgoing+len(a.SplitCreditDebits) <= 10000
}
