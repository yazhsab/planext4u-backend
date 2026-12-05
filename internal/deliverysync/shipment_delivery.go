package deliverysync

import (
	"context"

	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

type CODAuthority interface {
	Get(payment.Scope, string) (payment.Payment, error)
	RegisterCODAllocations(context.Context, payment.Scope, string, []payment.CODAllocationSpec) error
	SettleCODAllocation(context.Context, payment.Scope, string, string, payment.Money, bool) (payment.CODAllocation, error)
}

func (service *Service) SetCODAuthority(authority CODAuthority) { service.cod = authority }
func checkCashSeed(method string, amount order.Money, seed fulfillment.TaskSeed) error {
	if method == string(payment.MethodCOD) && amount.AmountMinor > 0 {
		if seed.CODAmount == nil || seed.CODAmount.AmountMinor != amount.AmountMinor || seed.CODAmount.Currency != amount.Currency {
			return fulfillment.ErrInvalidRequest
		}
		return nil
	}
	if seed.CODAmount != nil && seed.CODAmount.AmountMinor != 0 {
		return fulfillment.ErrInvalidRequest
	}
	return nil
}
func findShipment(value order.Order, id string) (order.Shipment, bool) {
	for _, shipment := range value.Shipments {
		if shipment.ID == id {
			return shipment, true
		}
	}
	return order.Shipment{}, false
}
func (service *Service) applyProductShipment(ctx context.Context, event fulfillment.DeliveryEvent) error {
	domain, ok := service.products.(order.ShipmentOrders)
	if !ok {
		return fulfillment.ErrSourceUnavailable
	}
	target := targetStep(event.Status)
	if target == 0 {
		return fulfillment.ErrInvalidRequest
	}
	scope := order.Scope{TenantID: event.TenantID, Country: event.Country, CustomerID: event.CustomerID}
	value, err := service.products.Get(scope, event.OrderID)
	if err != nil {
		return err
	}
	shipment, found := findShipment(value, event.ShipmentID)
	if !found || shipment.VendorID != event.CounterpartyID {
		return fulfillment.ErrForbidden
	}
	if productStep(shipment.Status) < 0 {
		return fulfillment.ErrInvalidTransition
	}
	if target == 4 {
		if event.PhotoAssetID == "" {
			return order.ErrProofRequired
		}
		if err := service.collectCOD(ctx, value, event); err != nil {
			return err
		}
	}
	for step := 0; step < 5; step++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		shipment, err := domain.GetShipment(scope, event.OrderID, event.ShipmentID)
		if err != nil {
			return err
		}
		if shipment.VendorID != event.CounterpartyID {
			return fulfillment.ErrForbidden
		}
		current := productStep(shipment.Status)
		if current < 0 {
			return fulfillment.ErrInvalidTransition
		}
		if current >= target {
			return nil
		}
		key := "delivery-sync-" + event.ID + "-" + string(shipment.Status)
		switch shipment.Status {
		case order.StatusReadyForHandover:
			_, _, err = domain.TransitionShipment(scope, key, event.OrderID, event.ShipmentID, shipment.Revision, order.StatusAssigned, "PLATFORM", "Rider accepted shipment")
		case order.StatusAssigned:
			_, _, err = domain.TransitionShipment(scope, key, event.OrderID, event.ShipmentID, shipment.Revision, order.StatusPickedUp, "RIDER", "Assigned rider confirmed pickup")
		case order.StatusPickedUp:
			_, _, err = domain.TransitionShipment(scope, key, event.OrderID, event.ShipmentID, shipment.Revision, order.StatusOutForDelivery, "RIDER", "Assigned rider is delivering shipment")
		case order.StatusOutForDelivery:
			_, _, err = domain.RecordShipmentPOD(scope, key, event.OrderID, event.ShipmentID, shipment.Revision, order.Proof{PolicyVersion: "fulfillment-private-pod-v1", PhotoAssetID: event.PhotoAssetID})
		}
		if err != nil {
			return err
		}
	}
	return fulfillment.ErrInvalidTransition
}
func (service *Service) collectCOD(ctx context.Context, value order.Order, event fulfillment.DeliveryEvent) error {
	if value.Snapshot.PaymentMethod != string(payment.MethodCOD) {
		if event.CashCollected {
			return fulfillment.ErrInvalidRequest
		}
		return nil
	}
	specs := []payment.CODAllocationSpec{}
	due := value.Snapshot.Total
	allocationID := value.ID
	if len(value.Shipments) > 0 {
		for _, shipment := range value.Shipments {
			specs = append(specs, payment.CODAllocationSpec{ID: shipment.ID, Amount: payment.Money{AmountMinor: shipment.AmountDue.AmountMinor, Currency: shipment.AmountDue.Currency}})
		}
		shipment, found := findShipment(value, event.ShipmentID)
		if !found {
			return fulfillment.ErrForbidden
		}
		due = shipment.AmountDue
		allocationID = shipment.ID
	} else {
		specs = append(specs, payment.CODAllocationSpec{ID: allocationID, Amount: payment.Money{AmountMinor: due.AmountMinor, Currency: due.Currency}})
	}
	if (due.AmountMinor > 0) != event.CashCollected {
		return fulfillment.ErrInvalidRequest
	}
	if service.cod == nil {
		return fulfillment.ErrSourceUnavailable
	}
	scope := payment.Scope{TenantID: event.TenantID, Country: event.Country, CustomerID: event.CustomerID}
	valuePayment, err := service.cod.Get(scope, value.Snapshot.PaymentID)
	if err != nil {
		return err
	}
	if value.Snapshot.CheckoutReference != "" && valuePayment.OrderReference != value.Snapshot.CheckoutReference || valuePayment.Method != payment.MethodCOD || valuePayment.Amount.AmountMinor != value.Snapshot.Total.AmountMinor || valuePayment.Amount.Currency != value.Snapshot.Total.Currency {
		return payment.ErrReconciliation
	}
	if err := service.cod.RegisterCODAllocations(ctx, scope, value.Snapshot.PaymentID, specs); err != nil {
		return err
	}
	_, err = service.cod.SettleCODAllocation(ctx, scope, value.Snapshot.PaymentID, allocationID, payment.Money{AmountMinor: due.AmountMinor, Currency: due.Currency}, true)
	return err
}
