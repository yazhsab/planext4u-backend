package deliverysync

import (
	"context"
	"errors"
	"github.com/yazhsab/planext4u-backend/internal/food"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"testing"
	"time"
)

const customer = "20000000-0000-4000-8000-000000000001"
const vendor = "30000000-0000-4000-8000-000000000001"

type productStub struct {
	readErr     error
	value       order.Order
	transitions int
	fail        bool
	proof       order.Proof
}

func (stub *productStub) Get(scope order.Scope, id string) (order.Order, error) {
	if stub.readErr != nil {
		return order.Order{}, stub.readErr
	}
	if scope.CustomerID != customer || id != stub.value.ID {
		return order.Order{}, order.ErrOrderNotFound
	}
	return stub.value, nil
}
func (stub *productStub) Transition(_ order.Scope, _ string, _ string, revision int64, next order.Status, actor, _ string) (order.Order, bool, error) {
	if stub.fail {
		stub.fail = false
		return order.Order{}, false, errors.New("transient database failure")
	}
	if revision != stub.value.Revision {
		return order.Order{}, false, order.ErrRevisionConflict
	}
	allowed := map[order.Status]order.Status{order.StatusReadyForHandover: order.StatusAssigned, order.StatusAssigned: order.StatusPickedUp, order.StatusPickedUp: order.StatusOutForDelivery}
	if allowed[stub.value.Status] != next {
		return order.Order{}, false, order.ErrInvalidTransition
	}
	if next == order.StatusAssigned && actor != "PLATFORM" {
		panic("assignment authority")
	}
	stub.value.Status = next
	stub.value.Revision++
	stub.transitions++
	return stub.value, false, nil
}
func (stub *productStub) RecordPOD(_ order.Scope, _ string, _ string, revision int64, proof order.Proof) (order.Order, bool, error) {
	if stub.value.Status != order.StatusOutForDelivery || stub.value.Revision != revision {
		return order.Order{}, false, order.ErrInvalidTransition
	}
	stub.proof = proof
	stub.value.Status = order.StatusDeliveredPendingConfirmation
	stub.value.Revision++
	stub.transitions++
	return stub.value, false, nil
}

type foodStub struct {
	value       food.Order
	transitions int
}

