// Package financial contains versioned, integer-only PRD calculations.
package financial

import (
	"errors"
	"math"
	"math/bits"
	"regexp"
	"sort"
)

const Version = "prd-finance-v1"
const MaxSafeMinor int64 = 9007199254740991

var ErrInvalid = errors.New("invalid financial calculation")
var currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)

// BasisPoints rounds half up for charges and floors caps and distributions.
func BasisPoints(amount, rate int64, round bool) (int64, error) {
	if amount < 0 || rate < 0 || rate > 10000 {
		return 0, ErrInvalid
	}
	if amount == 0 || rate == 0 {
		return 0, nil
	}
	adjustment := int64(0)
	if round {
		adjustment = 5000
	}
	if amount > (math.MaxInt64-adjustment)/rate {
		return 0, ErrInvalid
	}
	return (amount*rate + adjustment) / 10000, nil
}

func Add(values ...int64) (int64, error) {
	var total int64
	for _, v := range values {
		if v < 0 || total > math.MaxInt64-v {
			return 0, ErrInvalid
		}
		total += v
	}
	return total, nil
}

// Allocate apportions an amount by non-negative weights. The last line retains
// the historical remainder convention. A 128-bit product prevents overflow even
// when both valid minor-unit amounts are individually large.
func Allocate(total int64, weights []int64) ([]int64, error) {
	if total < 0 {
		return nil, ErrInvalid
	}
	sum, err := Add(weights...)
	if err != nil || (total > 0 && sum == 0) {
		return nil, ErrInvalid
	}
	result := make([]int64, len(weights))
	if total == 0 {
		return result, nil
	}
	var allocated int64
	for i, weight := range weights {
		if i == len(weights)-1 {
			result[i] = total - allocated
			break
		}
		hi, lo := bits.Mul64(uint64(total), uint64(weight))
		quotient, _ := bits.Div64(hi, lo, uint64(sum))
		result[i] = int64(quotient)
		allocated += result[i]
	}
	return result, nil
}

type OrderInput struct {
	Currency              string `json:"currency"`
	MRPMinor              int64  `json:"mrp_minor"`
	DiscountMinor         int64  `json:"discount_minor"`
	PlatformFeeMinor      int64  `json:"platform_fee_minor"`
	CommissionBasisPoints int64  `json:"commission_basis_points"`
	ProductTaxBasisPoints int64  `json:"product_tax_basis_points"`
}
type OrderBreakdown struct {
	Version                   string `json:"version"`
	Currency                  string `json:"currency"`
	ItemFinalMinor            int64  `json:"item_final_minor"`
	PlatformFeeMinor          int64  `json:"platform_fee_minor"`
	PlatformFeeGSTMinor       int64  `json:"platform_fee_gst_minor"`
	CommissionMinor           int64  `json:"commission_minor"`
	SupplierPayableMinor      int64  `json:"supplier_payable_minor"`
	ProductTaxDisclosureMinor int64  `json:"product_tax_disclosure_minor"`
	CustomerPayableMinor      int64  `json:"customer_payable_minor"`
}

// CalculateOrder follows PRD 5. Commission is based on catalog MRP before the
// promotional discount, consistent with checkout. Product tax is disclosed and
// not added a second time to the PRD's tax-inclusive item price.
func CalculateOrder(in OrderInput) (OrderBreakdown, error) {
	if in.MRPMinor > MaxSafeMinor || in.PlatformFeeMinor > MaxSafeMinor {
		return OrderBreakdown{}, ErrInvalid
	}
	if !currencyPattern.MatchString(in.Currency) || in.MRPMinor <= 0 || in.DiscountMinor < 0 || in.DiscountMinor > in.MRPMinor {
		return OrderBreakdown{}, ErrInvalid
	}
	final := in.MRPMinor - in.DiscountMinor
	commission, err := BasisPoints(in.MRPMinor, in.CommissionBasisPoints, true)
	if err != nil || commission > final {
		return OrderBreakdown{}, ErrInvalid
	}
	gst, err := BasisPoints(in.PlatformFeeMinor, 1800, true)
	if err != nil {
		return OrderBreakdown{}, err
	}
	tax, err := BasisPoints(final, in.ProductTaxBasisPoints, true)
	if err != nil {
		return OrderBreakdown{}, err
	}
	total, err := Add(final, in.PlatformFeeMinor, gst)
	if err != nil || total > MaxSafeMinor {
		return OrderBreakdown{}, ErrInvalid
	}
	return OrderBreakdown{Version: Version, Currency: in.Currency, ItemFinalMinor: final, PlatformFeeMinor: in.PlatformFeeMinor, PlatformFeeGSTMinor: gst, CommissionMinor: commission, SupplierPayableMinor: final - commission, ProductTaxDisclosureMinor: tax, CustomerPayableMinor: total}, nil
}

type VendorTier struct {
	Name               string `json:"name"`
	MinimumBasisPoints int64  `json:"minimum_basis_points"`
	MaximumBasisPoints int64  `json:"maximum_basis_points"`
	RadiusMeters       int64  `json:"radius_meters"`
	Reach              string `json:"reach"`
}

