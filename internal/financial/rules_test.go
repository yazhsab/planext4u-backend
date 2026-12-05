package financial

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"testing"
)

func TestTCFIN001CorrectedPRDVector(t *testing.T) {
	v, err := CalculateOrder(OrderInput{Currency: "INR", MRPMinor: 12900, DiscountMinor: 700, PlatformFeeMinor: 5000, CommissionBasisPoints: 1200, ProductTaxBasisPoints: 1800})
	// The PRD formula gives 12200 − 1548 = 10652 minor units.
	want := OrderBreakdown{
		Version: Version, Currency: "INR", ItemFinalMinor: 12200, PlatformFeeMinor: 5000,
		PlatformFeeGSTMinor: 900, CommissionMinor: 1548, SupplierPayableMinor: 10652,
		ProductTaxDisclosureMinor: 2196, CustomerPayableMinor: 18100,
	}
	if err != nil || v != want {
		t.Fatalf("PRD finance vector: %+v %v, want %+v", v, err, want)
	}
}

func TestPlatformFeeGSTHalfUpAndProductTaxDisclosure(t *testing.T) {
	for _, tc := range []struct{ fee, feeGST, payable int64 }{
		{0, 0, 900}, {2, 0, 902}, {3, 1, 904}, {25, 5, 930},
	} {
		v, err := CalculateOrder(OrderInput{
			Currency: "INR", MRPMinor: 1000, DiscountMinor: 100, PlatformFeeMinor: tc.fee,
			CommissionBasisPoints: 1000, ProductTaxBasisPoints: 1800,
		})
		if err != nil || v.PlatformFeeGSTMinor != tc.feeGST || v.CustomerPayableMinor != tc.payable || v.ProductTaxDisclosureMinor != 162 {
			t.Fatalf("fee %d produced %+v, %v", tc.fee, v, err)
		}
	}
}

func TestTCFRN001EqualOwnersAndNationalPool(t *testing.T) {
	for _, n := range []int{4, 400} {
		ids := []string{}
		for i := 0; i < n; i++ {
			ids = append(ids, fmt.Sprintf("holder-%04d", i))
		}
		d, err := Distribute(10000000, map[string][]string{"MASTER": ids})
		if err != nil || d.NetProfitMinor != 10000000 || d.PlatformRetainedMinor != 7600000 || len(d.Pools) != 3 {
			t.Fatalf("franchise vector: %+v %v", d, err)
		}
		for i, want := range []Pool{
			{Tier: "MICRO", RateBasisPoints: 800, AmountMinor: 800000, UnallocatedMinor: 800000},
			{Tier: "MINI", RateBasisPoints: 900, AmountMinor: 900000, UnallocatedMinor: 900000},
			{Tier: "MASTER", RateBasisPoints: 700, AmountMinor: 700000},
		} {
			got := d.Pools[i]
			if got.Tier != want.Tier || got.RateBasisPoints != want.RateBasisPoints || got.AmountMinor != want.AmountMinor || got.UnallocatedMinor != want.UnallocatedMinor {
				t.Fatalf("franchise pool: %+v, want %+v", got, want)
			}
		}
		shares := d.Pools[2].Shares
		if len(shares) != n {
			t.Fatalf("master shares: got %d, want %d", len(shares), n)
		}
		for i, share := range shares {
			if share.HolderID != ids[i] || share.AmountMinor != 700000/int64(n) {
				t.Fatalf("master share %d of %d: %+v", i, n, share)
			}
		}
	}
}

func TestNetProfitDeductsEveryCostAndDistributesRemaindersDeterministically(t *testing.T) {
	// Synthetic costs exercise each PRD deduction independently of its allocation example.
	net, err := NetProfit(ProfitInput{
		RevenueMinor: 25000, COGSMinor: 3000, SupplierPayablesMinor: 5000,
		OperatingExpensesMinor: 2000, DeliverySubsidiesMinor: 1100, TaxesMinor: 900,
	})
	if err != nil || net != 13000 {
		t.Fatalf("profit after all costs: %d, %v", net, err)
	}
	ids := []string{"c", "b", "a"}
	d, err := Distribute(101, map[string][]string{"MICRO": ids})
	if err != nil || len(d.Pools) != 3 {
		t.Fatalf("remainder distribution: %+v, %v", d, err)
	}
	want := []Share{{HolderID: "a", AmountMinor: 3}, {HolderID: "b", AmountMinor: 3}, {HolderID: "c", AmountMinor: 2}}
	if !slices.Equal(d.Pools[0].Shares, want) || d.Pools[1].UnallocatedMinor != 9 || d.Pools[2].UnallocatedMinor != 7 || d.PlatformRetainedMinor != 77 {
		t.Fatalf("minor units did not reconcile: %+v", d)
	}
	if !slices.Equal(ids, []string{"c", "b", "a"}) {
		t.Fatal("allocation mutated caller-owned holder order")
	}
}

func TestTCPTS001ExplicitOneAndTwoPercentCaps(t *testing.T) {
	for _, rate := range []int64{100, 200} {
		v, err := RedemptionCap("LOCAL_BASIC", rate, 100000)
		if err != nil || v != 10*rate {
			t.Fatalf("cap %d: %d %v", rate, v, err)
		}
	}
	if _, err := RedemptionCap("LOCAL_BASIC", 3000, 100000); err == nil {
		t.Fatal("accepted a pan India cap for a local vendor")
	}
	if v, err := RedemptionCap("PAN_INDIA_DIAMOND", 4000, 100000); err != nil || v != 40000 {
		t.Fatalf("Diamond 40%% cap: %d, %v", v, err)
	}
}

