package fulfillment

import (
	"errors"
	"testing"
)

func TestRiderLocationIsLimitedToActiveDeliveryParties(t *testing.T) {
	service, now := fulfillmentFixture(t)
	admin := fulfillmentActor("ops-admin-privacy", "OPS_ADMIN", true)
	rider := approvedRiderFixture(t, service, "rider-privacy-001")
	if _, _, err := service.StartDuty(rider, "duty-location-privacy-001", "600001"); err != nil {
		t.Fatal(err)
	}
	seed := fulfillmentTaskSeed("task-location-privacy-001", "order-location-privacy-001")
	task, err := service.SeedTask(admin, seed)
	if err != nil {
		t.Fatal(err)
	}
	task, _, err = service.OfferTask(admin, "offer-location-privacy-01", task.ID, task.Revision)
	if err != nil {
		t.Fatal(err)
	}
	task, _, err = service.AcceptOffer(rider, "accept-location-privacy-1", task.ID, task.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = service.UpdateLocation(rider, "location-privacy-update1", LocationUpdate{Sequence: 1, Point: seed.Pickup.Point, AccuracyM: 8, CapturedAt: *now}); err != nil {
		t.Fatal(err)
	}
	customer := fulfillmentActor(seed.CustomerID, "CUSTOMER", false)
	vendor := fulfillmentActor(seed.CounterpartyID, "RESTAURANT_VENDOR", false)
	for _, actor := range []Actor{customer, vendor, admin} {
		if _, err = service.Location(actor, rider.Subject); err != nil {
			t.Fatalf("authorized tracking: %v", err)
		}
	}
	for _, actor := range []Actor{fulfillmentActor("unrelated-customer", "CUSTOMER", false), fulfillmentActor(seed.CustomerID, "RESTAURANT_VENDOR", false), fulfillmentActor(seed.CounterpartyID, "CUSTOMER", false)} {
		if _, err = service.Location(actor, rider.Subject); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unrelated tracking: %v", err)
		}
	}
	task, _, err = service.MarkPickedUp(rider, "pickup-location-privacy1", task.ID, task.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = service.CompleteDelivery(rider, "deliver-location-privacy1", task.ID, task.Revision, CompletionRequest{OTP: seed.DeliveryOTP, BlurredPhotoAssetID: "asset-blurred-privacy-001"}); err != nil {
		t.Fatal(err)
	}
	if _, err = service.Location(customer, rider.Subject); !errors.Is(err, ErrNotFound) {
		t.Fatalf("tracking continued after delivery: %v", err)
	}
}
