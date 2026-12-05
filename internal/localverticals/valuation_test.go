package localverticals

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type syntheticValuationProvider struct {
	now      func() time.Time
	fail     bool
	calls    int
	requests []ValuationRequest
	modify   func(*ValuationResult)
}

func (provider *syntheticValuationProvider) Estimate(_ context.Context, request ValuationRequest) (ValuationResult, error) {
	provider.calls++
	provider.requests = append(provider.requests, request)
	if provider.fail {
		return ValuationResult{}, errors.New("synthetic outage")
	}
	result := ValuationResult{TenantID: request.TenantID, Country: request.Country, ListingID: request.ListingID, FactsDigest: request.FactsDigest, Currency: request.Currency, ModelVersion: "market-model-synthetic-v1", AsOf: provider.now(), ExpiresAt: provider.now().Add(2 * time.Hour), SampleCount: 24, Confidence: "MEDIUM", PointAmountMinor: 12000000, LowerAmountMinor: 10000000, UpperAmountMinor: 14000000}
	if provider.modify != nil {
		provider.modify(&result)
	}
	return result, nil
}
func TestValuationFactsExcludeAskingPriceAndRequireActualPropertyEvidence(t *testing.T) {
	now := time.Now().UTC()
	home := HomeListing{ID: "listing-001", PropertyType: "HOUSE", Purpose: "SALE", Locality: "Chennai", Latitude: 13.1, Longitude: 80.2, AreaSqFt: 2000, Bedrooms: 3, Amenities: []string{"Garden", "Parking"}, Price: Money{AmountMinor: 100000000, Currency: "INR"}, tenantID: "tenant-001", country: "IN"}
	facts := valuationFacts(home)
	home.Price.AmountMinor = 999999999
	if changed := valuationFacts(home); changed.FactsDigest != facts.FactsDigest {
		t.Fatal("seller asking price changes valuation input")
	}
	encoded, _ := json.Marshal(facts)
	if strings.Contains(string(encoded), "amount_minor") || strings.Contains(string(encoded), "asking") {
		t.Fatalf("asking price sent to market provider: %s", encoded)
	}
	provider := &syntheticValuationProvider{now: func() time.Time { return now }}
	valid, _ := provider.Estimate(t.Context(), facts)
	for _, test := range []struct {
		name   string
		change func(*ValuationResult)
	}{{"country", func(v *ValuationResult) { v.Country = "NG" }}, {"facts", func(v *ValuationResult) { v.FactsDigest = "other" }}, {"currency", func(v *ValuationResult) { v.Currency = "NGN" }}, {"samples", func(v *ValuationResult) { v.SampleCount = 1 }}, {"stale", func(v *ValuationResult) { v.AsOf = now.Add(-25 * time.Hour) }}, {"future", func(v *ValuationResult) { v.AsOf = now.Add(time.Hour) }}, {"expired", func(v *ValuationResult) { v.ExpiresAt = now }}, {"bounds", func(v *ValuationResult) { v.LowerAmountMinor = v.PointAmountMinor + 1 }}, {"ttl", func(v *ValuationResult) { v.ExpiresAt = now.Add(25 * time.Hour) }}} {
		t.Run(test.name, func(t *testing.T) {
			result := valid
			test.change(&result)
			if _, err := validateMarketEstimate(facts, result, now); err == nil {
				t.Fatal("unverified market valuation accepted")
			}
		})
	}
	estimate, err := validateMarketEstimate(facts, valid, now)
	if err != nil || estimate.Amount == nil || estimate.Availability != "AVAILABLE" || estimate.Source != "MARKET_PROVIDER" || estimate.AsOf == nil {
		t.Fatalf("valid market result: %+v %v", estimate, err)
	}
}
func TestValuationHTTPBridgeAuthenticatesAndBindsPropertyFacts(t *testing.T) {
	now := time.Now().UTC()
	facts := valuationFacts(HomeListing{ID: "listing-001", PropertyType: "VILLA", Purpose: "SALE", Locality: "Adyar", AreaSqFt: 1800, Bedrooms: 3, Price: Money{Currency: "INR"}, tenantID: "tenant-001", country: "IN"})
	provider := &syntheticValuationProvider{now: func() time.Time { return now }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/home-valuations" || r.Header.Get("Authorization") != "Bearer synthetic-valuation-token" || r.Header.Get("Idempotency-Key") != facts.FactsDigest {
			t.Error("missing protected valuation scope")
		}
		var request ValuationRequest
		if json.NewDecoder(r.Body).Decode(&request) != nil || request.AreaSqFt != 1800 || request.Currency != "INR" {
			t.Error("invalid property facts")
		}
		result, _ := provider.Estimate(r.Context(), request)
		_ = json.NewEncoder(w).Encode(result)
	}))
	defer server.Close()
	base, _ := url.Parse(server.URL)
	bridge, err := NewHTTPValuationProvider(base, &http.Client{Timeout: time.Second}, "synthetic-valuation-token")
	if err != nil {
		t.Fatal(err)
	}
	result, err := bridge.Estimate(t.Context(), facts)
	if err != nil || result.FactsDigest != facts.FactsDigest {
		t.Fatalf("valuation bridge: %+v %v", result, err)
	}
}

