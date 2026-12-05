package order

import (
	"errors"
	"testing"
)

type stagedOrderTestService interface {
	OrderService
	StagedOrders
}

func exerciseStagedCreation(t *testing.T, service stagedOrderTestService, scope Scope) {
	t.Helper()
	snapshot := mixedShipmentSnapshot()
	snapshot.PaymentMethod = "COD"
	key := "staged-cod-creation-command1"
	value, replayed, err := service.CreatePending(scope, key, snapshot)
	if err != nil || replayed || value.Status != StatusPendingPayment || len(value.Shipments) != 2 {
		t.Fatalf("COD vendor visibility escaped staging: %+v %v", value, err)
	}
	for _, shipment := range value.Shipments {
		if shipment.Status != StatusPendingPayment {
			t.Fatal("merchant shipment published before checkout process")
		}
	}
	if _, _, err := service.Create(scope, key, snapshot, false); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("staged command became a different creation mode: %v", err)
	}
	published, _, err := service.Transition(scope, "staged-publish-after-process1", value.ID, value.Revision, StatusPlaced, "PLATFORM", "Checkout process and stock are durable")
	if err != nil || published.Status != StatusPlaced {
		t.Fatalf("publish after durable checkout: %+v %v", published, err)
	}
	canonical, found, err := service.FindByCreationCommand(scope, key)
	if err != nil || !found || canonical.ID != value.ID || canonical.Revision != published.Revision || canonical.Status != StatusPlaced {
		t.Fatalf("command lookup returned stale creation receipt: %+v %v", canonical, err)
	}
	for _, shipment := range canonical.Shipments {
		if shipment.Status != StatusPlaced {
			t.Fatal("publication did not release merchant shipment")
		}
	}
	if receipt, replayed, err := service.CreatePending(scope, key, snapshot); err != nil || !replayed || receipt.Status != StatusPendingPayment || receipt.Revision != 1 {
		t.Fatalf("creation command stopped replaying exactly: %+v %v", receipt, err)
	}
	wrong := scope
	wrong.Country = "NG"
	if _, found, err := service.FindByCreationCommand(wrong, key); err != nil || found {
		t.Fatalf("creation lookup crossed country: %v", err)
	}
	if _, _, err := service.FindByCreationCommand(scope, "staged-publish-after-process1"); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("a mutation command was accepted as creation: %v", err)
	}
}
func TestStagedCODCreationPublishesOnlyAfterDurableProcess(t *testing.T) {
	service, _ := NewService(orderClock)
	exerciseStagedCreation(t, service, orderScope())
}