func (stub *foodStub) Order(actor food.Actor, id string) (food.Order, error) {
	if actor.Subject != customer || id != stub.value.ID {
		return food.Order{}, food.ErrNotFound
	}
	return stub.value, nil
}
func (stub *foodStub) DispatchTransition(_ food.Actor, _ string, _ string, revision int64, next food.OrderStatus) (food.Order, bool, error) {
	if revision != stub.value.Revision {
		return food.Order{}, false, food.ErrConflict
	}
	allowed := map[food.OrderStatus]food.OrderStatus{food.StatusReady: food.StatusRiderAssigned, food.StatusRiderAssigned: food.StatusPickedUp, food.StatusPickedUp: food.StatusDelivered}
	if allowed[stub.value.Status] != next {
		return food.Order{}, false, food.ErrInvalidTransition
	}
	stub.value.Status = next
	stub.value.Revision++
	stub.transitions++
	return stub.value, false, nil
}
func fixture(t *testing.T) (*Service, *productStub, *foodStub, fulfillment.DeliveryEvent) {
	t.Helper()
	id := "40000000-0000-4000-8000-000000000001"
	products := &productStub{value: order.Order{ID: id, Revision: 1, Status: order.StatusReadyForHandover, Snapshot: order.CheckoutSnapshot{Lines: []order.LineSnapshot{{VendorID: vendor}}, Total: order.Money{Currency: "INR"}, Address: order.AddressSnapshot{PostalCode: "600001"}}}}
	meals := &foodStub{value: food.Order{ID: id, CustomerID: customer, RestaurantID: "restaurant", Revision: 1, Status: food.StatusReady, Total: food.Money{Currency: "INR"}, PostalCode: "600001"}}
	service, err := New(products, meals, func(context.Context, string, string, string) (string, error) { return vendor, nil })
	if err != nil {
		t.Fatal(err)
	}
	event := fulfillment.DeliveryEvent{ID: "10000000-0000-4000-8000-000000000001", TenantID: "10000000-0000-4000-8000-000000000002", Country: "IN", TaskID: "10000000-0000-4000-8000-000000000003", Revision: 5, OrderID: id, OrderType: "PRODUCT", Status: "DELIVERED", CustomerID: customer, CounterpartyID: vendor, RiderID: "10000000-0000-4000-8000-000000000004", PhotoAssetID: "10000000-0000-4000-8000-000000000005", OccurredAt: time.Now().UTC()}
	return service, products, meals, event
}
func TestProductDeliveryConvergesAfterFailureAndReplaysWithoutDuplicateTransitions(t *testing.T) {
	service, products, _, event := fixture(t)
	products.fail = true
	if err := service.ApplyDelivery(t.Context(), event); err == nil {
		t.Fatal("failure not propagated")
	}
	if err := service.ApplyDelivery(t.Context(), event); err != nil {
		t.Fatal(err)
	}
	if products.value.Status != order.StatusDeliveredPendingConfirmation || products.proof.PhotoAssetID != event.PhotoAssetID || products.proof.OTPVerified || products.transitions != 4 {
		t.Fatalf("bad delivery: %+v", products)
	}
	if err := service.ApplyDelivery(t.Context(), event); err != nil || products.transitions != 4 {
		t.Fatalf("duplicate transition: %v", err)
	}
	// The customer still owns final confirmation; old pickup events cannot regress completion.
	products.value.Status = order.StatusCompleted
	event.Status = "PICKED_UP"
	if err := service.ApplyDelivery(t.Context(), event); err != nil || products.value.Status != order.StatusCompleted {
		t.Fatalf("completion regressed: %v", err)
	}
}
func TestFoodDeliveryConvergesAndPreservesSourceOwnership(t *testing.T) {
	service, _, meals, event := fixture(t)
	event.OrderType = "FOOD"
	if err := service.ApplyDelivery(t.Context(), event); err != nil || meals.value.Status != food.StatusDelivered || meals.transitions != 3 {
		t.Fatalf("food sync: %+v %v", meals, err)
	}
	if err := service.ApplyDelivery(t.Context(), event); err != nil || meals.transitions != 3 {
		t.Fatalf("duplicate food sync: %v", err)
	}
	event.CounterpartyID = "30000000-0000-4000-8000-000000000099"
	if err := service.ApplyDelivery(t.Context(), event); !errors.Is(err, fulfillment.ErrForbidden) {
		t.Fatalf("wrong restaurant owner: %v", err)
	}
}
func TestDispatchRejectsWrongOwnerCurrencyZoneAndUnreadySource(t *testing.T) {
	service, products, _, event := fixture(t)
	actor := fulfillment.Actor{TenantID: event.TenantID, Country: event.Country}
	seed := fulfillment.TaskSeed{OrderID: event.OrderID, OrderType: "PRODUCT", CustomerID: customer, CounterpartyID: vendor, ZoneID: "600001", Earning: fulfillment.Money{Currency: "INR"}}
	if err := service.ValidateDispatch(t.Context(), actor, seed); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*fulfillment.TaskSeed){func(v *fulfillment.TaskSeed) { v.CounterpartyID = "other" }, func(v *fulfillment.TaskSeed) { v.CustomerID = "other" }, func(v *fulfillment.TaskSeed) { v.Earning.Currency = "USD" }, func(v *fulfillment.TaskSeed) { v.ZoneID = "999999" }, func(v *fulfillment.TaskSeed) { v.OrderType = "SERVICE" }} {
		other := seed
		mutate(&other)
		if err := service.ValidateDispatch(t.Context(), actor, other); err == nil {
			t.Fatalf("unsafe dispatch accepted: %+v", other)
		}
	}
	products.value.Status = order.StatusCancelled
	if err := service.ValidateDispatch(t.Context(), actor, seed); err == nil {
		t.Fatal("cancelled order dispatched")
	}
}
func TestMalformedOrMissingDeliveryEvidenceCannotAdvanceToDelivered(t *testing.T) {
	service, products, _, event := fixture(t)
	event.PhotoAssetID = ""
	if err := service.ApplyDelivery(t.Context(), event); !errors.Is(err, order.ErrProofRequired) {
		t.Fatal(err)
	}
	if products.value.Status == order.StatusDeliveredPendingConfirmation {
		t.Fatal("delivery without evidence")
	}
	event.CustomerID = "50000000-0000-4000-8000-000000000099"
	if err := service.ApplyDelivery(t.Context(), event); err == nil {
		t.Fatal("different customer accepted")
	}
}

func TestDispatchSourceOutageIsRetryableRatherThanPermissionDenial(t *testing.T) {
	service, products, _, event := fixture(t)
	products.readErr = errors.New("private database connection details")
	err := service.ValidateDispatch(t.Context(), fulfillment.Actor{TenantID: event.TenantID, Country: event.Country}, fulfillment.TaskSeed{OrderID: event.OrderID, OrderType: "PRODUCT", CustomerID: customer, CounterpartyID: vendor, ZoneID: "600001", Earning: fulfillment.Money{Currency: "INR"}})
	if !errors.Is(err, fulfillment.ErrSourceUnavailable) {
		t.Fatalf("source error was not sanitized/retryable: %v", err)
	}
}
