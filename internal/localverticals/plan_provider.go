package localverticals

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var (
	ErrPlanUnavailable = errors.New("listing plan provider unavailable")
	ErrPlanUnverified  = errors.New("listing plan purchase is not verified")
)

type PlanRequest struct {
	ListingKind string `json:"listing_kind"`
	ListingID   string `json:"listing_id"`
	Plan        string `json:"plan"`
}
type PlanScope struct {
	TenantID    string `json:"tenant_id"`
	Country     string `json:"country"`
	OwnerID     string `json:"owner_id"`
	ListingKind string `json:"listing_kind"`
	ListingID   string `json:"listing_id"`
	Plan        string `json:"plan"`
}
type PlanProviderResult struct {
	PlanScope
	ProviderID      string     `json:"provider_session_id"`
	ClientReference string     `json:"client_reference"`
	Status          string     `json:"status"`
	ContinueURL     string     `json:"continue_url,omitempty"`
	ExpiresAt       time.Time  `json:"expires_at"`
	VerifiedUntil   *time.Time `json:"verified_until,omitempty"`
	Price           Money      `json:"price"`
	CatalogVersion  string     `json:"catalog_version"`
	PaymentStatus   string     `json:"payment_status,omitempty"`
}
type PlanProvider interface {
	Start(context.Context, PlanScope, string) (PlanProviderResult, error)
	Status(context.Context, string) (PlanProviderResult, error)
}
type HTTPPlanProvider struct {
	base        *url.URL
	client      *http.Client
	token       string
	hostedHosts map[string]bool
}

func NewHTTPPlanProvider(base *url.URL, client *http.Client, token string, hostedHosts []string) (PlanProvider, error) {
	if base == nil || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" || (base.Scheme != "https" && (base.Scheme != "http" || (base.Hostname() != "127.0.0.1" && base.Hostname() != "localhost"))) || client == nil || client.Timeout <= 0 || len(token) < 16 || len(token) > 4096 || strings.ContainsAny(token, "\r\n") {
		return nil, ErrInvalidRequest
	}
	hosts := map[string]bool{}
	for _, host := range hostedHosts {
		host = strings.ToLower(strings.TrimSpace(host))
		if host == "" || strings.ContainsAny(host, "/:@*?# ") {
			return nil, ErrInvalidRequest
		}
		hosts[host] = true
	}
	if len(hosts) == 0 {
		return nil, ErrInvalidRequest
	}
	endpoint := *base
	copyClient := *client
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &HTTPPlanProvider{base: &endpoint, client: &copyClient, token: token, hostedHosts: hosts}, nil
}
func (provider *HTTPPlanProvider) Start(ctx context.Context, scope PlanScope, reference string) (PlanProviderResult, error) {
	return provider.request(ctx, http.MethodPost, "/v1/listing-plan-sessions", struct {
		PlanScope
		ClientReference string `json:"client_reference"`
	}{scope, reference}, reference)
}
func (provider *HTTPPlanProvider) Status(ctx context.Context, id string) (PlanProviderResult, error) {
	if !safeID(id) || strings.Contains(id, "/") {
		return PlanProviderResult{}, ErrInvalidRequest
	}
	return provider.request(ctx, http.MethodGet, "/v1/listing-plan-sessions/"+url.PathEscape(id), nil, "")
}
func (provider *HTTPPlanProvider) request(ctx context.Context, method, path string, input any, key string) (PlanProviderResult, error) {
	var body io.Reader
	if input != nil {
		bytes, err := json.Marshal(input)
		if err != nil {
			return PlanProviderResult{}, ErrPlanUnavailable
		}
		bodyReader := bytesReader(bytes)
		body = bodyReader
	}
	target := *provider.base
	target.Path = strings.TrimRight(target.Path, "/") + path
	request, err := http.NewRequestWithContext(ctx, method, target.String(), body)
	if err != nil {
		return PlanProviderResult{}, ErrPlanUnavailable
	}
	request.Header.Set("Authorization", "Bearer "+provider.token)
	request.Header.Set("Content-Type", "application/json")
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	response, err := provider.client.Do(request)
	if err != nil {
		return PlanProviderResult{}, ErrPlanUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusCreated {
		return PlanProviderResult{}, ErrPlanUnavailable
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 16384))
	decoder.DisallowUnknownFields()
	var result PlanProviderResult
	if decoder.Decode(&result) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return PlanProviderResult{}, ErrPlanUnavailable
	}
	if result.ContinueURL != "" {
		hosted, err := url.Parse(result.ContinueURL)
		if err != nil || hosted.Scheme != "https" || hosted.Host == "" || hosted.User != nil || hosted.Fragment != "" || (hosted.Port() != "" && hosted.Port() != "443") || !provider.hostedHosts[strings.ToLower(hosted.Hostname())] {
			return PlanProviderResult{}, ErrPlanUnavailable
		}
	}
	return result, nil
}
func bytesReader(value []byte) io.Reader { return bytes.NewReader(value) }
