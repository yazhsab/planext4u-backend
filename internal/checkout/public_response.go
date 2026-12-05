package checkout

import (
	"github.com/yazhsab/planext4u-backend/internal/commerce"
	"github.com/yazhsab/planext4u-backend/internal/inventory"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
	"time"
)

// Public response DTOs are allowlists; durable authority snapshots never leave the HTTP boundary.
type PublicQuote struct {
	FulfillmentMode         FulfillmentMode           `json:"fulfillment_mode,omitempty"`
	CashWalletApplied       *Money                    `json:"cash_wallet_applied,omitempty"`
	ID                      string                    `json:"id"`
	CartRevision            int64                     `json:"cart_revision"`
	Items                   []commerce.CartLine       `json:"items"`
	Address                 Address                   `json:"address"`
	Delivery                DeliverySlot              `json:"delivery"`
	Subtotal                Money                     `json:"subtotal"`
	Discount                Money                     `json:"discount"`
	Tax                     Money                     `json:"tax"`
	Fees                    Money                     `json:"fees"`
	ProductTax              Money                     `json:"product_tax"`
	PlatformFee             Money                     `json:"platform_fee"`
	PlatformFeeTax          Money                     `json:"platform_fee_tax"`
	DeliveryFee             Money                     `json:"delivery_fee"`
	MarketplaceCommission   Money                     `json:"marketplace_commission"`
	WalletRedemptionLimit   Money                     `json:"wallet_redemption_limit"`
	WalletApplied           Money                     `json:"wallet_applied"`
	WalletPointsRedeemed    int64                     `json:"wallet_points_redeemed"`
	LineCommercialTerms     []LineCommercialTerms     `json:"line_commercial_terms"`
	Total                   Money                     `json:"total"`
	PromotionCode           string                    `json:"promotion_code,omitempty"`
	PricingPolicyVersion    string                    `json:"pricing_policy_version"`
	CommercialPolicyVersion string                    `json:"commercial_policy_version"`
	PaymentMethods          []payment.Method          `json:"payment_methods"`
	Warnings                []string                  `json:"warnings"`
	AllowedActions          []string                  `json:"allowed_actions"`
	ExpiresAt               time.Time                 `json:"expires_at"`
	CreatedAt               time.Time                 `json:"created_at"`
	FulfillmentSummary      *order.FulfillmentSummary `json:"fulfillment_summary,omitempty"`
}
type PublicReservation struct {
	ID             string                     `json:"id"`
	TenantID       string                     `json:"tenant_id"`
	Country        string                     `json:"country"`
	OrderReference string                     `json:"order_reference"`
	State          inventory.ReservationState `json:"state"`
	Lines          []inventory.Line           `json:"lines"`
	RestockedLines []inventory.Line           `json:"restocked_lines,omitempty"`
	CreatedAt      time.Time                  `json:"created_at"`
	ExpiresAt      time.Time                  `json:"expires_at"`
	UpdatedAt      time.Time                  `json:"updated_at"`
}
type PublicPlaceResult struct {
	CashWalletDebit *walletcash.Entry   `json:"cash_wallet_debit,omitempty"`
	Quote           PublicQuote         `json:"quote"`
	Reservation     PublicReservation   `json:"reservation"`
	Payment         payment.Payment     `json:"payment"`
	Order           order.PublicOrder   `json:"order"`
	WalletDebit     *wallet.LedgerEntry `json:"wallet_debit,omitempty"`
}
type PublicCancellationResult struct {
	CashWalletRefund *walletcash.Entry   `json:"cash_wallet_refund,omitempty"`
	Order            order.PublicOrder   `json:"order"`
	Payment          payment.Payment     `json:"payment"`
	WalletRefund     *wallet.LedgerEntry `json:"wallet_refund,omitempty"`
	Inventory        PublicReservation   `json:"inventory"`
	RefundPending    bool                `json:"refund_pending"`
}
type PublicReturnResult struct {
	CashWalletRefund *walletcash.Entry   `json:"cash_wallet_refund,omitempty"`
	Order            order.PublicOrder   `json:"order"`
	Payment          *payment.Payment    `json:"payment,omitempty"`
	WalletRefund     *wallet.LedgerEntry `json:"wallet_refund,omitempty"`
	Inventory        PublicReservation   `json:"inventory"`
	Pending          bool                `json:"pending"`
}

