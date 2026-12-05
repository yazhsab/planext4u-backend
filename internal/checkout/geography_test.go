package checkout

import (
	"testing"

	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/financial"
)

func geoDecision(scope Scope, vendor, address, tier string) commercialgeo.Decision {
	return commercialgeo.Decision{Enforced: true, PolicyVersion: financial.Version, TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID, Vendor: commercialgeo.VendorReach{VendorID: vendor, Tier: tier, Revision: 1}, Delivery: commercialgeo.DeliveryLocation{AddressID: address, CustomerID: scope.CustomerID}, Fingerprint: "synthetic-adapter-fixture"}
}
func TestQuoteGeographyRequiresEveryPurchasedPRDVendorAndExactScope(t *testing.T) {
	scope := Scope{TenantID: "tenant", Country: "IN", CustomerID: "customer"}
	q := Quote{CommercialPolicyVersion: financial.Version, Address: Address{ID: "address"}, LineCommercialTerms: []LineCommercialTerms{{VendorID: "vendor-a", VendorTier: "LOCAL_BASIC"}, {VendorID: "vendor-b", VendorTier: "PAN_INDIA_PLATINUM"}}}
	q.GeographyDecisions = []commercialgeo.Decision{geoDecision(scope, "vendor-a", "address", "LOCAL_BASIC"), geoDecision(scope, "vendor-b", "address", "PAN_INDIA_PLATINUM")}
	if !validQuoteGeography(scope, q) {
		t.Fatal("exact server decisions rejected")
	}
	for _, mutate := range []func(*Quote){
		func(v *Quote) { v.GeographyDecisions = v.GeographyDecisions[:1] },
		func(v *Quote) { v.GeographyDecisions[1] = v.GeographyDecisions[0] },
		func(v *Quote) { v.GeographyDecisions[0].TenantID = "sibling" },
		func(v *Quote) { v.GeographyDecisions[0].Country = "NG" },
		func(v *Quote) { v.GeographyDecisions[0].CustomerID = "sibling" },
		func(v *Quote) { v.GeographyDecisions[0].Delivery.CustomerID = "sibling" },
		func(v *Quote) { v.GeographyDecisions[0].Delivery.AddressID = "sibling" },
		func(v *Quote) { v.GeographyDecisions[0].Vendor.Tier = "LOCAL_PREMIUM" },
		func(v *Quote) { v.GeographyDecisions[0].PolicyVersion = "legacy" },
		func(v *Quote) { v.GeographyDecisions[0].Fingerprint = "" },
		func(v *Quote) { v.GeographyDecisions[0].Enforced = false },
	} {
		changed := cloneQuote(q)
		mutate(&changed)
		if validQuoteGeography(scope, changed) {
			t.Fatal("edited or incomplete decision authorized")
		}
	}
	legacy := Quote{CommercialPolicyVersion: "legacy-v1"}
	before := quoteValueFingerprint(legacy)
	legacy.GeographyDecisions = []commercialgeo.Decision{}
	if !validQuoteGeography(scope, legacy) || before != quoteValueFingerprint(legacy) {
		t.Fatal("empty optional decisions changed legacy authority")
	}
	q.GeographyDecisions[0].Vendor.StateIDs = []string{"state-original"}
	copy := cloneQuote(q)
	copy.GeographyDecisions[0].Vendor.StateIDs[0] = "mutated"
	if q.GeographyDecisions[0].Vendor.StateIDs[0] != "state-original" {
		t.Fatal("purchased snapshot aliases mutable response")
	}
}
