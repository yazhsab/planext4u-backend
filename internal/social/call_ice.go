package social

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type CallICEServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}
type CallICEConfig struct {
	ICEServers      []CallICEServer `json:"ice_servers"`
	ExpiresAt       time.Time       `json:"expires_at"`
	TransportPolicy string          `json:"transport_policy"`
}
type CallICERequest struct {
	TenantID  string    `json:"tenant_id"`
	Country   string    `json:"country"`
	CallID    string    `json:"call_id"`
	SubjectID string    `json:"subject_id"`
	ExpiresAt time.Time `json:"expires_at"`
}
type CallICEProvider interface {
	Credentials(context.Context, CallICERequest) (CallICEConfig, error)
}
type HTTPCallICEProvider struct {
	base   *url.URL
	token  string
	client *http.Client
}

func NewHTTPCallICEProvider(base *url.URL, token string, timeout time.Duration, development bool) (*HTTPCallICEProvider, error) {
	if base == nil || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" || strings.Trim(base.Path, "/") != "" || (base.Scheme != "https" && !(development && base.Scheme == "http")) || len(token) < 16 || len(token) > 4096 || strings.ContainsAny(token, "\r\n") || timeout <= 0 || timeout > 30*time.Second {
		return nil, ErrInvalidRequest
	}
	copyURL := *base
	return &HTTPCallICEProvider{base: &copyURL, token: strings.TrimSpace(token), client: &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}
func (provider *HTTPCallICEProvider) Credentials(ctx context.Context, input CallICERequest) (CallICEConfig, error) {
	payload, err := json.Marshal(input)
	if err != nil {
		return CallICEConfig{}, ErrCallRelayUnavailable
	}
	target := *provider.base
	target.Path = "/v1/ice-credentials"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(payload))
	if err != nil {
		return CallICEConfig{}, ErrCallRelayUnavailable
	}
	request.Header.Set("Authorization", "Bearer "+provider.token)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response, err := provider.client.Do(request)
	if err != nil {
		return CallICEConfig{}, ErrCallRelayUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode != 200 && response.StatusCode != 201 {
		return CallICEConfig{}, ErrCallRelayUnavailable
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 16*1024))
	decoder.DisallowUnknownFields()
	var result CallICEConfig
	if decoder.Decode(&result) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return CallICEConfig{}, ErrCallRelayUnavailable
	}
	return result, nil
}
func (service *PostgresService) SetCallICEProvider(provider CallICEProvider) {
	service.callICE = provider
}
func (service *PostgresService) CallICEConfig(actor Actor, id string) (CallICEConfig, error) {
	if service.callRelay == nil || service.callICE == nil {
		return CallICEConfig{}, ErrCallRelayUnavailable
	}
	if !postgresSocialActor(actor) || !validCustomer(actor) || !socialUUID(id) {
		return CallICEConfig{}, ErrInvalidRequest
	}
	ctx, cancel := socialContext()
	defer cancel()
	call, err := service.callForRelay(ctx, service.pool, actor, id, false)
	if err != nil {
		return CallICEConfig{}, err
	}
	if call.Status == "ENDED" {
		return CallICEConfig{}, ErrConflict
	}
	expires := service.Now().Add(5 * time.Minute)
	if call.ExpiresAt.Before(expires) {
		expires = call.ExpiresAt
	}
	result, err := service.callICE.Credentials(ctx, CallICERequest{TenantID: actor.TenantID, Country: actor.Country, CallID: id, SubjectID: actor.Subject, ExpiresAt: expires})
	if err != nil || !validCallICEConfig(result, service.Now(), expires) {
		return CallICEConfig{}, ErrCallRelayUnavailable
	}
	result.TransportPolicy = "relay"
	return result, nil
}
func validCallICEConfig(value CallICEConfig, now, maxExpiry time.Time) bool {
	if len(value.ICEServers) < 1 || len(value.ICEServers) > 8 || !value.ExpiresAt.After(now) || value.ExpiresAt.After(maxExpiry) || value.ExpiresAt.After(now.Add(5*time.Minute)) || (value.TransportPolicy != "" && value.TransportPolicy != "relay") {
		return false
	}
	turn := false
	for _, server := range value.ICEServers {
		if len(server.URLs) < 1 || len(server.URLs) > 8 || len(server.Username) > 1024 || len(server.Credential) > 1024 || strings.ContainsAny(server.Username+server.Credential, "\x00\r\n") || ((server.Username == "") != (server.Credential == "")) {
			return false
		}
		for _, raw := range server.URLs {
			if len(raw) > 512 {
				return false
			}
			parsed, err := url.Parse(raw)
			if err != nil || parsed.Fragment != "" || parsed.User != nil || parsed.Host != "" || parsed.Opaque == "" || !map[string]bool{"stun": true, "stuns": true, "turn": true, "turns": true}[parsed.Scheme] {
				return false
			}
			authority, err := url.Parse("https://" + parsed.Opaque)
			if err != nil || authority.Hostname() == "" || authority.User != nil || authority.Path != "" || authority.RawQuery != "" || authority.Fragment != "" {
				return false
			}
			if parsed.RawQuery != "" {
				query, err := url.ParseQuery(parsed.RawQuery)
				if err != nil || len(query) != 1 || len(query["transport"]) != 1 || (query.Get("transport") != "tcp" && query.Get("transport") != "udp") {
					return false
				}
			}
			if parsed.Scheme == "turn" || parsed.Scheme == "turns" {
				if server.Username == "" || server.Credential == "" {
					return false
				}
				turn = true
			}
		}
	}
	return turn
}
