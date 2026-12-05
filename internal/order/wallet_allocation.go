package order

import (
	"math"
	"math/big"
	"sort"
)

const WalletAllocationPerUnit = "per-unit-v1"

func lineWalletPointCap(line LineSnapshot, denom int64, taxTreatment string) (int64, error) {
	if denom < 1 || line.Quantity < 1 || line.UnitPrice.AmountMinor < 0 || line.DiscountMinor < 0 || line.TaxMinor < 0 || line.WalletRedemptionBasisPoints < 0 || line.WalletRedemptionBasisPoints > 10000 || line.DiscountMinor > line.LineTotal.AmountMinor {
		return 0, ErrInvalidRequest
	}
	quantity := int64(line.Quantity)
	discount := line.DiscountMinor / quantity
	if line.DiscountMinor%quantity != 0 {
		discount++
	}
	if discount > line.UnitPrice.AmountMinor {
		return 0, ErrInvalidRequest
	}
	minimum := line.UnitPrice.AmountMinor - discount
	if taxTreatment == "EXCLUSIVE" {
		var ok bool
		minimum, ok = checkedAdd(minimum, line.TaxMinor/quantity)
		if !ok {
			return 0, ErrInvalidRequest
		}
	} else if taxTreatment != "INCLUSIVE" {
		return 0, ErrInvalidRequest
	}
	capacity, ok := checkedMultiply(minimum/denom, quantity)
	if !ok {
		return 0, ErrInvalidRequest
	}
	commercial := new(big.Int).Mul(big.NewInt(line.LineTotal.AmountMinor-line.DiscountMinor), big.NewInt(line.WalletRedemptionBasisPoints))
	commercial.Quo(commercial, big.NewInt(10000))
	commercial.Quo(commercial, big.NewInt(denom))
	if !commercial.IsInt64() {
		return 0, ErrInvalidRequest
	}
	return min(capacity, commercial.Int64()), nil
}

// WalletPointCap ensures every independently returnable unit can be restored
// using whole points plus only the cash actually paid. Fees are not redeemable.
func WalletPointCap(lines []LineSnapshot, denom int64, taxTreatment string) (int64, error) {
	var total int64
	for _, line := range lines {
		capacity, err := lineWalletPointCap(line, denom, taxTreatment)
		if err != nil {
			return 0, err
		}
		var ok bool
		total, ok = checkedAdd(total, capacity)
		if !ok {
			return 0, ErrInvalidRequest
		}
	}
	return total, nil
}

func allocateCappedPoints(amount int64, weights, caps []int64) ([]int64, error) {
	if amount < 0 || len(weights) == 0 || len(weights) != len(caps) {
		return nil, ErrInvalidRequest
	}
	var total int64
	for _, capacity := range caps {
		var ok bool
		total, ok = checkedAdd(total, capacity)
		if !ok {
			return nil, ErrInvalidRequest
		}
	}
	if amount > total {
		return nil, ErrInvalidRequest
	}
	initial, err := AllocateShipmentMoney(amount, weights)
	if err != nil {
		return nil, err
	}
	remaining := int64(0)
	for i := range initial {
		if initial[i] > caps[i] {
			remaining += initial[i] - caps[i]
			initial[i] = caps[i]
		}
	}
	// Redistribute capped shares deterministically without a loop per point.
	for i := range initial {
		space := caps[i] - initial[i]
		take := min(space, remaining)
		initial[i] += take
		remaining -= take
	}
	if remaining != 0 {
		return nil, ErrInvalidRequest
	}
	return initial, nil
}

// AllocateWalletPoints binds whole points to immutable purchased line quantities.
// Variant sorting makes the result independent of cart presentation order.
func AllocateWalletPoints(lines []LineSnapshot, points int64, denom int64, taxTreatment string) ([]LineSnapshot, error) {
	if points < 0 || denom < 1 || len(lines) == 0 {
		return nil, ErrInvalidRequest
	}
	indices := make([]int, len(lines))
	for i := range indices {
		indices[i] = i
	}
	sort.SliceStable(indices, func(i, j int) bool { return lines[indices[i]].VariantID < lines[indices[j]].VariantID })
	weights, caps := make([]int64, len(lines)), make([]int64, len(lines))
	seen := map[string]bool{}
	for i, index := range indices {
		line := lines[index]
		if seen[line.VariantID] {
			return nil, ErrInvalidRequest
		}
		seen[line.VariantID] = true
		capacity, err := lineWalletPointCap(line, denom, taxTreatment)
		if err != nil {
			return nil, err
		}
		caps[i] = capacity
		weight, err := refundableLineQuantity(CheckoutSnapshot{ProductTaxTreatment: taxTreatment}, line, line.Quantity)
		if err != nil {
			return nil, err
		}
		weights[i] = weight
	}
	allocated, err := allocateCappedPoints(points, weights, caps)
	if err != nil {
		return nil, err
	}
	result := append([]LineSnapshot(nil), lines...)
	for i, index := range indices {
		result[index].WalletPoints = allocated[i]
	}
	return result, nil
}

// ReturnWalletPoints calculates the exact point entitlement for a sequential
// return from the stored per-unit allocation, never today's redemption policy.
func ReturnWalletPoints(value Order, returnID string) (int64, error) {
	if value.Snapshot.WalletAllocationVersion != WalletAllocationPerUnit {
		return 0, ErrInvalidRequest
	}
	prior := map[string]int{}
	var target ReturnCase
	found := false
	cases := value.Returns
	if len(cases) == 0 && value.Return != nil {
		cases = []ReturnCase{*value.Return}
	}
	for _, c := range cases {
		if c.ID == returnID {
			target = c
			found = true
			break
		}
		if c.Status == StatusReturnRejected {
			continue
		}
		for _, line := range c.Lines {
			prior[line.VariantID] += line.Quantity
		}
	}
	if !found {
		return 0, ErrReturnNotFound
	}
	requested := map[string]int{}
	for _, line := range target.Lines {
		requested[line.VariantID] = line.Quantity
	}
	points := new(big.Int)
	for _, line := range value.Snapshot.Lines {
		qty := requested[line.VariantID]
		if qty == 0 {
			continue
		}
		previous := prior[line.VariantID]
		if previous < 0 || qty < 0 || line.Quantity < 1 || previous > line.Quantity || qty > line.Quantity-previous || line.WalletPoints < 0 {
			return 0, ErrInvalidRequest
		}
		before := new(big.Int).Quo(new(big.Int).Mul(big.NewInt(line.WalletPoints), big.NewInt(int64(previous))), big.NewInt(int64(line.Quantity)))
		after := new(big.Int).Quo(new(big.Int).Mul(big.NewInt(line.WalletPoints), big.NewInt(int64(previous+qty))), big.NewInt(int64(line.Quantity)))
		points.Add(points, new(big.Int).Sub(after, before))
		delete(requested, line.VariantID)
	}
	if len(requested) != 0 || !points.IsInt64() || points.Sign() < 0 || points.Cmp(big.NewInt(math.MaxInt64)) > 0 {
		return 0, ErrInvalidRequest
	}
	return points.Int64(), nil
}
