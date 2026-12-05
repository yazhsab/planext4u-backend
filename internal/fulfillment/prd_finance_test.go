package fulfillment

import (
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"testing"
)

func TestTCFIN001SupplierLedgerUsesImmutableFinancialVersion(t *testing.T) {
	service, _ := fulfillmentFixture(t)
	actor := fulfillmentActor("finance-prd", "FINANCE", true)
	snapshot := order.CheckoutSnapshot{PricingPolicyVersion: "pricing-prd-v1", CommercialPolicyVersion: financial.Version, Total: order.Money{AmountMinor: 18100, Currency: "INR"}, Lines: []order.LineSnapshot{{VendorID: "vendor-prd", LineTotal: order.Money{AmountMinor: 12900, Currency: "INR"}, DiscountMinor: 700, CommissionMinor: 1548}}}
	entry, err := service.SeedOrderSettlement(actor, "vendor-prd", "order-prd-001", "PRODUCT", "vendor-prd", snapshot)
	if err != nil || entry.Gross.AmountMinor != 12200 || entry.Commission.AmountMinor != 1548 || entry.Tax.AmountMinor != 0 || entry.Net.AmountMinor != 10652 {
		t.Fatalf("PRD supplier ledger: %+v %v", entry, err)
	}
	snapshot.CommercialPolicyVersion = "legacy-commercial-v1"
	legacy, err := service.SeedOrderSettlement(actor, "vendor-prd", "order-prd-002", "PRODUCT", "vendor-prd", snapshot)
	if err != nil || legacy.Tax.AmountMinor == 0 || legacy.Net.AmountMinor == entry.Net.AmountMinor {
		t.Fatalf("legacy terms silently repriced: %+v %v", legacy, err)
	}
}
