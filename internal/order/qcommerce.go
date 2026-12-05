package order

import (
	"encoding/json"
	"github.com/yazhsab/planext4u-backend/internal/qcommerce"
)

func cloneQCommerceRoute(v *qcommerce.Route) *qcommerce.Route {
	if v == nil {
		return nil
	}
	b, _ := json.Marshal(v)
	var out qcommerce.Route
	_ = json.Unmarshal(b, &out)
	return &out
}

// The snapshot validates caller binding in addition to the routing domain's
// live transaction authorization. It cannot accept a route for another basket.
func validQCommerceSnapshot(s CheckoutSnapshot) bool {
	if s.FulfillmentMode == "" || s.FulfillmentMode == "STANDARD" {
		return s.QCommerceRoute == nil
	}
	if s.FulfillmentMode != "Q_COMMERCE" || s.QCommerceRoute == nil {
		return false
	}
	r := s.QCommerceRoute
	if r.Fingerprint == "" || r.Facility.ID == "" || r.Destination.AddressID != s.Address.AddressID || r.PostalCode != s.Address.PostalCode || len(r.Lines) != len(s.Lines) || len(r.Products) != len(s.Lines) {
		return false
	}
	want := map[string]LineSnapshot{}
	for _, l := range s.Lines {
		if _, exists := want[l.VariantID]; exists {
			return false
		}
		want[l.VariantID] = l
	}
	for _, l := range r.Lines {
		v, ok := want[l.VariantID]
		if !ok || v.Quantity != l.Quantity {
			return false
		}
	}
	seen := map[string]bool{}
	for _, p := range r.Products {
		l, ok := want[p.VariantID]
		if !ok || seen[p.VariantID] || l.ItemID != p.ItemID || l.VendorID != p.VendorID {
			return false
		}
		seen[p.VariantID] = true
	}
	return len(seen) == len(want)
}
func validQCommerceScope(scope Scope, s CheckoutSnapshot) bool {
	if s.QCommerceRoute == nil {
		return true
	}
	r := s.QCommerceRoute
	return r.TenantID == scope.TenantID && r.Country == scope.Country && r.CustomerID == scope.CustomerID
}
