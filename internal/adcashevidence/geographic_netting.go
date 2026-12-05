package adcashevidence

import (
	"sort"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/financial"
)

// NettingRecovery binds a correction to the later actual bank credit and its
// exact signed publisher/bank evidence. Epoch microseconds match the persisted
// PostgreSQL facts without timezone or nanosecond parser ambiguity.
type NettingRecovery struct {
	Deposit                     CashSource `json:"deposit"`
	RemittanceEvidenceSHA256    string     `json:"remittance_evidence_sha256"`
	BankEvidenceSHA256          string     `json:"bank_evidence_sha256"`
	OriginalRemittanceReference string     `json:"original_remittance_reference"`
	Reference                   string     `json:"reference"`
	AmountMinor                 int64      `json:"amount_minor"`
	FinalizedAtUS               int64      `json:"finalized_at_us"`
	DepositFinalizedAtUS        int64      `json:"deposit_finalized_at_us"`
	DepositSettledAtUS          int64      `json:"deposit_settled_at_us"`
}

type GeographicNetting struct {
	Incoming []NettingRecovery `json:"incoming"`
	Outgoing []NettingRecovery `json:"outgoing"`
}

func canonicalGeographicNetting(v *GeographicNetting) *GeographicNetting {
	if v == nil {
		return nil
	}
	result := &GeographicNetting{Incoming: append([]NettingRecovery{}, v.Incoming...), Outgoing: append([]NettingRecovery{}, v.Outgoing...)}
	sort.Slice(result.Incoming, func(i, j int) bool { return result.Incoming[i].Reference < result.Incoming[j].Reference })
	sort.Slice(result.Outgoing, func(i, j int) bool { return result.Outgoing[i].Reference < result.Outgoing[j].Reference })
	return result
}

func (a GeographicAllocation) recoveryValid(r NettingRecovery, used map[[2]string]bool) bool {
	publisher, _, account, _ := a.originalIdentifiers()
	if !r.Deposit.valid() || r.Deposit.RemittanceAuthorityID != publisher ||
		r.Deposit.BankAuthorityID != account || !digestPattern.MatchString(r.RemittanceEvidenceSHA256) ||
		!digestPattern.MatchString(r.BankEvidenceSHA256) || !ValidReference(r.OriginalRemittanceReference) ||
		!ValidReference(r.Reference) || r.Reference == r.Deposit.RemittanceReference || r.Reference == r.OriginalRemittanceReference ||
		r.AmountMinor < 1 || r.AmountMinor > financial.MaxSafeMinor || r.FinalizedAtUS < 1 || r.FinalizedAtUS > financial.MaxSafeMinor ||
		r.DepositFinalizedAtUS < r.FinalizedAtUS || r.DepositFinalizedAtUS > financial.MaxSafeMinor ||
		r.DepositSettledAtUS < 1 || r.DepositSettledAtUS > financial.MaxSafeMinor ||
		time.UnixMicro(r.DepositFinalizedAtUS).After(a.FinalizedAt) || time.UnixMicro(r.DepositSettledAtUS).After(a.FinalizedAt) {
		return false
	}
	key := [2]string{r.Deposit.RemittanceAuthorityID, r.Reference}
	if used[key] {
		return false
	}
	used[key] = true
	return true
}

func (a GeographicAllocation) nettingIncoming(balance int64, used map[[2]string]bool) (int64, bool) {
	if a.Netting == nil {
		return balance, true
	}
	if a.Scope.CountryCode != "IN" || a.Currency != "INR" || len(a.Netting.Incoming) > 50 || len(a.Netting.Outgoing) > 10000 ||
		len(a.Netting.Incoming)+len(a.Netting.Outgoing) == 0 {
		return 0, false
	}
	for _, r := range a.Netting.Incoming {
		if !a.recoveryValid(r, used) || a.ZeroCashOriginal != nil || a.SplitCreditOriginal != nil || r.Deposit != a.Original || r.OriginalRemittanceReference == a.Original.RemittanceReference ||
			r.AmountMinor > financial.MaxSafeMinor-balance {
			return 0, false
		}
		balance += r.AmountMinor
	}
	return balance, true
}

func (a GeographicAllocation) nettingOutgoing(balance int64, used map[[2]string]bool) (int64, bool) {
	if a.Netting == nil {
		return balance, true
	}
	_, original, _, accountReference := a.originalIdentifiers()
	for _, r := range a.Netting.Outgoing {
		if !a.recoveryValid(r, used) || r.Deposit.RemittanceReference == original ||
			r.Deposit.BankMovementReference == accountReference || r.OriginalRemittanceReference != original ||
			r.AmountMinor > balance {
			return 0, false
		}
		balance -= r.AmountMinor
	}
	return balance, true
}
