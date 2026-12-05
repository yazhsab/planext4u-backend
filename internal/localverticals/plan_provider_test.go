package localverticals

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

type syntheticPlanProvider struct {
	mu      sync.Mutex
	now     func() time.Time
	results map[string]PlanProviderResult
	starts  int
	reads   int
}

func newSyntheticPlanProvider(now func() time.Time) *syntheticPlanProvider {
	return &syntheticPlanProvider{now: now, results: map[string]PlanProviderResult{}}
}
func (provider *syntheticPlanProvider) Start(_ context.Context, scope PlanScope, reference string) (PlanProviderResult, error) {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if previous, ok := provider.results["plan-"+reference]; ok {
		return previous, nil
	}
	provider.starts++
	currency := "INR"
	if scope.Country == "NG" {
		currency = "NGN"
	}
	value := PlanProviderResult{PlanScope: scope, ProviderID: "plan-" + reference, ClientReference: reference, Status: "PENDING", ContinueURL: "https://checkout.synthetic.example/pay", ExpiresAt: provider.now().Add(20 * time.Minute), Price: Money{AmountMinor: 49900, Currency: currency}, CatalogVersion: "synthetic-plan-catalog-v1"}
	provider.results[value.ProviderID] = value
	return value, nil
}
func (provider *syntheticPlanProvider) Status(_ context.Context, id string) (PlanProviderResult, error) {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	provider.reads++
	return provider.results[id], nil
}
func (provider *syntheticPlanProvider) change(id string, update func(*PlanProviderResult)) {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	value := provider.results[id]
	update(&value)
	provider.results[id] = value
}
func TestPlanProviderUsesProtectedCatalogAndHostedAllowlist(t *testing.T) {
	now := time.Now().UTC()
	scope := PlanScope{TenantID: "tenant-001", Country: "IN", OwnerID: "owner-001", ListingKind: "HOME", ListingID: "listing-001", Plan: "FEATURED"}
	for _, hosted := range []string{"https://checkout.example/pay?opaque=test", "https://attacker.example/pay", "http://checkout.example/pay", "https://checkout.example@attacker.example/pay"} {
		t.Run(hosted, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer synthetic-plan-provider-token" || r.Header.Get("Idempotency-Key") != "session-001" {
					t.Error("missing protected scoped provider auth")
				}
				var input map[string]any
				if json.NewDecoder(r.Body).Decode(&input) != nil || input["listing_id"] != scope.ListingID || input["client_reference"] != "session-001" {
					t.Error("provider input is not scoped")
				}
				if _, exists := input["price"]; exists {
					t.Error("client controls catalog price")
				}
				_ = json.NewEncoder(w).Encode(PlanProviderResult{PlanScope: scope, ProviderID: "provider-001", ClientReference: "session-001", Status: "PENDING", ContinueURL: hosted, ExpiresAt: now.Add(time.Minute), Price: Money{AmountMinor: 100, Currency: "INR"}, CatalogVersion: "test-v1"})
			}))
			defer server.Close()
			base, _ := url.Parse(server.URL)
			provider, err := NewHTTPPlanProvider(base, &http.Client{Timeout: time.Second}, "synthetic-plan-provider-token", []string{"checkout.example"})
			if err != nil {
				t.Fatal(err)
			}
			_, err = provider.Start(t.Context(), scope, "session-001")
			want := strings.HasPrefix(hosted, "https://checkout.example/pay")
			if (err == nil) != want {
				t.Fatalf("unsafe hosted URL accepted: %v", err)
			}
		})
	}
}
