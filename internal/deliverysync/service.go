// Package deliverysync connects rider events to authoritative customer orders.
// It never accepts public callbacks or client-authored lifecycle evidence.
package deliverysync

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/food"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/order"
)

type ProductOrders interface {
	Get(order.Scope, string) (order.Order, error)
	Transition(order.Scope, string, string, int64, order.Status, string, string) (order.Order, bool, error)
	RecordPOD(order.Scope, string, string, int64, order.Proof) (order.Order, bool, error)
}
type FoodOrders interface {
	Order(food.Actor, string) (food.Order, error)
	DispatchTransition(food.Actor, string, string, int64, food.OrderStatus) (food.Order, bool, error)
}
type RestaurantOwner func(context.Context, string, string, string) (string, error)
type Service struct {
	qcommerce        QCommerceAuthority
	qcommerceSources QCommerceSourceReader
	products         ProductOrders
	food             FoodOrders
	owner            RestaurantOwner
	cod              CODAuthority
}

func New(products ProductOrders, meals FoodOrders, owner RestaurantOwner) (*Service, error) {
	if products == nil || meals == nil || owner == nil {
		return nil, fulfillment.ErrInvalidRequest
	}
	return &Service{products: products, food: meals, owner: owner}, nil
}
func (service *Service) ValidateDispatch(ctx context.Context, actor fulfillment.Actor, seed fulfillment.TaskSeed) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	switch seed.OrderType {
	case "PRODUCT":
		value, err := service.products.Get(order.Scope{TenantID: actor.TenantID, Country: actor.Country, CustomerID: seed.CustomerID}, seed.OrderID)
		if errors.Is(err, order.ErrOrderNotFound) || errors.Is(err, order.ErrInvalidRequest) {
			return fulfillment.ErrForbidden
		}
		if err != nil {
			return fulfillment.ErrSourceUnavailable
		}
		if value.Snapshot.FulfillmentMode == "Q_COMMERCE" || value.Snapshot.QCommerceRoute != nil {
			if service.qcommerce == nil || value.Snapshot.QCommerceRoute == nil || seed.FacilityID != value.Snapshot.QCommerceRoute.Facility.ID {
				return fulfillment.ErrSourceUnavailable
			}
		} else if seed.FacilityID != "" {
			return fulfillment.ErrForbidden
		}
		if len(value.Shipments) > 0 {
			shipment, found := findShipment(value, seed.ShipmentID)
			if !found || shipment.VendorID != seed.CounterpartyID {
				return fulfillment.ErrForbidden
			}
			if shipment.Status != order.StatusReadyForHandover || shipment.Total.Currency != seed.Earning.Currency || value.Snapshot.Address.PostalCode != seed.ZoneID {
				return fulfillment.ErrInvalidTransition
			}
			return checkCashSeed(value.Snapshot.PaymentMethod, shipment.AmountDue, seed)
		}
		if seed.ShipmentID != "" {
			return fulfillment.ErrForbidden
		}
		if err := checkCashSeed(value.Snapshot.PaymentMethod, value.Snapshot.Total, seed); err != nil {
			return err
		}
		if value.Status != order.StatusReadyForHandover || len(value.Snapshot.Lines) == 0 || value.Snapshot.Total.Currency != seed.Earning.Currency || value.Snapshot.Address.PostalCode != seed.ZoneID {
			return fulfillment.ErrInvalidTransition
		}
		for _, line := range value.Snapshot.Lines {
			if line.VendorID != seed.CounterpartyID {
				return fulfillment.ErrForbidden
			}
		}
		return nil
	case "FOOD":
		if seed.ShipmentID != "" || seed.CODAmount != nil && seed.CODAmount.AmountMinor != 0 {
			return fulfillment.ErrInvalidRequest
		}
		value, err := service.food.Order(food.Actor{TenantID: actor.TenantID, Country: actor.Country, Subject: seed.CustomerID, Roles: []string{"CUSTOMER"}}, seed.OrderID)
		if errors.Is(err, food.ErrNotFound) || errors.Is(err, food.ErrForbidden) || (err == nil && value.CustomerID != seed.CustomerID) {
			return fulfillment.ErrForbidden
		}
		if err != nil {
			return fulfillment.ErrSourceUnavailable
		}
		if value.Status != food.StatusReady || value.Total.Currency != seed.Earning.Currency || value.PostalCode != seed.ZoneID {
			return fulfillment.ErrInvalidTransition
		}
		owner, err := service.owner(ctx, actor.TenantID, actor.Country, value.RestaurantID)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && owner != seed.CounterpartyID) {
			return fulfillment.ErrForbidden
		}
		if err != nil {
			return fulfillment.ErrSourceUnavailable
		}
		return nil
	default:
		// Service visits follow the booking OTP/evidence lifecycle, not parcel POD.
		return fulfillment.ErrInvalidRequest
	}
}
func (service *Service) ApplyDelivery(ctx context.Context, event fulfillment.DeliveryEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, id := range []string{event.ID, event.TenantID, event.TaskID, event.OrderID, event.CustomerID, event.CounterpartyID, event.RiderID} {
		if uuid.Validate(id) != nil {
			return fulfillment.ErrInvalidRequest
		}
	}
	if len(event.Country) != 2 || event.Country != strings.ToUpper(event.Country) || event.Revision < 1 || event.OccurredAt.IsZero() {
		return fulfillment.ErrInvalidRequest
	}
	if event.Status == "DELIVERED" && uuid.Validate(event.PhotoAssetID) != nil {
		return order.ErrProofRequired
	}
	switch event.OrderType {
	case "PRODUCT":
		return service.applyProduct(ctx, event)
	case "FOOD":
		return service.applyFood(ctx, event)
	default:
		return fulfillment.ErrInvalidRequest
	}
}
func targetStep(status string) int {
	switch status {
	case "ASSIGNED":
		return 1
	case "PICKED_UP":
		return 3
	case "DELIVERED":
		return 4
	}
	return 0
}
func productStep(status order.Status) int {
	switch status {
	case order.StatusReadyForHandover:
		return 0
	case order.StatusAssigned:
		return 1
	case order.StatusPickedUp:
		return 2
	case order.StatusOutForDelivery:
		return 3
	case order.StatusDeliveredPendingConfirmation, order.StatusCompleted, order.StatusReturnRequested, order.StatusReturnApproved, order.StatusReturnRejected, order.StatusReturned, order.StatusRefunded:
		return 4
	}
	return -1
}
func (service *Service) applyProduct(ctx context.Context, event fulfillment.DeliveryEvent) error {
	if event.ShipmentID != "" {
		return service.applyProductShipment(ctx, event)
	}
	target := targetStep(event.Status)
	if target == 0 {
		return fulfillment.ErrInvalidRequest
	}
	scope := order.Scope{TenantID: event.TenantID, Country: event.Country, CustomerID: event.CustomerID}
	for step := 0; step < 5; step++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		value, err := service.products.Get(scope, event.OrderID)
		if err != nil {
			return err
		}
		if len(value.Snapshot.Lines) == 0 {
			return fulfillment.ErrForbidden
		}
		for _, line := range value.Snapshot.Lines {
			if line.VendorID != event.CounterpartyID {
				return fulfillment.ErrForbidden
			}
		}
		if len(value.Shipments) > 0 {
			return fulfillment.ErrForbidden
		}
		if target == 4 {
			if err := service.collectCOD(ctx, value, event); err != nil {
				return err
			}
		}
		current := productStep(value.Status)
		if current < 0 {
			return fulfillment.ErrInvalidTransition
		}
		if current >= target {
			return nil
		}
		key := "delivery-sync-" + event.ID + "-" + string(value.Status)
		switch value.Status {
		case order.StatusReadyForHandover:
			_, _, err = service.products.Transition(scope, key, event.OrderID, value.Revision, order.StatusAssigned, "PLATFORM", "Rider accepted the delivery task")
		case order.StatusAssigned:
			_, _, err = service.products.Transition(scope, key, event.OrderID, value.Revision, order.StatusPickedUp, "RIDER", "Assigned rider confirmed pickup")
		case order.StatusPickedUp:
			_, _, err = service.products.Transition(scope, key, event.OrderID, value.Revision, order.StatusOutForDelivery, "RIDER", "Assigned rider is delivering the order")
		case order.StatusOutForDelivery:
			if uuid.Validate(event.PhotoAssetID) != nil {
				return order.ErrProofRequired
			}
			_, _, err = service.products.RecordPOD(scope, key, event.OrderID, value.Revision, order.Proof{PolicyVersion: "fulfillment-private-pod-v1", PhotoAssetID: event.PhotoAssetID})
		}
		if err != nil {
			return err
		}
	}
	return errors.New("delivery lifecycle did not converge")
}
func foodStep(status food.OrderStatus) int {
	switch status {
	case food.StatusReady:
		return 0
	case food.StatusRiderAssigned:
		return 1
	case food.StatusPickedUp:
		return 3
	case food.StatusDelivered:
		return 4
	}
	return -1
}
func (service *Service) applyFood(ctx context.Context, event fulfillment.DeliveryEvent) error {
	target := targetStep(event.Status)
	if target == 0 {
		return fulfillment.ErrInvalidRequest
	}
	actor := food.Actor{TenantID: event.TenantID, Country: event.Country, Subject: event.CustomerID, Roles: []string{"CUSTOMER"}}
	for step := 0; step < 4; step++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		value, err := service.food.Order(actor, event.OrderID)
		if err != nil {
			return err
		}
		owner, err := service.owner(ctx, event.TenantID, event.Country, value.RestaurantID)
		if err != nil || owner != event.CounterpartyID || value.CustomerID != event.CustomerID {
			return fulfillment.ErrForbidden
		}
		current := foodStep(value.Status)
		if current < 0 {
			return fulfillment.ErrInvalidTransition
		}
		if current >= target {
			return nil
		}
		next := food.StatusRiderAssigned
		if value.Status == food.StatusRiderAssigned {
			next = food.StatusPickedUp
		}
		if value.Status == food.StatusPickedUp {
			if uuid.Validate(event.PhotoAssetID) != nil {
				return order.ErrProofRequired
			}
			next = food.StatusDelivered
		}
		dispatcher := food.Actor{TenantID: event.TenantID, Country: event.Country, Subject: event.RiderID, Roles: []string{"DISPATCH"}}
		_, _, err = service.food.DispatchTransition(dispatcher, "delivery-sync-"+event.ID+"-"+string(value.Status), event.OrderID, value.Revision, next)
		if err != nil {
			return err
		}
	}
	return errors.New("food lifecycle did not converge")
}
