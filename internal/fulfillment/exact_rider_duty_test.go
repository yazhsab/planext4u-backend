package fulfillment

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"
)

type exactRiderDutyStore interface {
	SetRequireExactDuty(bool)
	StartDuty(Actor, string, string) (DutySession, bool, error)
	EndDuty(Actor, string, int64) (DutySession, bool, error)
	EndDutyForSession(Actor, string, string, int64) (DutySession, bool, error)
	Duty(Actor) (DutySession, error)
	UpdateLocation(Actor, string, LocationUpdate) (RiderLocation, bool, error)
	UpdateLocationForDuty(Actor, string, string, LocationUpdate) (RiderLocation, bool, error)
	RecoverOffline(Actor, []OfflineCommand) ([]OfflineResult, error)
}

func TestExactRiderDutyWritesAndHistoricReplay(t *testing.T) {
	service, now := fulfillmentFixture(t)
	rider := approvedRiderFixture(t, service, "rider-exact-duty")
	exerciseExactRiderDutyWrites(t, service, rider, now, 0, func(string, int64) {})
}

func exerciseExactRiderDutyWrites(t *testing.T, service exactRiderDutyStore, rider Actor, now *time.Time, priorSequence int64, checkPoint func(string, int64)) DutySession {
	t.Helper()
	start := func(key string) DutySession {
		t.Helper()
		duty, replay, err := service.StartDuty(rider, key, "600001")
		if err != nil || replay || duty.Status != "ACTIVE" || duty.Revision != 1 {
			t.Fatalf("start %s: %+v %t %v", key, duty, replay, err)
		}
		return duty
	}
	point := func(sequence int64) LocationUpdate {
		return LocationUpdate{Sequence: sequence, Point: Point{Latitude: 13.08, Longitude: 80.27}, AccuracyM: 9, CapturedAt: *now}
	}
	legacyDuty := start("exact-test-legacy-start")
	legacyInput := point(priorSequence + 1)
	legacy, replay, err := service.UpdateLocation(rider, "exact-test-legacy-gps", legacyInput)
	if err != nil || replay {
		t.Fatalf("legacy GPS: %+v %t %v", legacy, replay, err)
	}
	offline := OfflineCommand{DeviceSequence: 1, CommandID: "exact-test-legacy-offline", Kind: "LOCATION", Payload: map[string]any{
		"latitude": 13.08, "longitude": 80.27, "accuracy_m": 9.0, "captured_at": now.Format(time.RFC3339Nano),
	}}
	offlineResult, err := service.RecoverOffline(rider, []OfflineCommand{offline})
	if err != nil || len(offlineResult) != 1 || offlineResult[0].ResourceStatus != "LOCATION_UPDATED" {
		t.Fatalf("legacy offline GPS: %+v %v", offlineResult, err)
	}
	checkPoint(legacyDuty.ID, priorSequence+2)
	legacyEnd, replay, err := service.EndDuty(rider, "exact-test-legacy-end", legacyDuty.Revision)
	if err != nil || replay || legacyEnd.ID != legacyDuty.ID || legacyEnd.Status != "ENDED" {
		t.Fatalf("legacy end: %+v %t %v", legacyEnd, replay, err)
	}

	service.SetRequireExactDuty(true)
	*now = now.Add(time.Second)
	first := start("exact-test-bound-start")
	checkPoint(legacyDuty.ID, priorSequence+2)
	if replayValue, replay, err := service.UpdateLocation(rider, "exact-test-legacy-gps", legacyInput); err != nil || !replay || !sameDutyResponse(legacy, replayValue) {
		t.Fatalf("legacy GPS replay changed under strict mode: %+v %t %v", replayValue, replay, err)
	}
	if replayValue, replay, err := service.EndDuty(rider, "exact-test-legacy-end", legacyDuty.Revision); err != nil || !replay || !sameDutyResponse(legacyEnd, replayValue) {
		t.Fatalf("legacy end replay changed under strict mode: %+v %t %v", replayValue, replay, err)
	}
	if got, err := service.RecoverOffline(rider, []OfflineCommand{offline}); err != nil || !reflect.DeepEqual(got, offlineResult) {
		t.Fatalf("legacy offline replay changed under strict mode: %+v %v", got, err)
	}
	if _, _, err := service.UpdateLocation(rider, "exact-test-unbound-gps", point(priorSequence+3)); !errors.Is(err, ErrDutyRequired) {
		t.Fatalf("fresh unbound GPS: %v", err)
	}
	if _, _, err := service.EndDuty(rider, "exact-test-unbound-end", first.Revision); !errors.Is(err, ErrDutyRequired) {
		t.Fatalf("fresh unbound end: %v", err)
	}
	firstInput := point(priorSequence + 3)
	firstLocation, replay, err := service.UpdateLocationForDuty(rider, "exact-test-bound-gps", first.ID, firstInput)
	if err != nil || replay {
		t.Fatalf("bound GPS: %+v %t %v", firstLocation, replay, err)
	}
	checkPoint(first.ID, firstInput.Sequence)
	firstEnd, replay, err := service.EndDutyForSession(rider, "exact-test-bound-end", first.ID, first.Revision)
	if err != nil || replay || firstEnd.ID != first.ID || firstEnd.Status != "ENDED" {
		t.Fatalf("bound end: %+v %t %v", firstEnd, replay, err)
	}
	if _, _, err := service.UpdateLocationForDuty(rider, "exact-test-off-duty-gps", first.ID, point(priorSequence+4)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bound GPS without an active duty: %v", err)
	}
	*now = now.Add(time.Second)
	current := start("exact-test-next-start")
	checkPoint(first.ID, firstInput.Sequence)

	if _, _, err := service.EndDutyForSession(rider, "exact-test-late-end", first.ID, current.Revision); !errors.Is(err, ErrConflict) {
		t.Fatalf("late end could target same-revision next duty: %v", err)
	}
	if replayValue, replay, err := service.EndDutyForSession(rider, "exact-test-bound-end", first.ID, first.Revision); err != nil || !replay || !sameDutyResponse(firstEnd, replayValue) {
		t.Fatalf("bound end replay changed: %+v %t %v", replayValue, replay, err)
	}
	if _, _, err := service.EndDutyForSession(rider, "exact-test-bound-end", current.ID, current.Revision); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("changed end ID reused command key: %v", err)
	}
	if _, _, err := service.UpdateLocationForDuty(rider, "exact-test-late-gps", first.ID, point(priorSequence+4)); !errors.Is(err, ErrConflict) {
		t.Fatalf("late GPS accepted into next duty: %v", err)
	}
	if replayValue, replay, err := service.UpdateLocationForDuty(rider, "exact-test-bound-gps", first.ID, firstInput); err != nil || !replay || !sameDutyResponse(firstLocation, replayValue) {
		t.Fatalf("bound GPS replay changed: %+v %t %v", replayValue, replay, err)
	}
	if _, _, err := service.UpdateLocationForDuty(rider, "exact-test-bound-gps", current.ID, firstInput); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("changed GPS ID reused command key: %v", err)
	}
	tooEarly := point(priorSequence + 4)
	tooEarly.CapturedAt = current.StartedAt.Add(-time.Microsecond)
	if _, _, err := service.UpdateLocationForDuty(rider, "exact-test-pre-duty-gps", current.ID, tooEarly); !errors.Is(err, ErrLocationStale) {
		t.Fatalf("capture predating exact duty accepted: %v", err)
	}
	foreign := rider
	foreign.Country = "NG"
	if _, _, err := service.EndDutyForSession(foreign, "exact-test-foreign-end", current.ID, current.Revision); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign end accessed duty: %v", err)
	}
	if _, _, err := service.UpdateLocationForDuty(foreign, "exact-test-foreign-gps", current.ID, point(priorSequence+4)); !errors.Is(err, ErrForbidden) {
		t.Fatalf("foreign GPS accessed duty: %v", err)
	}
	if duty, err := service.Duty(rider); err != nil || duty.ID != current.ID || duty.Revision != current.Revision {
		t.Fatalf("wrong active duty after stale commands: %+v %v", duty, err)
	}
	if _, _, err := service.UpdateLocationForDuty(rider, "exact-test-current-gps", current.ID, point(priorSequence+4)); err != nil {
		t.Fatal(err)
	}
	checkPoint(current.ID, priorSequence+4)
	return current
}

func sameDutyResponse(first, second any) bool {
	a, errA := json.Marshal(first)
	b, errB := json.Marshal(second)
	return errA == nil && errB == nil && string(a) == string(b)
}
