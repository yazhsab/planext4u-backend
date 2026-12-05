package bankverification

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestHostedProviderUsesServerCredentialsAndRejectsUnapprovedRedirects(t *testing.T) {
	for _, scenario := range []string{"valid", "foreign-host", "http", "redirect", "unknown-field"} {
		t.Run(scenario, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.Header.Get("Authorization") != "Bearer hosted-provider-test-secret" || request.Header.Get("Idempotency-Key") != "local-session" {
					t.Error("provider credentials or idempotency missing")
				}
				var input map[string]string
				if json.NewDecoder(request.Body).Decode(&input) != nil || input["client_reference"] != "local-session" || input["holder_name"] != "Local Vendor" {
					t.Error("invalid provider request")
				}
				if scenario == "redirect" {
					http.Redirect(writer, request, "https://untrusted.example/", 302)
					return
				}
				result := map[string]any{"id": "provider-session", "client_reference": "local-session", "status": "PENDING", "continue_url": "https://bank.example.test/continue", "expires_at": time.Now().UTC().Add(time.Minute), "name_matched": false}
				if scenario == "foreign-host" {
					result["continue_url"] = "https://bank.example.test.attacker.test/continue"
				}
				if scenario == "http" {
					result["continue_url"] = "http://bank.example.test/continue"
				}
				if scenario == "unknown-field" {
					result["account_number"] = "must-not-be-accepted"
				}
				_ = json.NewEncoder(writer).Encode(result)
			}))
			defer server.Close()
			base, _ := url.Parse(server.URL)
			provider, err := NewHTTPProvider(HTTPProviderConfig{BaseURL: base, Token: "hosted-provider-test-secret", ReturnURL: "https://planext4u.example/bank-return", HostedHosts: []string{"bank.example.test"}, Timeout: time.Second, Development: true})
			if err != nil {
				t.Fatal(err)
			}
			_, err = provider.Start(context.Background(), "local-session", "IN", "VENDOR", "Local Vendor")
			if (err == nil) != (scenario == "valid") {
				t.Fatalf("scenario=%s err=%v", scenario, err)
			}
		})
	}
}
