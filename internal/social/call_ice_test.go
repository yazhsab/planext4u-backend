package social

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

type fixtureICEProvider struct{}

func (fixtureICEProvider) Credentials(_ context.Context, input CallICERequest) (CallICEConfig, error) {
	return CallICEConfig{ICEServers: []CallICEServer{{URLs: []string{"turns:relay.fixture.invalid:5349?transport=tcp"}, Username: "ephemeral-fixture-user", Credential: "ephemeral-fixture-credential"}}, ExpiresAt: input.ExpiresAt, TransportPolicy: "relay"}, nil
}
func TestICEConfigRequiresFreshShortLivedTURNAndRelayPolicy(t *testing.T) {
	now := time.Now().UTC()
	valid := CallICEConfig{ICEServers: []CallICEServer{{URLs: []string{"turns:relay.example:5349?transport=tcp"}, Username: "user", Credential: "secret"}}, ExpiresAt: now.Add(time.Minute), TransportPolicy: "relay"}
	if !validCallICEConfig(valid, now, now.Add(2*time.Minute)) {
		t.Fatal("valid relay config denied")
	}
	for _, mutate := range []func(*CallICEConfig){func(v *CallICEConfig) { v.ExpiresAt = now }, func(v *CallICEConfig) { v.ExpiresAt = now.Add(6 * time.Minute) }, func(v *CallICEConfig) { v.TransportPolicy = "all" }, func(v *CallICEConfig) { v.ICEServers = []CallICEServer{{URLs: []string{"stun:stun.example:3478"}}} }, func(v *CallICEConfig) { v.ICEServers = []CallICEServer{{URLs: []string{"turn:relay.example:3478"}}} }, func(v *CallICEConfig) {
		v.ICEServers = []CallICEServer{{URLs: []string{"https://evil.example"}, Username: "u", Credential: "p"}}
	}, func(v *CallICEConfig) {
		v.ICEServers = []CallICEServer{{URLs: []string{"turn:relay.example:3478?transport=udp&untrusted=x"}, Username: "u", Credential: "p"}}
	}} {
		other := valid
		mutate(&other)
		if validCallICEConfig(other, now, now.Add(2*time.Minute)) {
			t.Fatalf("unsafe config accepted: %+v", other)
		}
	}
}
func TestICEHTTPBridgeCredentialsScopeStrictJSONAndRedirectDenial(t *testing.T) {
	foreignCalls := 0
	foreign := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { foreignCalls++ }))
	defer foreign.Close()
	for _, mode := range []string{"valid", "unknown", "redirect"} {
		t.Run(mode, func(t *testing.T) {
			expires := time.Now().UTC().Add(time.Minute)
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path != "/v1/ice-credentials" || request.Header.Get("Authorization") != "Bearer fixture-ice-provider-token" {
					t.Error("missing authenticated bridge scope")
				}
				var input CallICERequest
				if json.NewDecoder(request.Body).Decode(&input) != nil || input.TenantID != "tenant" || input.Country != "IN" || input.CallID != "call" || input.SubjectID != "peer" || !input.ExpiresAt.Equal(expires) {
					t.Error("wrong bridge request")
				}
				if mode == "redirect" {
					http.Redirect(writer, request, foreign.URL, 302)
					return
				}
				if mode == "unknown" {
					_, _ = writer.Write([]byte(`{"ice_servers":[],"expires_at":"2026-11-03T00:00:00Z","unexpected_secret":"do-not-accept"}`))
					return
				}
				result, _ := fixtureICEProvider{}.Credentials(request.Context(), input)
				_ = json.NewEncoder(writer).Encode(result)
			}))
			defer server.Close()
			base, _ := url.Parse(server.URL)
			if _, err := NewHTTPCallICEProvider(base, "fixture-ice-provider-token", time.Second, false); !errors.Is(err, ErrInvalidRequest) {
				t.Fatal("production plain HTTP accepted")
			}
			provider, err := NewHTTPCallICEProvider(base, "fixture-ice-provider-token", time.Second, true)
			if err != nil {
				t.Fatal(err)
			}
			result, err := provider.Credentials(context.Background(), CallICERequest{TenantID: "tenant", Country: "IN", CallID: "call", SubjectID: "peer", ExpiresAt: expires})
			if (err == nil) != (mode == "valid") {
				t.Fatalf("mode=%s err=%v", mode, err)
			}
			if mode == "valid" && len(result.ICEServers) != 1 {
				t.Fatal("missing ephemeral ICE")
			}
		})
	}
	if foreignCalls != 0 {
		t.Fatal("ICE provider redirect leaked authorization")
	}
}
