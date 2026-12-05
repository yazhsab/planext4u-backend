package checkout

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/financial"
)

type GeographyAuthority interface {
	Resolve(context.Context, commercialgeo.Scope, string, string, string, string) (commercialgeo.Decision, error)
	ValidateInTransaction(context.Context, pgx.Tx, commercialgeo.Scope, []commercialgeo.Decision) error
}

func geoScope(s Scope) commercialgeo.Scope {
	return commercialgeo.Scope{TenantID: s.TenantID, Country: s.Country, CustomerID: s.CustomerID}
}

// A validator cannot discover a decision removed from its caller's snapshot.
// Bind one decision to every purchased PRD vendor's actual line terms first.
func validQuoteGeography(scope Scope, q Quote) bool {
	if q.CommercialPolicyVersion != financial.Version {
		return len(q.GeographyDecisions) == 0
	}
	want := map[string]string{}
	for _, line := range q.LineCommercialTerms {
		if tier, ok := want[line.VendorID]; ok && tier != line.VendorTier {
			return false
		}
		want[line.VendorID] = line.VendorTier
	}
	if len(want) == 0 || len(want) != len(q.GeographyDecisions) {
		return false
	}
	for _, d := range q.GeographyDecisions {
		tier, ok := want[d.Vendor.VendorID]
		if !ok || !d.Enforced || d.PolicyVersion != financial.Version || d.TenantID != scope.TenantID || d.Country != scope.Country || d.CustomerID != scope.CustomerID || d.Delivery.CustomerID != scope.CustomerID || d.Delivery.AddressID != q.Address.ID || d.Vendor.Tier != tier || d.Fingerprint == "" {
			return false
		}
		delete(want, d.Vendor.VendorID)
	}
	return len(want) == 0
}
func cloneGeo(v []commercialgeo.Decision) []commercialgeo.Decision {
	if len(v) == 0 {
		return nil
	}
	raw, _ := json.Marshal(v)
	var out []commercialgeo.Decision
	_ = json.Unmarshal(raw, &out)
	return out
}
func (store *PostgresStore) SetCommercialGeographyValidator(authority GeographyAuthority) {
	store.geography = authority
}
func configureGeography(store stateStore, authority GeographyAuthority) {
	if setter, ok := store.(interface{ SetCommercialGeographyValidator(GeographyAuthority) }); ok {
		setter.SetCommercialGeographyValidator(authority)
	}
}
