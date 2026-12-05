package checkout

import (
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"testing"
)

func TestPRDCommercialPoliciesEnforceAllEightTierRanges(t *testing.T) {
	for _, tier := range financial.VendorTiers() {
		policy := CommercialTermsPolicy{TenantID: "tenant-prd", Country: "IN", Version: financial.Version, DefaultVendorTier: tier.Name, DefaultCommissionBasisPoints: 1200, DefaultWalletBasisPoints: tier.MinimumBasisPoints}
		if _, err := NewStaticCommercialTermsResolver([]CommercialTermsPolicy{policy}); err != nil {
			t.Fatalf("valid tier %s: %v", tier.Name, err)
		}
		for _, bad := range []int64{tier.MinimumBasisPoints - 1, tier.MaximumBasisPoints + 1} {
			policy.DefaultWalletBasisPoints = bad
			if _, err := NewStaticCommercialTermsResolver([]CommercialTermsPolicy{policy}); err == nil {
				t.Fatalf("invalid cap %s %d", tier.Name, bad)
			}
		}
	}
	if validResolvedTerms(CommercialTerms{PolicyVersion: financial.Version, VendorTier: "LOCAL_BASIC", CommissionBasisPoints: 1200, WalletRedemptionBasisPoints: 3000, Source: CommercialRuleVendor}) {
		t.Fatal("unsafe database tier accepted")
	}
}
