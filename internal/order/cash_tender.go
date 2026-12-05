package order

import (
	"math/big"
	"reflect"
	"sort"

	"github.com/yazhsab/planext4u-backend/internal/financial"
)

const CashTenderPerUnit = "minor-units-v1"

type CashUnitAllocation struct {
	VariantID string  `json:"variant_id"`
	Amounts   []int64 `json:"amounts_minor"`
}
type CashFeeAllocation struct {
	VendorID    string `json:"vendor_id"`
	AmountMinor int64  `json:"amount_minor"`
}
type CashTenderSnapshot struct {
	Amount            Money                `json:"amount"`
	DebitID           string               `json:"debit_id"`
	AllocationVersion string               `json:"allocation_version"`
	Units             []CashUnitAllocation `json:"units"`
	Fees              []CashFeeAllocation  `json:"fees"`
}

// AllocateCashTender allocates currency only against the purchased money still
// due after whole-point redemption. Each returnable unit gets an exact bounded
// allocation; fees stay separate because ordinary goods returns exclude fees.
// Total is the external remainder, so Total + cash equals the pre-cash budget.
func AllocateCashTender(snapshot CheckoutSnapshot, amount Money, debitID string) (*CashTenderSnapshot, error) {
	if snapshot.WalletAllocationVersion != WalletAllocationPerUnit || amount.Currency != snapshot.Total.Currency || amount.AmountMinor < 1 || amount.AmountMinor > financial.MaxSafeMinor || snapshot.Total.AmountMinor < 0 || snapshot.Total.AmountMinor > financial.MaxSafeMinor-amount.AmountMinor || len(snapshot.Lines) == 0 || len(snapshot.Lines) > 1000 {
		return nil, ErrInvalidRequest
	}
	base := snapshot
	base.CashTender = nil
	base.Total.AmountMinor += amount.AmountMinor
	shipments, err := PlanShipments(base, "cash-allocation-preview", StatusPendingPayment, snapshot.Delivery.WindowStart)
	if err != nil {
		return nil, err
	}
	fees := map[string]int64{}
	if len(shipments) > 0 {
		for _, s := range shipments {
			fees[s.VendorID] = s.PlatformFee.AmountMinor + s.PlatformFeeTax.AmountMinor + s.DeliveryFee.AmountMinor
		}
	} else {
		vendor := snapshot.Lines[0].VendorID
		for _, line := range snapshot.Lines {
			if line.VendorID != vendor {
				return nil, ErrInvalidRequest
			}
		}
		var ok bool
		fees[vendor], ok = checkedAdd(snapshot.PlatformFee.AmountMinor, snapshot.PlatformFeeTax.AmountMinor)
		if !ok {
			return nil, ErrInvalidRequest
		}
		fees[vendor], ok = checkedAdd(fees[vendor], snapshot.DeliveryFee.AmountMinor)
		if !ok {
			return nil, ErrInvalidRequest
		}
	}
	lines := append([]LineSnapshot(nil), snapshot.Lines...)
	sort.Slice(lines, func(i, j int) bool { return lines[i].VariantID < lines[j].VariantID })
	tender := &CashTenderSnapshot{Amount: amount, DebitID: debitID, AllocationVersion: CashTenderPerUnit, Units: []CashUnitAllocation{}, Fees: []CashFeeAllocation{}}
	weights := []int64{}
	seen := map[string]bool{}
	units := 0
	var budget int64
	for _, line := range lines {
		if seen[line.VariantID] || line.Quantity < 1 || line.Quantity > 10000-units || line.WalletPoints < 0 || snapshot.WalletPointValueMinor < 1 {
			return nil, ErrInvalidRequest
		}
		seen[line.VariantID] = true
		units += line.Quantity
		allocation := CashUnitAllocation{VariantID: line.VariantID, Amounts: make([]int64, line.Quantity)}
		var priorValue, priorPoints int64
		for i := range line.Quantity {
			value, e := refundableLineQuantity(snapshot, line, i+1)
			if e != nil {
				return nil, e
			}
			// Wallet points are bounded by original line capacity, so these
			// products are safe only after checked multiplication.
			points := new(big.Int).Mul(big.NewInt(line.WalletPoints), big.NewInt(int64(i+1)))
			points.Quo(points, big.NewInt(int64(line.Quantity)))
			if !points.IsInt64() {
				return nil, ErrInvalidRequest
			}
			pointTotal := points.Int64()
			pointMinor, ok := checkedMultiply(pointTotal-priorPoints, snapshot.WalletPointValueMinor)
			if !ok || pointMinor > value-priorValue {
				return nil, ErrInvalidRequest
			}
			weight := value - priorValue - pointMinor
			budget, ok = checkedAdd(budget, weight)
			if !ok {
				return nil, ErrInvalidRequest
			}
			weights = append(weights, weight)
			priorValue = value
			priorPoints = pointTotal
		}
		tender.Units = append(tender.Units, allocation)
	}
	vendors := make([]string, 0, len(fees))
	for vendor := range fees {
		vendors = append(vendors, vendor)
	}
	sort.Strings(vendors)
	for _, vendor := range vendors {
		if fees[vendor] < 0 {
			return nil, ErrInvalidRequest
		}
		var ok bool
		budget, ok = checkedAdd(budget, fees[vendor])
		if !ok {
			return nil, ErrInvalidRequest
		}
		weights = append(weights, fees[vendor])
		tender.Fees = append(tender.Fees, CashFeeAllocation{VendorID: vendor})
	}
	if budget != base.Total.AmountMinor || amount.AmountMinor > budget {
		return nil, ErrInvalidRequest
	}
	allocated, err := AllocateShipmentMoney(amount.AmountMinor, weights)
	if err != nil {
		return nil, ErrInvalidRequest
	}
	index := 0
	for i := range tender.Units {
		for j := range tender.Units[i].Amounts {
			if allocated[index] > weights[index] {
				return nil, ErrInvalidRequest
			}
			tender.Units[i].Amounts[j] = allocated[index]
			index++
		}
	}
	for i := range tender.Fees {
		if allocated[index] > weights[index] {
			return nil, ErrInvalidRequest
		}
		tender.Fees[i].AmountMinor = allocated[index]
		index++
	}
	return tender, nil
}

