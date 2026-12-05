package vendorqueue

import (
	"context"
	"errors"
	"github.com/yazhsab/planext4u-backend/internal/booking"
	"github.com/yazhsab/planext4u-backend/internal/food"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"time"
)

var (
	ErrInvalid     = errors.New("invalid vendor queue request")
	ErrForbidden   = errors.New("vendor queue forbidden")
	ErrNotFound    = errors.New("vendor queue item not found")
	ErrConflict    = errors.New("vendor queue transition conflict")
	ErrUnavailable = errors.New("vendor queue unavailable")
)

type Scope struct{ TenantID, Country, VendorID, View string }
type Reference struct {
	ID, Kind, CustomerID string
	UpdatedAt            time.Time
}
type Cursor struct {
	At    time.Time `json:"at"`
	Kind  string    `json:"kind"`
	ID    string    `json:"id"`
	Scope string    `json:"scope"`
}
type Repository interface {
	Approved(context.Context, Scope) (bool, error)
	List(context.Context, Scope, *Cursor, int) ([]Reference, error)
	Find(context.Context, Scope, string, string) (Reference, error)
}
type ProductOrders interface {
	Get(order.Scope, string) (order.Order, error)
	Transition(order.Scope, string, string, int64, order.Status, string, string) (order.Order, bool, error)
}
type FoodOrders interface {
	Order(food.Actor, string) (food.Order, error)
	RestaurantTransition(food.Actor, string, string, int64, food.RestaurantTransitionRequest) (food.Order, bool, error)
}
type Bookings interface {
	Get(booking.Actor, string) (booking.Booking, error)
	ProviderTransition(booking.Actor, string, string, int64, booking.Status, string) (booking.Booking, bool, error)
	Start(booking.Actor, string, string, int64, string) (booking.Booking, bool, error)
	Complete(booking.Actor, string, string, int64, string) (booking.Booking, bool, error)
}
type RejectProduct func(context.Context, order.Scope, string, string, int64, string) (order.Order, bool, error)

// Line contains only the vendor's immutable preparation snapshot. Internal
// catalogue, customer and merchant identifiers never enter the queue response.
type Line struct {
	Name     string   `json:"name"`
	Variant  string   `json:"variant,omitempty"`
	Quantity int      `json:"quantity"`
	Options  []string `json:"options"`
	Note     string   `json:"note,omitempty"`
}
type Item struct {
	ID              string      `json:"id"`
	Kind            string      `json:"kind"`
	Revision        int64       `json:"revision"`
	Status          string      `json:"status"`
	Title           string      `json:"title"`
	CustomerLabel   string      `json:"customer_label"`
	Total           order.Money `json:"total"`
	AllowedActions  []string    `json:"allowed_actions"`
	Lines           []Line      `json:"lines"`
	StartsAt        *time.Time  `json:"starts_at,omitempty"`
	RefundState     string      `json:"refund_state,omitempty"`
	ShipmentID      string      `json:"shipment_id,omitempty"`
	CarrierShipping bool        `json:"carrier_shipping,omitempty"`
	carrierEligible bool
	ServiceAddress  *booking.ServiceAddress `json:"service_address,omitempty"`
	UpdatedAt       time.Time               `json:"updated_at"`
}
type Page struct {
	Items      []Item `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
}
type Command struct {
	ShipmentID   string `json:"shipment_id,omitempty"`
	Status       string `json:"status"`
	Reason       string `json:"reason,omitempty"`
	OTP          string `json:"otp,omitempty"`
	PhotoAssetID string `json:"photo_asset_id,omitempty"`
}