func VendorTiers() []VendorTier {
	return []VendorTier{
		{"LOCAL_BASIC", 100, 200, 2000, "NEIGHBOURHOOD"}, {"LOCAL_STANDARD", 100, 200, 5000, "COMMUNITY"}, {"LOCAL_PREMIUM", 100, 200, 10000, "CITY"},
		{"PAN_INDIA_BRONZE", 2000, 2000, 0, "DISTRICT"}, {"PAN_INDIA_SILVER", 2000, 3000, 0, "STATE"}, {"PAN_INDIA_GOLD", 3000, 3000, 0, "ZONE"},
		{"PAN_INDIA_PLATINUM", 3000, 4000, 0, "MULTI_STATE"}, {"PAN_INDIA_DIAMOND", 4000, 4000, 0, "NATIONAL"},
	}
}
func RedemptionCap(tier string, rate, itemMinor int64) (int64, error) {
	for _, t := range VendorTiers() {
		if t.Name == tier && rate >= t.MinimumBasisPoints && rate <= t.MaximumBasisPoints {
			return BasisPoints(itemMinor, rate, false)
		}
	}
	return 0, ErrInvalid
}

func ValidRedemptionTerms(tier string, rate int64) bool {
	for _, t := range VendorTiers() {
		if t.Name == tier {
			return rate >= t.MinimumBasisPoints && rate <= t.MaximumBasisPoints
		}
	}
	return false
}

// The PRD supplier formula deducts the agreed commission only. Legacy policies
// retain their separate commission-tax withholding so historical terms are not
// silently repriced when the corrected baseline is published.
func SupplierWithholding(version string, commission, legacyTaxBasisPoints int64) (int64, error) {
	if commission < 0 {
		return 0, ErrInvalid
	}
	if version == Version {
		return 0, nil
	}
	return BasisPoints(commission, legacyTaxBasisPoints, false)
}

type ProfitInput struct {
	RevenueMinor           int64 `json:"revenue_minor"`
	COGSMinor              int64 `json:"cogs_minor"`
	SupplierPayablesMinor  int64 `json:"supplier_payables_minor"`
	OperatingExpensesMinor int64 `json:"operating_expenses_minor"`
	DeliverySubsidiesMinor int64 `json:"delivery_subsidies_minor"`
	TaxesMinor             int64 `json:"taxes_minor"`
}

func NetProfit(in ProfitInput) (int64, error) {
	for _, v := range []int64{in.RevenueMinor, in.COGSMinor, in.SupplierPayablesMinor, in.OperatingExpensesMinor, in.DeliverySubsidiesMinor, in.TaxesMinor} {
		if v > MaxSafeMinor {
			return 0, ErrInvalid
		}
	}
	if in.RevenueMinor < 0 {
		return 0, ErrInvalid
	}
	cost, err := Add(in.COGSMinor, in.SupplierPayablesMinor, in.OperatingExpensesMinor, in.DeliverySubsidiesMinor, in.TaxesMinor)
	if err != nil || cost > MaxSafeMinor {
		return 0, ErrInvalid
	}
	return in.RevenueMinor - cost, nil
}

type Share struct {
	HolderID    string `json:"holder_id"`
	AmountMinor int64  `json:"amount_minor"`
}
type Pool struct {
	Tier             string  `json:"tier"`
	RateBasisPoints  int64   `json:"rate_basis_points"`
	AmountMinor      int64   `json:"amount_minor"`
	UnallocatedMinor int64   `json:"unallocated_minor"`
	Shares           []Share `json:"shares"`
}
type Distribution struct {
	Version               string `json:"version"`
	NetProfitMinor        int64  `json:"net_profit_minor"`
	PlatformRetainedMinor int64  `json:"platform_retained_minor"`
	Pools                 []Pool `json:"pools"`
}

// Distribute preserves losses, never distributes a loss, and retains an empty
// tier's pool as unallocated liability. Paise remainders go to sorted holder IDs;
// no holder differs by more than one paise and every pool reconciles exactly.
func Distribute(net int64, holders map[string][]string) (Distribution, error) {
	if net > MaxSafeMinor || net < -MaxSafeMinor {
		return Distribution{}, ErrInvalid
	}
	result := Distribution{Version: Version, NetProfitMinor: net, Pools: []Pool{}}
	base := net
	if base < 0 {
		base = 0
	}
	result.PlatformRetainedMinor = base
	for tier := range holders {
		if tier != "MICRO" && tier != "MINI" && tier != "MASTER" {
			return Distribution{}, ErrInvalid
		}
	}
	for _, rule := range []struct {
		tier string
		rate int64
	}{{"MICRO", 800}, {"MINI", 900}, {"MASTER", 700}} {
		amount, err := BasisPoints(base, rule.rate, false)
		if err != nil {
			return Distribution{}, err
		}
		pool := Pool{Tier: rule.tier, RateBasisPoints: rule.rate, AmountMinor: amount, Shares: []Share{}}
		ids := append([]string{}, holders[rule.tier]...)
		sort.Strings(ids)
		for i, id := range ids {
			if id == "" || i > 0 && id == ids[i-1] {
				return Distribution{}, ErrInvalid
			}
		}
		if len(ids) == 0 {
			pool.UnallocatedMinor = amount
		} else {
			for i, id := range ids {
				share := amount / int64(len(ids))
				if int64(i) < amount%int64(len(ids)) {
					share++
				}
				pool.Shares = append(pool.Shares, Share{HolderID: id, AmountMinor: share})
			}
		}
		result.PlatformRetainedMinor -= amount
		result.Pools = append(result.Pools, pool)
	}
	return result, nil
}