func validCashTender(snapshot CheckoutSnapshot, requireDebit bool) bool {
	if snapshot.CashTender == nil {
		return true
	}
	t := snapshot.CashTender
	if t.AllocationVersion != CashTenderPerUnit || requireDebit && !safeID(t.DebitID) {
		return false
	}
	expected, err := AllocateCashTender(snapshot, t.Amount, t.DebitID)
	return err == nil && reflect.DeepEqual(expected, t)
}
func CashTenderForVendor(snapshot CheckoutSnapshot, vendor string) (int64, error) {
	if snapshot.CashTender == nil {
		return 0, nil
	}
	variants := map[string]bool{}
	for _, line := range snapshot.Lines {
		if line.VendorID == vendor {
			variants[line.VariantID] = true
		}
	}
	var total int64
	for _, u := range snapshot.CashTender.Units {
		if variants[u.VariantID] {
			for _, amount := range u.Amounts {
				var ok bool
				total, ok = checkedAdd(total, amount)
				if !ok || amount < 0 {
					return 0, ErrInvalidRequest
				}
			}
		}
	}
	for _, fee := range snapshot.CashTender.Fees {
		if fee.VendorID == vendor {
			var ok bool
			total, ok = checkedAdd(total, fee.AmountMinor)
			if !ok || fee.AmountMinor < 0 {
				return 0, ErrInvalidRequest
			}
		}
	}
	return total, nil
}

func ReturnCashTender(value Order, returnID string) (Money, error) {
	amount := Money{Currency: value.Snapshot.Total.Currency}
	if value.Snapshot.CashTender == nil {
		return amount, nil
	}
	if !validCashTender(value.Snapshot, true) {
		return amount, ErrInvalidRequest
	}
	cases := value.Returns
	if len(cases) == 0 && value.Return != nil {
		cases = []ReturnCase{*value.Return}
	}
	prior := map[string]int{}
	var target *ReturnCase
	for i := range cases {
		c := &cases[i]
		if c.ID == returnID {
			target = c
			break
		}
		if c.Status != StatusReturnRejected {
			for _, line := range c.Lines {
				prior[line.VariantID] += line.Quantity
			}
		}
	}
	if target == nil {
		return amount, ErrReturnNotFound
	}
	units := map[string][]int64{}
	for _, u := range value.Snapshot.CashTender.Units {
		units[u.VariantID] = u.Amounts
	}
	seen := map[string]bool{}
	for _, line := range target.Lines {
		allocation, ok := units[line.VariantID]
		previous := prior[line.VariantID]
		if !ok || seen[line.VariantID] || line.Quantity < 1 || previous < 0 || previous > len(allocation) || line.Quantity > len(allocation)-previous {
			return amount, ErrInvalidRequest
		}
		seen[line.VariantID] = true
		for _, minor := range allocation[previous : previous+line.Quantity] {
			var safe bool
			amount.AmountMinor, safe = checkedAdd(amount.AmountMinor, minor)
			if !safe {
				return amount, ErrInvalidRequest
			}
		}
	}
	return amount, nil
}

func cloneCashTender(v *CashTenderSnapshot) *CashTenderSnapshot {
	if v == nil {
		return nil
	}
	copy := *v
	copy.Units = append([]CashUnitAllocation(nil), v.Units...)
	for i := range copy.Units {
		copy.Units[i].Amounts = append([]int64(nil), v.Units[i].Amounts...)
	}
	copy.Fees = append([]CashFeeAllocation(nil), v.Fees...)
	return &copy
}
