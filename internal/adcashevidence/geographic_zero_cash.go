package adcashevidence

import (
	"sort"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/financial"
)

// ZeroCashSource identifies a final non-cash settlement. Its account reference
// is a no-transfer confirmation, never a bank movement reference.
type ZeroCashSource struct {
	Kind                         string `json:"kind"`
	PublisherAuthorityID         string `json:"publisher_authority_id"`
	PublisherSettlementReference string `json:"publisher_settlement_reference"`
	AccountAuthorityID           string `json:"account_authority_id"`
	AccountConfirmationReference string `json:"account_confirmation_reference"`
	PublisherEvidenceSHA256      string `json:"publisher_evidence_sha256"`
	AccountEvidenceSHA256        string `json:"account_evidence_sha256"`
	GrossAmountMinor             int64  `json:"gross_amount_minor"`
	PublisherFinalizedAtUS       int64  `json:"publisher_finalized_at_us"`
	AccountFinalizedAtUS         int64  `json:"account_finalized_at_us"`
}

type ZeroCashRecovery struct {
	Settlement                  ZeroCashSource `json:"settlement"`
	OriginalRemittanceReference string         `json:"original_remittance_reference"`
	Reference                   string         `json:"reference"`
	AmountMinor                 int64          `json:"amount_minor"`
	FinalizedAtUS               int64          `json:"finalized_at_us"`
}

type GeographicZeroCashRecoveries struct {
	Incoming []ZeroCashRecovery `json:"incoming"`
	Outgoing []ZeroCashRecovery `json:"outgoing"`
}

func (s ZeroCashSource) valid(finalized time.Time) bool {
	return s.Kind == "ZERO_CASH_SETTLEMENT" && ValidReference(s.PublisherAuthorityID) && ValidReference(s.PublisherSettlementReference) &&
		ValidReference(s.AccountAuthorityID) && ValidReference(s.AccountConfirmationReference) && s.PublisherAuthorityID != s.AccountAuthorityID &&
		digestPattern.MatchString(s.PublisherEvidenceSHA256) && digestPattern.MatchString(s.AccountEvidenceSHA256) &&
		s.GrossAmountMinor > 0 && s.GrossAmountMinor <= financial.MaxSafeMinor && s.PublisherFinalizedAtUS > 0 && s.AccountFinalizedAtUS >= s.PublisherFinalizedAtUS &&
		s.AccountFinalizedAtUS <= financial.MaxSafeMinor && !time.UnixMicro(s.AccountFinalizedAtUS).After(finalized)
}

func (a GeographicAllocation) originalIdentifiers() (publisher, reference, account, accountReference string) {
	if a.SplitCreditOriginal != nil {
		s := a.SplitCreditOriginal
		return s.PublisherAuthorityID, s.PublisherRemittanceReference, s.AccountAuthorityID, s.AccountConfirmationReference
	}
	if a.ZeroCashOriginal != nil {
		s := a.ZeroCashOriginal
		return s.PublisherAuthorityID, s.PublisherSettlementReference, s.AccountAuthorityID, s.AccountConfirmationReference
	}
	return a.Original.RemittanceAuthorityID, a.Original.RemittanceReference, a.Original.BankAuthorityID, a.Original.BankMovementReference
}
func (a GeographicAllocation) originalValid() bool {
	if a.SplitCreditOriginal != nil {
		return a.ZeroCashOriginal == nil && a.Scope.CountryCode == "IN" && a.Currency == "INR" && a.Original == (CashSource{}) && a.SplitCreditOriginal.valid(a.FinalizedAt)
	}
	if a.ZeroCashOriginal != nil {
		return a.Scope.CountryCode == "IN" && a.Currency == "INR" && a.Original == (CashSource{}) && a.ZeroCashOriginal.valid(a.FinalizedAt)
	}
	return a.Original.valid()
}

func (a GeographicAllocation) zeroRecoveryValid(r ZeroCashRecovery, used map[[2]string]bool) bool {
	publisher, original, account, _ := a.originalIdentifiers()
	if !r.Settlement.valid(a.FinalizedAt) || r.Settlement.PublisherAuthorityID != publisher || r.Settlement.AccountAuthorityID != account ||
		!ValidReference(r.OriginalRemittanceReference) || !ValidReference(r.Reference) || r.Reference == r.OriginalRemittanceReference || r.Reference == r.Settlement.PublisherSettlementReference ||
		r.AmountMinor < 1 || r.AmountMinor > financial.MaxSafeMinor || r.FinalizedAtUS < 1 || r.FinalizedAtUS > r.Settlement.PublisherFinalizedAtUS || r.Reference == original {
		return false
	}
	key := [2]string{publisher, r.Reference}
	if used[key] {
		return false
	}
	used[key] = true
	return true
}

func (a GeographicAllocation) zeroCashIncoming(balance int64, used map[[2]string]bool) (int64, bool) {
	if a.ZeroCashRecoveries == nil {
		return balance, a.ZeroCashOriginal == nil
	}
	v := a.ZeroCashRecoveries
	if a.Scope.CountryCode != "IN" || a.Currency != "INR" || len(v.Incoming) > 50 || len(v.Outgoing) > 10000 || len(v.Incoming)+len(v.Outgoing) == 0 {
		return 0, false
	}
	if a.ZeroCashOriginal == nil && len(v.Incoming) != 0 {
		return 0, false
	}
	var incoming int64
	for _, r := range v.Incoming {
		if !a.zeroRecoveryValid(r, used) || a.ZeroCashOriginal == nil || r.Settlement != *a.ZeroCashOriginal ||
			r.OriginalRemittanceReference == a.ZeroCashOriginal.PublisherSettlementReference || r.AmountMinor > financial.MaxSafeMinor-balance {
			return 0, false
		}
		balance += r.AmountMinor
		incoming += r.AmountMinor
	}
	if a.ZeroCashOriginal != nil && incoming != a.ZeroCashOriginal.GrossAmountMinor {
		return 0, false
	}
	return balance, true
}

func (a GeographicAllocation) zeroCashOutgoing(balance int64, used map[[2]string]bool) (int64, bool) {
	if a.ZeroCashRecoveries == nil {
		return balance, true
	}
	_, original, _, accountReference := a.originalIdentifiers()
	for _, r := range a.ZeroCashRecoveries.Outgoing {
		if !a.zeroRecoveryValid(r, used) || r.OriginalRemittanceReference != original || r.Settlement.PublisherSettlementReference == original ||
			r.Settlement.AccountConfirmationReference == accountReference || r.AmountMinor > balance {
			return 0, false
		}
		balance -= r.AmountMinor
	}
	return balance, true
}

func canonicalZeroCashRecoveries(v *GeographicZeroCashRecoveries) *GeographicZeroCashRecoveries {
	if v == nil {
		return nil
	}
	result := &GeographicZeroCashRecoveries{Incoming: append([]ZeroCashRecovery{}, v.Incoming...), Outgoing: append([]ZeroCashRecovery{}, v.Outgoing...)}
	sort.Slice(result.Incoming, func(i, j int) bool { return result.Incoming[i].Reference < result.Incoming[j].Reference })
	sort.Slice(result.Outgoing, func(i, j int) bool { return result.Outgoing[i].Reference < result.Outgoing[j].Reference })
	return result
}
