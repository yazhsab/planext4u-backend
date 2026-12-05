package commercialgeo

import (
	"math"
	"testing"
	"time"
)

func TestDistanceAndExplicitCoordinateBoundaries(t *testing.T) {
	for _, c := range []Coordinates{{0, 0}, {-90000000, -180000000}, {90000000, 180000000}} {
		if !validCoordinates(c) {
			t.Fatal(c)
		}
	}
	for _, c := range []Coordinates{{90000001, 0}, {0, -180000001}} {
		if validCoordinates(c) {
			t.Fatal(c)
		}
	}
	if distance(Coordinates{}, Coordinates{}) != 0 {
		t.Fatal("coincident points")
	}
	if math.Abs(distance(Coordinates{0, 179999999}, Coordinates{0, -179999999})-0.22239016) > 0.00001 {
		t.Fatal("antimeridian distance")
	}
	if math.IsNaN(distance(Coordinates{}, Coordinates{0, 180000000})) {
		t.Fatal("antipodal roundoff")
	}
	for _, r := range []float64{2000, 5000, 10000} {
		// Integral microdegree granularity brackets every PRD boundary without
		// widening the radius by rounding the computed distance to metres.
		lon := int64(r / 6371008.8 * 180 / math.Pi * 1000000)
		if distance(Coordinates{}, Coordinates{0, lon}) > r || distance(Coordinates{}, Coordinates{0, lon + 1}) <= r {
			t.Fatalf("radius %v", r)
		}
	}
	for _, raw := range []string{`{}`, `{"coordinates":null}`, `{"coordinates":{"latitude_microdegrees":0}}`, `{"coordinates":{"latitude_microdegrees":0,"longitude_microdegrees":null}}`} {
		if coordinatesPresent([]byte(raw)) {
			t.Fatal(raw)
		}
	}
	if !coordinatesPresent([]byte(`{"coordinates":{"latitude_microdegrees":0,"longitude_microdegrees":0}}`)) {
		t.Fatal("zero coordinates must be explicit and valid")
	}
	if id("00000000-0000-0000-0000-000000000000") || id("A0000000-0000-0000-0000-000000000001") {
		t.Fatal("canonical nonzero IDs")
	}
	now := time.Now()
	if validUntil(now, now) || validUntil(now.Add(367*24*time.Hour), now) {
		t.Fatal("evidence expiry")
	}
}