func TestVersionedSupplierWithholdingAndPublishedTierTerms(t *testing.T) {
	if tax, err := SupplierWithholding(Version, 1548, 1800); err != nil || tax != 0 {
		t.Fatal("PRD commission was taxed twice", tax, err)
	}
	if tax, err := SupplierWithholding("legacy-v1", 1548, 1800); err != nil || tax != 278 {
		t.Fatal("legacy withholding changed", tax, err)
	}
	if _, err := SupplierWithholding(Version, -1, 1800); err == nil {
		t.Fatal("negative commission accepted")
	}
	if _, err := SupplierWithholding("legacy-v1", 1, 10001); err == nil {
		t.Fatal("invalid legacy tax accepted")
	}
	for _, v := range []struct {
		tier  string
		rate  int64
		valid bool
	}{{"LOCAL_BASIC", 100, true}, {"LOCAL_BASIC", 200, true}, {"LOCAL_BASIC", 300, false}, {"PAN_INDIA_BRONZE", 2000, true}, {"PAN_INDIA_BRONZE", 3000, false}, {"PAN_INDIA_PLATINUM", 4000, true}, {"UNKNOWN", 100, false}} {
		if ValidRedemptionTerms(v.tier, v.rate) != v.valid {
			t.Fatalf("tier terms %+v", v)
		}
	}
}
func TestProfitConservationRemaindersAndLosses(t *testing.T) {
	for net := int64(-100); net < 10000; net++ {
		d, err := Distribute(net, map[string][]string{"MICRO": {"c", "a", "b"}, "MASTER": {"z"}})
		if err != nil {
			t.Fatal(err)
		}
		total := d.PlatformRetainedMinor
		for _, p := range d.Pools {
			sum := p.UnallocatedMinor
			for _, s := range p.Shares {
				sum += s.AmountMinor
			}
			if sum != p.AmountMinor {
				t.Fatal("pool leaked money")
			}
			total += sum
		}
		want := net
		if want < 0 {
			want = 0
		}
		if total != want || d.NetProfitMinor != net {
			t.Fatalf("conservation %d: %d", net, total)
		}
	}
	net, err := NetProfit(ProfitInput{RevenueMinor: 100, COGSMinor: 90, SupplierPayablesMinor: 20})
	if err != nil || net != -10 {
		t.Fatal(net, err)
	}
}
func TestRejectInvalidAndOverflowingFinancialInputs(t *testing.T) {
	for _, in := range []OrderInput{{Currency: "INR", MRPMinor: MaxSafeMinor + 1}, {Currency: "INR", MRPMinor: 1, PlatformFeeMinor: MaxSafeMinor + 1}, {Currency: "INR", MRPMinor: MaxSafeMinor, PlatformFeeMinor: 1}} {
		if _, err := CalculateOrder(in); err == nil {
			t.Fatal("unsafe JSON integer accepted")
		}
	}
	for _, in := range []ProfitInput{{RevenueMinor: MaxSafeMinor + 1}, {COGSMinor: MaxSafeMinor, TaxesMinor: 1}} {
		if _, err := NetProfit(in); err == nil {
			t.Fatal("unsafe profit integer accepted")
		}
	}
	for _, net := range []int64{MaxSafeMinor + 1, -MaxSafeMinor - 1} {
		if _, err := Distribute(net, nil); err == nil {
			t.Fatal("unsafe distribution integer accepted")
		}
	}
	for _, v := range []OrderInput{{Currency: "INR", MRPMinor: -1}, {Currency: "bad", MRPMinor: 100}, {Currency: "INR", MRPMinor: 100, DiscountMinor: 101}, {Currency: "INR", MRPMinor: 100, PlatformFeeMinor: -1}, {Currency: "INR", MRPMinor: 100, CommissionBasisPoints: 10001}, {Currency: "INR", MRPMinor: 100, DiscountMinor: 99, CommissionBasisPoints: 1000}, {Currency: "INR", MRPMinor: math.MaxInt64, CommissionBasisPoints: 10000}} {
		if _, err := CalculateOrder(v); err == nil {
			t.Fatalf("accepted %+v", v)
		}
	}
	for _, rate := range []int64{-1, 10001} {
		in := OrderInput{Currency: "INR", MRPMinor: 100, ProductTaxBasisPoints: rate}
		if _, err := CalculateOrder(in); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid product tax rate %d: %v", rate, err)
		}
	}
	if _, err := BasisPoints(math.MaxInt64, 10000, true); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unsafe basis-point intermediate: %v", err)
	}
	if _, err := Add(math.MaxInt64, 1); err == nil {
		t.Fatal("overflow")
	}
	if _, err := Add(-1); err == nil {
		t.Fatal("negative")
	}
	if _, err := NetProfit(ProfitInput{RevenueMinor: -1}); err == nil {
		t.Fatal("negative revenue")
	}
	if _, err := NetProfit(ProfitInput{TaxesMinor: -1}); err == nil {
		t.Fatal("negative cost")
	}
	for _, ids := range []map[string][]string{{"INVALID": {}}, {"MICRO": {"a", "a"}}, {"MICRO": {""}}} {
		if _, err := Distribute(100, ids); err == nil {
			t.Fatal("invalid holders")
		}
	}
	if _, err := RedemptionCap("UNKNOWN", 100, 100); err == nil {
		t.Fatal("unknown tier")
	}
	if v, err := BasisPoints(1, 5000, true); err != nil || v != 1 {
		t.Fatal("half up")
	}
	if v, err := BasisPoints(0, 0, false); err != nil || v != 0 {
		t.Fatal("zero")
	}
}
