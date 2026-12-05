package ownerauthority

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type HTTPProviderConfig struct {
	BaseURL     *url.URL
	Token       string
	ReturnURL   string
	HostedHosts []string
	Timeout     time.Duration
	Development bool
}
type HTTPProvider struct {
	base             *url.URL
	token, returnURL string
	hosts            map[string]bool
	client           *http.Client
}

func NewHTTPProvider(config HTTPProviderConfig) (*HTTPProvider, error) {
	base := config.BaseURL
	callback, err := url.Parse(config.ReturnURL)
	if base == nil || base.Host == "" || base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" || base.Opaque != "" || base.RawPath != "" || strings.Trim(base.Path, "/") != "" || (base.Scheme != "https" && !(config.Development && base.Scheme == "http")) || len(config.Token) < 16 || len(config.Token) > 4096 || strings.ContainsAny(config.Token, "\r\n\x00") || config.Timeout <= 0 || config.Timeout > 30*time.Second || err != nil || callback.Scheme != "https" || callback.Host == "" || callback.User != nil || callback.Fragment != "" || len(config.ReturnURL) > 2048 {
		return nil, ErrInvalid
	}
	hosts := map[string]bool{}
	for _, host := range config.HostedHosts {
		host = strings.ToLower(strings.TrimSpace(host))
		value, err := url.Parse("https://" + host)
		if err != nil || host == "" || value.Host != host || value.User != nil || value.Path != "" || value.RawQuery != "" || value.ForceQuery || value.Fragment != "" || strings.Contains(host, "*") {
			return nil, ErrInvalid
		}
		hosts[host] = true
	}
	if len(hosts) == 0 {
		return nil, ErrInvalid
	}
	copyURL := *base
	return &HTTPProvider{base: &copyURL, token: config.Token, returnURL: config.ReturnURL, hosts: hosts, client: &http.Client{Timeout: config.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}
func (provider *HTTPProvider) Start(ctx context.Context, scope Scope, id, name string) (Result, error) {
	payload, _ := json.Marshal(map[string]string{"session_id": id, "tenant_id": scope.TenantID, "country": scope.Country, "subject_id": scope.Subject, "legal_name": name, "return_url": provider.returnURL})
	return provider.call(ctx, "/v1/owner-verifications", payload, id)
}
func (provider *HTTPProvider) Status(ctx context.Context, scope Scope, id, providerID string) (Result, error) {
	payload, _ := json.Marshal(map[string]string{"session_id": id, "tenant_id": scope.TenantID, "country": scope.Country, "subject_id": scope.Subject, "provider_id": providerID})
	return provider.call(ctx, "/v1/owner-verifications/resolve", payload, "")
}
func (provider *HTTPProvider) call(ctx context.Context, path string, payload []byte, key string) (Result, error) {
	target := *provider.base
	target.Path = path
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(payload))
	if err != nil {
		return Result{}, ErrUnavailable
	}
	request.Header.Set("Authorization", "Bearer "+provider.token)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	response, err := provider.client.Do(request)
	if err != nil {
		return Result{}, ErrUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return Result{}, ErrNotFound
	}
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusCreated {
		return Result{}, ErrUnavailable
	}
	mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return Result{}, ErrUnavailable
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 16*1024+1))
	if err != nil || len(body) > 16*1024 {
		return Result{}, ErrUnavailable
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	var result Result
	if decoder.Decode(&result) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return Result{}, ErrUnavailable
	}
	if result.ContinueURL != "" {
		hosted, err := url.Parse(result.ContinueURL)
		if err != nil || hosted.Scheme != "https" || !provider.hosts[strings.ToLower(hosted.Host)] || hosted.User != nil || hosted.Fragment != "" || len(result.ContinueURL) > 4096 {
			return Result{}, ErrUnavailable
		}
	}
	return result, nil
}
