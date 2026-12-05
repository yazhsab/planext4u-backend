package fulfillment

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestLocationCaptureLifetimeAndExactReplay(t *testing.T) {
	service, now := fulfillmentFixture(t)
	rider := approvedRiderFixture(t, service, "rider-capture-001")
	if _, _, err := service.StartDuty(rider, "capture-duty-start-001", "600001"); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(90 * time.Second)
	admin := fulfillmentActor("ops-capture-001", "OPS_ADMIN", true)
	input := LocationUpdate{Sequence: 1, Point: Point{Latitude: 13.08, Longitude: 80.27}, AccuracyM: 8, CapturedAt: now.Add(-90 * time.Second)}
	first, replay, err := service.UpdateLocation(rider, "capture-update-first-001", input)
	if err != nil || replay || first.CapturedAt == nil || !first.CapturedAt.Equal(input.CapturedAt) || !first.UpdatedAt.Equal(*now) || !first.ExpiresAt.Equal(now.Add(30*time.Second)) {
		t.Fatalf("delayed sample: %+v replay=%t %v", first, replay, err)
	}
	// Caller mutation must not change the authoritative sample or its receipt.
	*first.CapturedAt = first.CapturedAt.Add(-time.Hour)
	first, _, err = service.UpdateLocation(rider, "capture-update-first-001", input)
	if err != nil || !first.CapturedAt.Equal(input.CapturedAt) {
		t.Fatalf("receipt mutated: %+v %v", first, err)
	}
	*now = now.Add(10 * time.Second)
	newer := input
	newer.Sequence = 2
	newer.CapturedAt = *now
	if _, _, err = service.UpdateLocation(rider, "capture-update-second-001", newer); err != nil {
		t.Fatal(err)
	}
	got, replay, err := service.UpdateLocation(rider, "capture-update-first-001", input)
	if err != nil || !replay || !reflect.DeepEqual(got, first) {
		t.Fatalf("replay changed sample: %+v want %+v replay=%t %v", got, first, replay, err)
	}
	old := newer
	old.Sequence = 3
	old.CapturedAt = now.Add(-time.Second)
	if _, _, err = service.UpdateLocation(rider, "capture-regression-001", old); !errors.Is(err, ErrLocationStale) {
		t.Fatalf("capture regression accepted: %v", err)
	}
	*now = now.Add(3 * time.Minute)
	if _, err = service.Location(admin, rider.Subject); !errors.Is(err, ErrLocationStale) {
		t.Fatalf("expired sample visible: %v", err)
	}
	got, replay, err = service.UpdateLocation(rider, "capture-update-first-001", input)
	if err != nil || !replay || !got.ExpiresAt.Equal(first.ExpiresAt) {
		t.Fatalf("retry renewed lifetime: %+v %t %v", got, replay, err)
	}
	old.Sequence = 4
	old.CapturedAt = now.Add(-3 * time.Minute)
	if _, _, err = service.UpdateLocation(rider, "capture-expired-001", old); !errors.Is(err, ErrLocationStale) {
		t.Fatalf("expired capture accepted: %v", err)
	}
	duty, err := service.Duty(rider)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = service.EndDuty(rider, "capture-duty-end-001", duty.Revision); err != nil {
		t.Fatal(err)
	}
	got, replay, err = service.UpdateLocation(rider, "capture-update-first-001", input)
	if err != nil || !replay || !reflect.DeepEqual(got, first) {
		t.Fatalf("ended duty changed original receipt: %+v %t %v", got, replay, err)
	}
}

func TestLocationWindowCapsFutureAndConfiguredTTL(t *testing.T) {
	now := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name           string
		capture        time.Time
		ttl, remaining time.Duration
		stale          bool
	}{
		{"future skew", now.Add(time.Minute), 2 * time.Minute, 2 * time.Minute, false},
		{"bounded long policy", now.Add(-14 * time.Minute), time.Hour, time.Minute, false},
		{"exact expiry", now.Add(-2 * time.Minute), 2 * time.Minute, 0, true},
		{"old capture", now.Add(-16 * time.Minute), time.Hour, 0, true},
		{"bad device clock", now.Add(3 * time.Minute), 2 * time.Minute, 0, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			captured, expires, err := locationWindow(now, test.capture, test.ttl)
			if test.stale {
				if !errors.Is(err, ErrLocationStale) {
					t.Fatalf("expected stale: %v", err)
				}
				return
			}
			if err != nil || !captured.Equal(test.capture) || !expires.Equal(now.Add(test.remaining)) {
				t.Fatalf("capture=%v expiry=%v %v", captured, expires, err)
			}
		})
	}
}