func publicQuoteResponse(q Quote) PublicQuote {
	v := PublicQuote{FulfillmentMode: q.FulfillmentMode, CashWalletApplied: q.CashWalletApplied, ID: q.ID, CartRevision: q.CartRevision, Items: q.Items, Address: q.Address, Delivery: q.Delivery, Subtotal: q.Subtotal, Discount: q.Discount, Tax: q.Tax, Fees: q.Fees, ProductTax: q.ProductTax, PlatformFee: q.PlatformFee, PlatformFeeTax: q.PlatformFeeTax, DeliveryFee: q.DeliveryFee, MarketplaceCommission: q.MarketplaceCommission, WalletRedemptionLimit: q.WalletRedemptionLimit, WalletApplied: q.WalletApplied, WalletPointsRedeemed: q.WalletPointsRedeemed, LineCommercialTerms: q.LineCommercialTerms, Total: q.Total, PromotionCode: q.PromotionCode, PricingPolicyVersion: q.PricingPolicyVersion, CommercialPolicyVersion: q.CommercialPolicyVersion, PaymentMethods: q.PaymentMethods, Warnings: q.Warnings, AllowedActions: q.AllowedActions, ExpiresAt: q.ExpiresAt, CreatedAt: q.CreatedAt, FulfillmentSummary: nil}
	if q.FulfillmentMode == FulfillmentQCommerce && q.QCommerceRoute != nil {
		v.FulfillmentSummary = &order.FulfillmentSummary{Mode: string(FulfillmentQCommerce), FacilityLabel: q.QCommerceRoute.Facility.Name}
	}
	return v
}
func publicReservationResponse(r inventory.Reservation) PublicReservation {
	return PublicReservation{ID: r.ID, TenantID: r.TenantID, Country: r.Country, OrderReference: r.OrderReference, State: r.State, Lines: r.Lines, RestockedLines: r.RestockedLines, CreatedAt: r.CreatedAt, ExpiresAt: r.ExpiresAt, UpdatedAt: r.UpdatedAt}
}
func publicCheckoutResponse(v any) any {
	switch value := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(value))
		for key, item := range value {
			out[key] = publicCheckoutResponse(item)
		}
		return out
	case []any:
		out := make([]any, len(value))
		for i, item := range value {
			out[i] = publicCheckoutResponse(item)
		}
		return out
	case Quote:
		return publicQuoteResponse(value)
	case *Quote:
		if value == nil {
			return value
		}
		return publicQuoteResponse(*value)
	case PlaceResult:
		return PublicPlaceResult{CashWalletDebit: value.CashWalletDebit, Quote: publicQuoteResponse(value.Quote), Reservation: publicReservationResponse(value.Reservation), Payment: value.Payment, Order: order.PublicResponse(value.Order), WalletDebit: value.WalletDebit}
	case CancellationResult:
		return PublicCancellationResult{CashWalletRefund: value.CashWalletRefund, Order: order.PublicResponse(value.Order), Payment: value.Payment, WalletRefund: value.WalletRefund, Inventory: publicReservationResponse(value.Inventory), RefundPending: value.RefundPending}
	case ReturnResult:
		return PublicReturnResult{CashWalletRefund: value.CashWalletRefund, Order: order.PublicResponse(value.Order), Payment: value.Payment, WalletRefund: value.WalletRefund, Inventory: publicReservationResponse(value.Inventory), Pending: value.Pending}
	case order.Order:
		return order.PublicResponse(value)
	case []order.Order:
		out := make([]order.PublicOrder, 0, len(value))
		for _, o := range value {
			out = append(out, order.PublicResponse(o))
		}
		return out
	}
	return v
}