func TestUnavailableValuationPreservesNullableLegacyKeyAndExplicitNewPayload(t *testing.T) {
	estimate := unavailableMarketEstimate("NOT_CONFIGURED", time.Now().UTC())
	home := HomeListing{ID: "home-001", Estimate: estimate}
	for _, value := range []any{home, publicHome(home)} {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		var wire map[string]any
		if err := json.Unmarshal(encoded, &wire); err != nil {
			t.Fatal(err)
		}
		if legacy, exists := wire["estimate"]; !exists || legacy != nil {
			t.Fatalf("unavailable legacy key must be null: %s", encoded)
		}
		status, ok := wire["valuation"].(map[string]any)
		if !ok || status["availability"] != "UNAVAILABLE" || status["amount"] != nil {
			t.Fatalf("unavailable explicit payload: %s", encoded)
		}
	}
	encoded, _ := json.Marshal(home)
	var restored HomeListing
	if err := json.Unmarshal(encoded, &restored); err != nil || restored.Estimate.Availability != "UNAVAILABLE" {
		t.Fatalf("idempotency receipt lost valuation: %+v %v", restored, err)
	}
}

type valuationRouteApplication struct {
	Application
	estimate HomeEstimate
}

func (app valuationRouteApplication) EstimateHome(Actor, string) (HomeEstimate, error) {
	return app.estimate, nil
}
func TestValuationRoutesKeepLegacyRequiredMoneyOrReturnExplicitUnavailable(t *testing.T) {
	app := valuationRouteApplication{estimate: unavailableMarketEstimate("NOT_CONFIGURED", time.Now().UTC())}
	handler, err := NewHandler(app)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"estimate", "valuation"} {
		request := httptest.NewRequest(http.MethodGet, "/v1/homes/listings/home-001/"+path, nil)
		request.Header.Set("X-Planext4u-Tenant", "tenant-001")
		request.Header.Set("X-Planext4u-Country", "IN")
		request.Header.Set("X-Planext4u-Subject", "buyer-001")
		request.Header.Set("X-Planext4u-Roles", "CUSTOMER")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if path == "estimate" && response.Code != http.StatusServiceUnavailable {
			t.Fatalf("legacy unavailable shape: %d %s", response.Code, response.Body)
		}
		if path == "valuation" && (response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"availability":"UNAVAILABLE"`)) {
			t.Fatalf("explicit valuation shape: %d %s", response.Code, response.Body)
		}
		if strings.Contains(response.Body.String(), `"amount_minor"`) {
			t.Fatal("unavailable endpoint invented money")
		}
	}
}