func TestShipmentTrackingUsesCaptureTimeAndExactParties(t *testing.T) {
	service, now := fulfillmentFixture(t)
	rider := approvedRiderFixture(t, service, "rider-shipment-capture-001")
	if _, _, err := service.StartDuty(rider, "shipment-capture-duty-001", "600001"); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Minute)
	admin := fulfillmentActor("ops-shipment-capture-001", "OPS_ADMIN", true)
	seed := fulfillmentTaskSeed("task-shipment-capture-001", "order-shipment-capture-001")
	seed.ShipmentID = "shipment-capture-001"
	seed.OrderType = "PRODUCT"
	task, err := service.SeedTask(admin, seed)
	if err != nil {
		t.Fatal(err)
	}
	task, _, err = service.OfferTask(admin, "shipment-capture-offer-001", task.ID, task.Revision)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = service.AcceptOffer(rider, "shipment-capture-accept-001", task.ID, task.Revision)
	if err != nil {
		t.Fatal(err)
	}
	captured := now.Add(-time.Minute)
	if _, _, err = service.UpdateLocation(rider, "shipment-capture-location-001", LocationUpdate{Sequence: 1, Point: seed.Pickup.Point, AccuracyM: 8, CapturedAt: captured}); err != nil {
		t.Fatal(err)
	}
	customer := fulfillmentActor(seed.CustomerID, "CUSTOMER", false)
	tracking, err := service.TrackShipment(customer, seed.OrderID, seed.ShipmentID)
	if err != nil || tracking.Location == nil || !tracking.Location.CapturedAt.Equal(captured) {
		t.Fatalf("tracking capture: %+v %v", tracking, err)
	}
	other := fulfillmentActor("other-shipment-customer", "CUSTOMER", false)
	if _, err = service.TrackShipment(other, seed.OrderID, seed.ShipmentID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("other customer tracking: %v", err)
	}
	wrongRole := fulfillmentActor(seed.CustomerID, "VENDOR", false)
	if _, err = service.TrackShipment(wrongRole, seed.OrderID, seed.ShipmentID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("customer identity acquired vendor tracking authority: %v", err)
	}
	conversation := service.conversations[service.conversationOrder[deliveryScopeKey(seed.OrderID, seed.ShipmentID)]]
	conversation.ParticipantIDs[2] = "former-assigned-rider"
	tracking, err = service.TrackShipment(customer, seed.OrderID, seed.ShipmentID)
	if err != nil || tracking.Location != nil {
		t.Fatalf("mismatched conversation exposed the assigned rider: %+v %v", tracking, err)
	}
	if _, err = service.Location(customer, rider.Subject); !errors.Is(err, ErrNotFound) {
		t.Fatalf("direct tracking accepted a mismatched rider conversation: %v", err)
	}
	conversation.ParticipantIDs[2] = rider.Subject
	*now = now.Add(time.Minute)
	tracking, err = service.TrackShipment(customer, seed.OrderID, seed.ShipmentID)
	if err != nil || tracking.Location != nil {
		t.Fatalf("expired GPS exposed: %+v %v", tracking, err)
	}
}

func TestOperationalLocationHidesRetainedPointAcrossDutyAndApprovalChanges(t *testing.T) {
	service, now := fulfillmentFixture(t)
	rider := approvedRiderFixture(t, service, "rider-duty-location-view")
	admin := fulfillmentActor("ops-duty-location-view", "OPS_ADMIN", true)
	oldDuty, _, err := service.StartDuty(rider, "location-view-old-duty", "600001")
	if err != nil {
		t.Fatal(err)
	}
	point := LocationUpdate{Sequence: 1, Point: Point{Latitude: 13.08, Longitude: 80.27}, AccuracyM: 8, CapturedAt: *now}
	if _, _, err = service.UpdateLocationForDuty(rider, "location-view-old-point", oldDuty.ID, point); err != nil {
		t.Fatal(err)
	}
	if _, err = service.Location(admin, rider.Subject); err != nil {
		t.Fatal(err)
	}
	if _, _, err = service.EndDuty(rider, "location-view-old-end", oldDuty.Revision); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Second)
	replacement, _, err := service.StartDuty(rider, "location-view-replacement", "600001")
	if err != nil {
		t.Fatal(err)
	}
	if retained := service.locations[rider.Subject]; retained.dutySessionID != oldDuty.ID || !retained.ExpiresAt.After(*now) {
		t.Fatal("fixture did not retain a fresh old-duty point")
	}
	if _, err = service.Location(admin, rider.Subject); !errors.Is(err, ErrNotFound) {
		t.Fatalf("replacement duty exposed retained location: %v", err)
	}
	dashboard, err := service.RegionalDashboard(admin, "region-chennai")
	if err != nil || dashboard.OnlineRiders != 1 || len(dashboard.LatestLocations) != 0 {
		t.Fatalf("replacement dashboard exposed retained location: %+v %v", dashboard, err)
	}
	point.Sequence, point.CapturedAt = 2, *now
	if _, _, err = service.UpdateLocationForDuty(rider, "location-view-current-point", replacement.ID, point); err != nil {
		t.Fatal(err)
	}
	if got, err := service.Location(admin, rider.Subject); err != nil || got.Sequence != 2 {
		t.Fatalf("replacement duty did not expose its own point: %+v %v", got, err)
	}
	service.riders[rider.Subject].Status = RiderSuspended
	if _, err = service.Location(admin, rider.Subject); !errors.Is(err, ErrNotFound) {
		t.Fatalf("suspended rider retained live location: %v", err)
	}
	dashboard, err = service.RegionalDashboard(admin, "region-chennai")
	if err != nil || dashboard.OnlineRiders != 0 || len(dashboard.LatestLocations) != 0 {
		t.Fatalf("suspended rider remained operational on the dashboard: %+v %v", dashboard, err)
	}
}
