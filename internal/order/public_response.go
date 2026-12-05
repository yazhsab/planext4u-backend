package order

import "time"

// These explicit public allowlists deliberately exclude durable routing proof.
type FulfillmentSummary struct {
	Mode          string `json:"mode"`
	FacilityLabel string `json:"facility_label,omitempty"`
}
type PublicCheckoutSnapshot struct {
	FulfillmentMode         string              `json:"fulfillment_mode,omitempty"`
	CashTender              *CashTenderSnapshot `json:"cash_tender,omitempty"`
	CheckoutReference       string              `json:"checkout_reference,omitempty"`
	CartRevision            int64               `json:"cart_revision"`
	Lines                   []LineSnapshot      `json:"lines"`
	Address                 AddressSnapshot     `json:"address"`
	Delivery                DeliverySnapshot    `json:"delivery"`
	Subtotal                Money               `json:"subtotal"`
	Discount                Money               `json:"discount"`
	Tax                     Money               `json:"tax"`
	Fees                    Money               `json:"fees"`
	ProductTax              Money               `json:"product_tax"`
	ProductTaxTreatment     string              `json:"product_tax_treatment"`
	PlatformFee             Money               `json:"platform_fee"`
	PlatformFeeTax          Money               `json:"platform_fee_tax"`
	DeliveryFee             Money               `json:"delivery_fee"`
	MarketplaceCommission   Money               `json:"marketplace_commission"`
	WalletRedemptionLimit   Money               `json:"wallet_redemption_limit"`
	WalletApplied           Money               `json:"wallet_applied"`
	WalletPointValueMinor   int64               `json:"wallet_point_value_minor,omitempty"`
	WalletAllocationVersion string              `json:"wallet_allocation_version,omitempty"`
	Total                   Money               `json:"total"`
	PromotionCode           string              `json:"promotion_code,omitempty"`
	PricingPolicyVersion    string              `json:"pricing_policy_version"`
	CommercialPolicyVersion string              `json:"commercial_policy_version"`
	ReservationID           string              `json:"reservation_id"`
	PaymentID               string              `json:"payment_id"`
	PaymentMethod           string              `json:"payment_method"`
	FulfillmentSummary      *FulfillmentSummary `json:"fulfillment_summary,omitempty"`
}
type PublicOrder struct {
	ID             string                 `json:"id"`
	Revision       int64                  `json:"revision"`
	Status         Status                 `json:"status"`
	Snapshot       PublicCheckoutSnapshot `json:"snapshot"`
	AllowedActions []string               `json:"allowed_actions"`
	Timeline       []TimelineEvent        `json:"timeline"`
	Proof          *Proof                 `json:"proof,omitempty"`
	Return         *ReturnCase            `json:"return,omitempty"`
	Returns        []ReturnCase           `json:"returns,omitempty"`
	Rating         *Rating                `json:"rating,omitempty"`
	CreatedAt      time.Time              `json:"created_at"`
	UpdatedAt      time.Time              `json:"updated_at"`
	Shipments      []Shipment             `json:"shipments,omitempty"`
}

func PublicResponse(o Order) PublicOrder {
	s := PublicCheckoutSnapshot{FulfillmentMode: o.Snapshot.FulfillmentMode, CashTender: o.Snapshot.CashTender, CheckoutReference: o.Snapshot.CheckoutReference, CartRevision: o.Snapshot.CartRevision, Lines: o.Snapshot.Lines, Address: o.Snapshot.Address, Delivery: o.Snapshot.Delivery, Subtotal: o.Snapshot.Subtotal, Discount: o.Snapshot.Discount, Tax: o.Snapshot.Tax, Fees: o.Snapshot.Fees, ProductTax: o.Snapshot.ProductTax, ProductTaxTreatment: o.Snapshot.ProductTaxTreatment, PlatformFee: o.Snapshot.PlatformFee, PlatformFeeTax: o.Snapshot.PlatformFeeTax, DeliveryFee: o.Snapshot.DeliveryFee, MarketplaceCommission: o.Snapshot.MarketplaceCommission, WalletRedemptionLimit: o.Snapshot.WalletRedemptionLimit, WalletApplied: o.Snapshot.WalletApplied, WalletPointValueMinor: o.Snapshot.WalletPointValueMinor, WalletAllocationVersion: o.Snapshot.WalletAllocationVersion, Total: o.Snapshot.Total, PromotionCode: o.Snapshot.PromotionCode, PricingPolicyVersion: o.Snapshot.PricingPolicyVersion, CommercialPolicyVersion: o.Snapshot.CommercialPolicyVersion, ReservationID: o.Snapshot.ReservationID, PaymentID: o.Snapshot.PaymentID, PaymentMethod: o.Snapshot.PaymentMethod, FulfillmentSummary: nil}
	if o.Snapshot.FulfillmentMode == "Q_COMMERCE" && o.Snapshot.QCommerceRoute != nil {
		s.FulfillmentSummary = &FulfillmentSummary{Mode: "Q_COMMERCE", FacilityLabel: o.Snapshot.QCommerceRoute.Facility.Name}
	}
	return PublicOrder{ID: o.ID, Revision: o.Revision, Status: o.Status, Snapshot: s, AllowedActions: o.AllowedActions, Timeline: o.Timeline, Proof: o.Proof, Return: o.Return, Returns: o.Returns, Rating: o.Rating, CreatedAt: o.CreatedAt, UpdatedAt: o.UpdatedAt, Shipments: o.Shipments}
}
