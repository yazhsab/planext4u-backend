package order

import (
	"github.com/yazhsab/planext4u-backend/internal/financial"
)

// ReturnAllocation is the original purchased unit value restored by a completed
// item return. Fees are retained when the original return rules retain them.
type ReturnAllocation struct {
	ReturnID                                            string
	Amount                                              Money
	WalletPoints, WalletMinor, CashMinor, ProviderMinor int64
}

// VerifiedReturnAllocations validates cumulative return quantities and exact
// tender against purchased terms. Callers must independently prove each actual
// provider/points/cash refund receipt; a REFUNDED status alone is not evidence.
func VerifiedReturnAllocations(snapshot CheckoutSnapshot, cases []ReturnCase) ([]ReturnAllocation, error) {
	if !validSnapshot(snapshot) || snapshot.CommercialPolicyVersion != financial.Version || len(cases) < 1 || len(cases) > 1000 {
		return nil, ErrInvalidRequest
	}
	seen := map[string]bool{}
	prior := map[string]int{}
	out := []ReturnAllocation{}
	value := Order{Snapshot: snapshot, Returns: cases}
	for _, c := range cases {
		if !safeID(c.ID) || seen[c.ID] {
			return nil, ErrInvalidRequest
		}
		seen[c.ID] = true
		if c.Status == StatusReturnRejected {
			continue
		}
		if c.Status != StatusRefunded || len(c.Lines) < 1 || len(c.Lines) > 1000 {
			return nil, ErrInvalidRequest
		}
		lines := map[string]bool{}
		for _, line := range c.Lines {
			if !safeID(line.VariantID) || line.Quantity < 1 || lines[line.VariantID] {
				return nil, ErrInvalidRequest
			}
			lines[line.VariantID] = true
		}
		amount, err := refundableWithPrior(snapshot, c.Lines, prior)
		if err != nil || amount != c.RefundAmount {
			return nil, ErrInvalidRequest
		}
		points, err := ReturnWalletPoints(value, c.ID)
		if err != nil {
			return nil, err
		}
		cash, err := ReturnCashTender(value, c.ID)
		if err != nil {
			return nil, err
		}
		if points < 0 || points > 0 && (snapshot.WalletPointValueMinor <= 0 || points > financial.MaxSafeMinor/snapshot.WalletPointValueMinor) {
			return nil, ErrInvalidRequest
		}
		wallet := points * snapshot.WalletPointValueMinor
		if wallet < 0 || cash.AmountMinor < 0 || wallet > amount.AmountMinor || cash.AmountMinor > amount.AmountMinor-wallet {
			return nil, ErrInvalidRequest
		}
		out = append(out, ReturnAllocation{ReturnID: c.ID, Amount: amount, WalletPoints: points, WalletMinor: wallet, CashMinor: cash.AmountMinor, ProviderMinor: amount.AmountMinor - wallet - cash.AmountMinor})
		for _, line := range c.Lines {
			prior[line.VariantID] += line.Quantity
		}
	}
	if len(out) == 0 {
		return nil, ErrInvalidRequest
	}
	return out, nil
}
