package ownerauthority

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

	"github.com/google/uuid"
)

func TestHTTPHostedOwnerBridgeScopeIdempotencyAndHostBoundary(t *testing.T) {
	scope := Scope{TenantID: uuid.NewString(), Country: "IN", Subject: uuid.NewString()}
	id := uuid.NewString()
	now := time.Now().UTC()
	hosted := "https://verify.example.test/identity/session"
	responseMode := "good"
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls++
		if request.Header.Get("Authorization") != "Bearer owner-provider-test-token" || request.Method != http.MethodPost {
			t.Error("missing bridge authorization")
		}
		var input map[string]string
		if err := json.NewDecoder(request.Body).Decode(&input); err != nil {
			t.Error(err)
		}
		if input["tenant_id"] != scope.TenantID || input["country"] != scope.Country || input["subject_id"] != scope.Subject || input["session_id"] != id {
			t.Errorf("scope not forwarded: %#v", input)
		}
		if request.URL.Path == "/v1/owner-verifications" {
			if request.Header.Get("Idempotency-Key") != id || input["legal_name"] != "Asha Example" || input["return_url"] != "https://app.example.test/app/homes/verification" {
				t.Errorf("create handoff: %#v", input)
			}
		} else if request.URL.Path != "/v1/owner-verifications/resolve" || input["provider_id"] != "provider_001" {
			t.Errorf("unexpected status lookup: %s %#v", request.URL.Path, input)
		}
		writer.Header().Set("Content-Type", "application/json")
		if responseMode == "oversize" {
			_, _ = writer.Write([]byte(`{"status":"PENDING"}` + strings.Repeat(" ", 16*1024)))
			return
		}
		result := Result{SessionID: id, TenantID: scope.TenantID, Country: scope.Country, SubjectID: scope.Subject, ProviderID: "provider_001", Status: "PENDING", ContinueURL: hosted, ExpiresAt: now.Add(30 * time.Minute)}
		if responseMode == "unknown" {
			_ = json.NewEncoder(writer).Encode(map[string]any{"provider_id": "provider_001", "raw_national_identity": "must never be accepted"})
			return
		}
		_ = json.NewEncoder(writer).Encode(result)
	}))
	defer server.Close()
	base, _ := url.Parse(server.URL)
	config := HTTPProviderConfig{BaseURL: base, Token: "owner-provider-test-token", ReturnURL: "https://app.example.test/app/homes/verification", HostedHosts: []string{"verify.example.test"}, Timeout: time.Second, Development: true}
	provider, err := NewHTTPProvider(config)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := provider.Start(context.Background(), scope, id, "Asha Example")
	if err != nil || pending.ContinueURL != hosted {
		t.Fatalf("pending bridge: %+v %v", pending, err)
	}
	if _, err := provider.Status(context.Background(), scope, id, "provider_001"); err != nil {
		t.Fatal(err)
	}
	hosted = "https://verify.example.test.attacker.invalid/session"
	if _, err := provider.Status(context.Background(), scope, id, "provider_001"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unallowlisted hosted destination: %v", err)
	}
	hosted = "https://verify.example.test/session#credential"
	if _, err := provider.Status(context.Background(), scope, id, "provider_001"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("fragment capability accepted: %v", err)
	}
	hosted = "https://verify.example.test/session"
	for _, mode := range []string{"unknown", "oversize"} {
		responseMode = mode
		if _, err := provider.Status(context.Background(), scope, id, "provider_001"); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("unbounded/untyped response mode=%s err=%v", mode, err)
		}
	}
	if calls != 6 {
		t.Fatalf("unexpected bridge calls: %d", calls)
	}
	config.Development = false
	if _, err := NewHTTPProvider(config); !errors.Is(err, ErrInvalid) {
		t.Fatal("production allowed cleartext bridge")
	}
	config.Development = true
	config.HostedHosts = []string{"*.example.test"}
	if _, err := NewHTTPProvider(config); !errors.Is(err, ErrInvalid) {
		t.Fatal("wildcard hosted allowlist accepted")
	}
}

func TestHTTPHostedOwnerNeverFollowsRedirects(t *testing.T) {
	escaped := 0
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { escaped++ }))
	defer destination.Close()
	bridge := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, destination.URL, http.StatusTemporaryRedirect)
	}))
	defer bridge.Close()
	base, _ := url.Parse(bridge.URL)
	provider, err := NewHTTPProvider(HTTPProviderConfig{BaseURL: base, Token: "owner-provider-test-token", ReturnURL: "https://app.example.test/app/homes/verification", HostedHosts: []string{"verify.example.test"}, Timeout: time.Second, Development: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Status(context.Background(), Scope{TenantID: uuid.NewString(), Country: "IN", Subject: uuid.NewString()}, uuid.NewString(), "provider_001"); !errors.Is(err, ErrUnavailable) || escaped != 0 {
		t.Fatalf("redirect leaked provider credential: calls=%d err=%v", escaped, err)
	}
}
