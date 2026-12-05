package checkout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/inventory"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/qcommerce"
)

type FulfillmentMode string

const (
	FulfillmentStandard  FulfillmentMode = "STANDARD"
	FulfillmentQCommerce FulfillmentMode = "Q_COMMERCE"
)

type QCommerceAuthority interface {
	ResolveRoute(context.Context, commercialgeo.Scope, []commercialgeo.Decision, []inventory.Line) (qcommerce.Route, error)
	ValidateInTransaction(context.Context, pgx.Tx, commercialgeo.Scope, qcommerce.Route) error
}
type QCommerceAvailability interface {
	Available(context.Context, string, string, string) error
}

func validFulfillmentMode(m FulfillmentMode) bool {
	return m == "" || m == FulfillmentStandard || m == FulfillmentQCommerce
}
func qcommerceRequestFingerprint(m FulfillmentMode) string {
	if m == FulfillmentQCommerce {
		return "\x00Q_COMMERCE"
	}
	return ""
}
func qcommerceQuoteFingerprint(q Quote) string {
	if q.FulfillmentMode != FulfillmentQCommerce {
		return ""
	}
	b, _ := json.Marshal(q.QCommerceRoute)
	return "\x00Q_COMMERCE\x00" + string(b)
}
func cloneQCommerce(v *qcommerce.Route) *qcommerce.Route {
	if v == nil {
		return nil
	}
	b, _ := json.Marshal(v)
	var out qcommerce.Route
	_ = json.Unmarshal(b, &out)
	return &out
}
func equalQCommerceJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}
func quoteStockLines(q Quote) []inventory.Line {
	lines := make([]inventory.Line, 0, len(q.Items))
	for _, l := range q.Items {
		lines = append(lines, inventory.Line{VariantID: l.VariantID, Quantity: l.Quantity})
	}
	return lines
}
func (s *Service) resolveQCommerce(ctx context.Context, scope Scope, q *Quote, mode FulfillmentMode) error {
	if q == nil || !validFulfillmentMode(mode) {
		return ErrInvalidRequest
	}
	q.FulfillmentMode = ""
	q.QCommerceRoute = nil
	if mode != FulfillmentQCommerce {
		return nil
	}
	if s.deps.QCommerceAvailability != nil {
		if e := s.deps.QCommerceAvailability.Available(ctx, scope.TenantID, scope.Country, q.Total.Currency); e != nil {
			return ErrFulfillmentUnavailable
		}
	}
	if _, ok := s.store.(placeIntentStore); !ok {
		return ErrCommercialTerms
	}
	if s.deps.QCommerce == nil || !validQuoteGeography(scope, *q) {
		return ErrCommercialTerms
	}
	if _, ok := s.deps.Inventory.(inventory.FacilityReservationService); !ok {
		return ErrCommercialTerms
	}
	r, e := s.deps.QCommerce.ResolveRoute(ctx, geoScope(scope), q.GeographyDecisions, quoteStockLines(*q))
	if e != nil {
		return qcommerceError(e)
	}
	q.FulfillmentMode = FulfillmentQCommerce
	q.QCommerceRoute = &r
	if !validQuoteQCommerce(scope, *q) {
		return ErrCommercialTerms
	}
	return nil
}
func validQuoteQCommerce(scope Scope, q Quote) bool {
	if q.FulfillmentMode == "" || q.FulfillmentMode == FulfillmentStandard {
		return q.QCommerceRoute == nil
	}
	if q.FulfillmentMode != FulfillmentQCommerce || q.QCommerceRoute == nil || !validQuoteGeography(scope, q) {
		return false
	}
	r := q.QCommerceRoute
	if r.TenantID != scope.TenantID || r.Country != scope.Country || r.CustomerID != scope.CustomerID || r.Fingerprint == "" || r.Destination.AddressID != q.Address.ID || r.Destination.CustomerID != scope.CustomerID || r.PostalCode != q.Address.PostalCode || !equalQCommerceJSON(r.CommercialDecisions, q.GeographyDecisions) || len(r.Lines) != len(q.Items) || len(r.Products) != len(q.Items) {
		return false
	}
	want := map[string]bool{}
	for _, item := range q.Items {
		if want[item.VariantID] {
			return false
		}
		want[item.VariantID] = true
		found := false
		for _, l := range r.Lines {
			if l.VariantID == item.VariantID && l.Quantity == item.Quantity {
				if found {
					return false
				}
				found = true
			}
		}
		if !found {
			return false
		}
		found = false
		for _, p := range r.Products {
			if p.VariantID == item.VariantID && p.ItemID == item.ItemID && p.VendorID == item.VendorID {
				if found {
					return false
				}
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}
func qcommerceError(e error) error {
	switch {
	case errors.Is(e, qcommerce.ErrConflict), errors.Is(e, commercialgeo.ErrConflict):
		return ErrQuoteStale
	case errors.Is(e, qcommerce.ErrUnavailable), errors.Is(e, commercialgeo.ErrIneligible), errors.Is(e, commercialgeo.ErrIncomplete):
		return ErrSlotNotAvailable
	case errors.Is(e, qcommerce.ErrInvalid):
		return ErrInvalidRequest
	}
	return e
}
func (store *PostgresStore) SetQCommerceAuthority(a QCommerceAuthority) { store.qcommerce = a }
func configureQCommerce(store stateStore, a QCommerceAuthority) {
	if setter, ok := store.(interface{ SetQCommerceAuthority(QCommerceAuthority) }); ok {
		setter.SetQCommerceAuthority(a)
	}
}
func (store *PostgresStore) validateQCommerceAuthorization(ctx context.Context, tx pgx.Tx, value placeIntent) error {
	if !validQuoteQCommerce(value.Scope, value.Quote) {
		return ErrQuoteStale
	}
	if value.Quote.FulfillmentMode != FulfillmentQCommerce {
		return nil
	}
	if store.qcommerce == nil {
		return ErrCommercialTerms
	}
	return qcommerceError(store.qcommerce.ValidateInTransaction(ctx, tx, geoScope(value.Scope), *value.Quote.QCommerceRoute))
}
func applyQCommerceSnapshot(s *order.CheckoutSnapshot, q Quote) {
	if s == nil {
		return
	}
	s.FulfillmentMode = string(q.FulfillmentMode)
	s.QCommerceRoute = cloneQCommerce(q.QCommerceRoute)
}
func reservationMatchesQCommerce(q Quote, r inventory.Reservation) bool {
	if q.FulfillmentMode != FulfillmentQCommerce {
		return r.FacilityID == ""
	}
	return q.QCommerceRoute != nil && r.FacilityID == q.QCommerceRoute.Facility.ID
}
func (s *Service) reserveQCommerce(scope Scope, key, ref string, q Quote, expires time.Time) (inventory.Reservation, bool, error) {
	if q.FulfillmentMode != FulfillmentQCommerce {
		return s.deps.Inventory.Reserve(inventory.Scope{TenantID: scope.TenantID, Country: scope.Country}, key, ref, quoteStockLines(q), expires)
	}
	if !validQuoteQCommerce(scope, q) {
		return inventory.Reservation{}, false, ErrQuoteStale
	}
	authority, ok := s.deps.Inventory.(inventory.FacilityReservationService)
	if !ok {
		return inventory.Reservation{}, false, ErrCommercialTerms
	}
	return authority.ReserveAtFacility(inventory.Scope{TenantID: scope.TenantID, Country: scope.Country}, key, ref, q.QCommerceRoute.Facility.ID, q.QCommerceRoute.Facility.Revision, quoteStockLines(q), expires)
}
