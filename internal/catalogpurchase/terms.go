package catalogpurchase

import (
	"bytes"
	"encoding/json"
	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"io"
	"reflect"
)

type Scope struct{ TenantID, Country, CustomerID string }

// Matches binds the persisted order to its original durable customer-authorized
// purchase. It never resolves current policy or invents legacy purchased terms.
func Matches(scope Scope, orderID string, s order.CheckoutSnapshot, terms, progress []byte) bool {
	var original struct {
		Scope             struct{ TenantID, Country, CustomerID string }
		Reference, Method string
		Quote             json.RawMessage
		Policy            struct {
			WalletPointValueMinor int64
			ProductTaxTreatment   string
			Version               string
		}
	}
	var p struct {
		OrderID       string `json:"order_id"`
		PaymentID     string `json:"payment_id"`
		ReservationID string `json:"reservation_id"`
		CashDebitID   string `json:"cash_debit_id"`
	}
	if json.Unmarshal(terms, &original) != nil || json.Unmarshal(progress, &p) != nil || original.Scope.TenantID != scope.TenantID || original.Scope.Country != scope.Country || original.Scope.CustomerID != scope.CustomerID || original.Reference != s.CheckoutReference || original.Method != s.PaymentMethod || p.OrderID != orderID || p.PaymentID != s.PaymentID || p.ReservationID != s.ReservationID || original.Policy.WalletPointValueMinor != s.WalletPointValueMinor || original.Policy.ProductTaxTreatment != s.ProductTaxTreatment || original.Policy.Version != s.PricingPolicyVersion {
		return false
	}
	var q struct {
		Items   []order.LineSnapshot `json:"items"`
		Points  int64                `json:"wallet_points_redeemed"`
		Address struct {
			ID         string `json:"id"`
			Label      string `json:"label"`
			PostalCode string `json:"postal_code"`
			Locality   string `json:"locality"`
		} `json:"address"`
		Delivery struct{ ID string } `json:"delivery"`
		Cash     *order.Money        `json:"cash_wallet_applied"`
		Terms    []struct {
			ItemID                      string      `json:"item_id"`
			VariantID                   string      `json:"variant_id"`
			VendorID                    string      `json:"vendor_id"`
			VendorTier                  string      `json:"vendor_tier"`
			CommissionBasisPoints       int64       `json:"commission_basis_points"`
			WalletRedemptionBasisPoints int64       `json:"wallet_redemption_basis_points"`
			Commission                  order.Money `json:"commission"`
			Source                      string      `json:"source"`
		} `json:"line_commercial_terms"`
	}
	if json.Unmarshal(original.Quote, &q) != nil || len(q.Items) == 0 || len(q.Items) != len(q.Terms) || len(q.Items) != len(s.Lines) || q.Address.ID != s.Address.AddressID || q.Address.Label != s.Address.Label || q.Address.PostalCode != s.Address.PostalCode || q.Address.Locality != s.Address.Locality || q.Delivery.ID != s.Delivery.SlotID {
		return false
	}
	var a, b map[string]json.RawMessage
	raw, _ := json.Marshal(s)
	if json.Unmarshal(original.Quote, &a) != nil || json.Unmarshal(raw, &b) != nil {
		return false
	}
	for _, key := range []string{"cart_revision", "subtotal", "discount", "tax", "fees", "product_tax", "platform_fee", "platform_fee_tax", "delivery_fee", "marketplace_commission", "wallet_redemption_limit", "wallet_applied", "total", "pricing_policy_version", "commercial_policy_version"} {
		if !sameJSON(a[key], b[key]) {
			return false
		}
	}
	if s.CashTender == nil {
		if q.Cash != nil || p.CashDebitID != "" {
			return false
		}
	} else if q.Cash == nil || *q.Cash != s.CashTender.Amount || p.CashDebitID != s.CashTender.DebitID {
		return false
	}
	weights := make([]int64, len(q.Items))
	for i, l := range q.Items {
		if !id(l.VendorID) || !id(l.VariantID) || l.Quantity < 1 || l.LineTotal.AmountMinor < 0 {
			return false
		}
		weights[i] = l.LineTotal.AmountMinor
	}
	discounts, err := financial.Allocate(s.Discount.AmountMinor, weights)
	if err != nil {
		return false
	}
	charged := s.ProductTax.AmountMinor
	if s.ProductTaxTreatment == "INCLUSIVE" {
		charged = 0
	}
	taxes, err := financial.Allocate(charged, weights)
	if err != nil {
		return false
	}
	for i := range q.Items {
		l, t := &q.Items[i], q.Terms[i]
		if t.ItemID != l.ItemID || t.VariantID != l.VariantID || t.VendorID != l.VendorID || t.Commission.Currency != s.Total.Currency {
			return false
		}
		calculated, e := financial.BasisPoints(l.LineTotal.AmountMinor, t.CommissionBasisPoints, true)
		if e != nil || calculated != t.Commission.AmountMinor {
			return false
		}
		l.DiscountMinor = discounts[i]
		l.TaxMinor = taxes[i]
		l.VendorTier = t.VendorTier
		l.CommissionBasisPoints = t.CommissionBasisPoints
		l.WalletRedemptionBasisPoints = t.WalletRedemptionBasisPoints
		l.CommissionMinor = t.Commission.AmountMinor
		l.CommercialRuleSource = t.Source
	}
	lines, err := order.AllocateWalletPoints(q.Items, q.Points, s.WalletPointValueMinor, s.ProductTaxTreatment)
	return err == nil && reflect.DeepEqual(lines, s.Lines)
}

func id(value string) bool {
	v, err := uuid.Parse(value)
	return err == nil && v != uuid.Nil && v.String() == value
}
func sameJSON(left, right []byte) bool {
	normalize := func(raw []byte) ([]byte, error) {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			return nil, io.ErrUnexpectedEOF
		}
		return json.Marshal(value)
	}
	a, ae := normalize(left)
	b, be := normalize(right)
	return ae == nil && be == nil && bytes.Equal(a, b)
}
