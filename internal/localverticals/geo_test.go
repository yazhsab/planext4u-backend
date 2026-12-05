package localverticals

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func geoPtr(value float64) *float64 { return &value }
func TestHomeCoarseGridRadiusCannotRevealPrivateWithinCellPosition(t *testing.T) {
	center := approximateHomeLocation(13.0827, 80.2707)
	a := HomeListing{Latitude: center.CenterLatitude - 0.001, Longitude: center.CenterLongitude - 0.001}
	b := HomeListing{Latitude: center.CenterLatitude + 0.001, Longitude: center.CenterLongitude + 0.001}
	if approximateHomeLocation(a.Latitude, a.Longitude) != approximateHomeLocation(b.Latitude, b.Longitude) {
		t.Fatal("synthetic points must be in same public cell")
	}
	for lat := 12.5; lat < 13.6; lat += .013 {
		for lon := 79.7; lon < 80.8; lon += .017 {
			for _, radius := range []float64{10, 25, 50, 100, 200} {
				area, err := homeSearchArea(HomeSearch{CenterLatitude: geoPtr(lat), CenterLongitude: geoPtr(lon), RadiusKM: geoPtr(radius)})
				if err != nil {
					t.Fatal(err)
				}
				if inHomeSearchArea(a, area) != inHomeSearchArea(b, area) {
					t.Fatalf("private position affects public radius membership at %+v", area)
				}
			}
		}
	}
	encoded, _ := json.Marshal(publicHome(a))
	var wire map[string]any
	_ = json.Unmarshal(encoded, &wire)
	if wire["latitude"] != nil || wire["longitude"] != nil || wire["approximate_location"] == nil {
		t.Fatalf("public location shape: %s", encoded)
	}
}
func TestHomePublicGridBoundsPolesAndDateline(t *testing.T) {
	if approximateHomeLocation(0, 180) != approximateHomeLocation(0, -180) {
		t.Fatal("dateline uses inconsistent cells")
	}
	for _, lat := range []float64{-90, -89.999, -89.95, -85, -45, 0, 13.0827, 45, 85, 89.95, 89.999, 90} {
		for lon := -180.0; lon <= 180; lon += 7.31 {
			location := approximateHomeLocation(lat, lon)
			if !validGeoNumber(location.CenterLatitude, -90, 90) || !validGeoNumber(location.CenterLongitude, -180, 180) || location.PrecisionMeters != 8000 {
				t.Fatalf("invalid public grid: %+v", location)
			}
			exactPoint := HomeApproximateLocation{CenterLatitude: lat, CenterLongitude: lon}
			if distance := publicHomeDistanceKM(exactPoint, location); distance > 8 {
				t.Fatalf("coarse uncertainty bound exceeded: %.3f km at %.4f/%.4f -> %+v", distance, lat, lon, location)
			}
		}
	}
}
func TestHomeRadiusTupleRejectsPartialNonfiniteAndFinePrecision(t *testing.T) {
	for _, query := range []string{"center_latitude=13", "center_latitude=13&center_longitude=80", "center_latitude=13&center_longitude=80&radius_km=9.99", "center_latitude=13&center_longitude=80&radius_km=200.01", "center_latitude=NaN&center_longitude=80&radius_km=10", "center_latitude=13&center_longitude=Inf&radius_km=10", "center_latitude=91&center_longitude=80&radius_km=10", "center_latitude=13&center_latitude=14&center_longitude=80&radius_km=10", "radius_km="} {
		values, _ := url.ParseQuery(query)
		if _, _, _, err := parseHomeGeo(values); err == nil {
			t.Fatalf("invalid geo accepted: %s", query)
		}
	}
	if _, err := homeSearchArea(HomeSearch{CenterLatitude: geoPtr(0), CenterLongitude: geoPtr(0), RadiusKM: geoPtr(math.NaN())}); err == nil {
		t.Fatal("nonfinite direct radius accepted")
	}
}

func TestHomeHTTPFactsNeverDefaultMissingCoordinatesToZero(t *testing.T) {
	for _, body := range []string{`{"title":"Home facts"}`, `{"latitude":13}`, `{"latitude":null,"longitude":80}`, `{"latitude":13,"longitude":80,"status":"ACTIVE"}`} {
		request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		response := httptest.NewRecorder()
		var input HomeListingRequest
		if decodeHomeJSON(response, request, &input) {
			t.Fatalf("missing or overridden coordinates accepted: %s", body)
		}
	}
	request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"latitude":0,"longitude":0}`))
	response := httptest.NewRecorder()
	var input HomeListingRequest
	if !decodeHomeJSON(response, request, &input) || input.Latitude != 0 || input.Longitude != 0 {
		t.Fatal("explicit equator/prime-meridian coordinates rejected")
	}
}
