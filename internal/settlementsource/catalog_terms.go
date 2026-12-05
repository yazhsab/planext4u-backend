package settlementsource

import (
	"github.com/yazhsab/planext4u-backend/internal/catalogpurchase"
	"github.com/yazhsab/planext4u-backend/internal/order"
)

func purchasedCatalogMatches(scope Scope, customer, orderID string, snapshot order.CheckoutSnapshot, terms, progress []byte) bool {
	return catalogpurchase.Matches(catalogpurchase.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: customer}, orderID, snapshot, terms, progress)
}
