package catalog

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type geocodeTransport func(*http.Request) (*http.Response, error)

func (transport geocodeTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

const syntheticGoogleKey = "AIzaSyntheticKeyForUnitTestsOnly00000000"
const syntheticGoogleResult = `{"place_id":"synthetic-chennai","formatted_address":"Chennai 600001, India","address_components":[{"long_name":"India","short_name":"IN","types":["country"]},{"long_name":"Chennai","types":["locality"]},{"long_name":"600001","types":["postal_code"]}],"geometry":{"location":{"lat":13.08,"lng":80.27}}}`

func TestGoogleGeocoderRestrictsCountryAndPreservesAttribution(t *testing.T) {
	t.Parallel()
	provider, err := NewGoogleGeocoder(syntheticGoogleKey)
	if err != nil {
		t.Fatal(err)
	}
	provider.client.Transport = geocodeTransport(func(request *http.Request) (*http.Response, error) {
		parameters := request.URL.Query()
		if request.URL.Scheme != "https" || request.URL.Host != "maps.googleapis.com" || request.URL.Path != "/maps/api/geocode/json" ||
			parameters.Get("components") != "country:IN" || parameters.Get("address") != "600001" || parameters.Get("key") != syntheticGoogleKey || parameters.Get("language") != "en" {
			t.Fatal("unexpected geocoding destination or parameters")
		}
		// Duplicate and foreign results must never leak into the selectable list.
		foreign := strings.Replace(syntheticGoogleResult, `"IN"`, `"US"`, 1)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"status":"OK","results":[` + foreign + `,` + syntheticGoogleResult + `,` + syntheticGoogleResult + `]}`)), Header: make(http.Header)}, nil
	})
	items, err := provider.Search(context.Background(), " 600001 ")
	if err != nil || len(items) != 1 {
		t.Fatalf("count=%d error=%v", len(items), err)
	}
	if items[0].Source != "GOOGLE_MAPS" || items[0].PostalCode != "600001" || items[0].Locality != "Chennai" || items[0].Latitude != 13.08 {
		t.Fatalf("unexpected candidate=%#v", items[0])
	}
}

func TestGoogleGeocoderFailsWithoutDisclosingCredentials(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, body string
		status     int
		network    bool
	}{
		{"quota", `{"status":"OVER_QUERY_LIMIT","error_message":"private provider message"}`, 200, false},
		{"denied", `{"status":"REQUEST_DENIED"}`, 200, false},
		{"malformed", `{`, 200, false},
		{"oversized", strings.Repeat("x", 256*1024+1), 200, false},
		{"redirect", "", 302, false},
		{"network", "", 0, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			provider, _ := NewGoogleGeocoder(syntheticGoogleKey)
			provider.client.Transport = geocodeTransport(func(request *http.Request) (*http.Response, error) {
				if test.network {
					return nil, errors.New(request.URL.String())
				}
				return &http.Response{StatusCode: test.status, Body: io.NopCloser(strings.NewReader(test.body)), Header: make(http.Header)}, nil
			})
			_, err := provider.Search(context.Background(), "600001")
			if !errors.Is(err, ErrGeocodingUnavailable) || strings.Contains(err.Error(), syntheticGoogleKey) || strings.Contains(err.Error(), "private provider message") {
				t.Fatal("provider failure was not sanitized")
			}
		})
	}
}

func TestGoogleGeocoderRejectsInvalidResultsAndQueries(t *testing.T) {
	t.Parallel()
	provider, _ := NewGoogleGeocoder(syntheticGoogleKey)
	calls := 0
	provider.client.Transport = geocodeTransport(func(request *http.Request) (*http.Response, error) {
		calls++
		if request.Context().Err() != nil {
			return nil, request.Context().Err()
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"status":"ZERO_RESULTS","results":[]}`))}, nil
	})
	for _, query := range []string{"a", strings.Repeat("a", 101), "Chennai\nIndia"} {
		if _, err := provider.Search(context.Background(), query); !errors.Is(err, ErrInvalidRequest) {
			t.Fatal("invalid query accepted")
		}
	}
	if calls != 0 {
		t.Fatal("invalid search reached provider")
	}
	if items, err := provider.Search(context.Background(), "600001"); err != nil || items == nil || len(items) != 0 {
		t.Fatal("zero results must be a non-nil empty list")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := provider.Search(ctx, "600001"); !errors.Is(err, ErrGeocodingUnavailable) {
		t.Fatal("cancellation did not fail safely")
	}
	if provider.client.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("redirects must be disabled")
	}
	for _, replacement := range []struct{ old, new string }{
		{`"lat":13.08`, `"lat":null`}, {`"lat":13.08`, `"lat":91`}, {`"600001"`, `"000001"`}, {`"synthetic-chennai"`, `""`},
	} {
		body := strings.Replace(syntheticGoogleResult, replacement.old, replacement.new, 1)
		provider.client.Transport = geocodeTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"status":"OK","results":[` + body + `]}`))}, nil
		})
		if items, err := provider.Search(context.Background(), "600001"); err != nil || len(items) != 0 {
			t.Fatal("invalid provider result accepted")
		}
	}
}

type unavailableGeocoder struct{}

func (unavailableGeocoder) Search(context.Context, string) ([]GeocodeCandidate, error) {
	return nil, ErrGeocodingUnavailable
}

func TestGeocodingHandlerReportsRetryableProviderOutage(t *testing.T) {
	t.Parallel()
	repository, _ := NewMemoryRepository(syntheticCategories(), syntheticItems())
	service, _ := NewService(repository, nil, time.Minute, time.Now)
	if err := service.UseGeocoder(unavailableGeocoder{}); err != nil {
		t.Fatal(err)
	}
	handler, _ := NewHandler(service)
	for _, test := range []struct {
		query  string
		status int
	}{{"600001", 503}, {"a", 422}} {
		request := httptest.NewRequest(http.MethodGet, "/v1/geocoding/search?q="+test.query, nil)
		request.Header.Set("X-Planext4u-Tenant", "tenant-synthetic")
		request.Header.Set("X-Planext4u-Country", "IN")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != test.status || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("response=%d %s", response.Code, response.Body.String())
		}
		if test.status == 503 && (!strings.Contains(response.Body.String(), `"retryable":true`) || !strings.Contains(response.Body.String(), "GEOCODING_UNAVAILABLE")) {
			t.Fatal("outage response is not retryable")
		}
	}
}
