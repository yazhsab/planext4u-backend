package bankverification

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

type HTTPProviderConfig struct {
	BaseURL          *url.URL
	Token, ReturnURL string
	HostedHosts      []string
	Timeout          time.Duration
	Development      bool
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
	if base == nil || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" || strings.Trim(base.Path, "/") != "" ||
		(base.Scheme != "https" && !(config.Development && base.Scheme == "http")) || len(config.Token) < 16 || strings.ContainsAny(config.Token, "\r\n") || len(config.Token) > 4096 || config.Timeout <= 0 || config.Timeout > 30*time.Second ||
		err != nil || callback.Scheme != "https" || callback.Host == "" || callback.User != nil || callback.Fragment != "" {
		return nil, ErrInvalid
	}
	hosts := map[string]bool{}
	for _, host := range config.HostedHosts {
		host = strings.ToLower(strings.TrimSpace(host))
		parsed, err := url.Parse("https://" + host)
		if err != nil || parsed.Host != host || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" || strings.Contains(host, "*") || host == "" {
			return nil, ErrInvalid
		}
		hosts[host] = true
	}
	if len(hosts) == 0 {
		return nil, ErrInvalid
	}
	copyURL := *base
	return &HTTPProvider{base: &copyURL, token: strings.TrimSpace(config.Token), returnURL: config.ReturnURL, hosts: hosts, client: &http.Client{Timeout: config.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}
func (provider *HTTPProvider) Start(ctx context.Context, id, country, role, name string) (Result, error) {
	payload, _ := json.Marshal(map[string]string{"client_reference": id, "country": country, "role": role, "holder_name": name, "return_url": provider.returnURL})
	return provider.call(ctx, http.MethodPost, "/v1/bank-verifications", payload, id)
}
func (provider *HTTPProvider) Status(ctx context.Context, id string) (Result, error) {
	return provider.call(ctx, http.MethodGet, "/v1/bank-verifications/"+url.PathEscape(id), nil, "")
}
func (provider *HTTPProvider) call(ctx context.Context, method, path string, payload []byte, key string) (Result, error) {
	target := *provider.base
	target.Path = path
	request, err := http.NewRequestWithContext(ctx, method, target.String(), bytes.NewReader(payload))
	if err != nil {
		return Result{}, ErrUnavailable
	}
	request.Header.Set("Authorization", "Bearer "+provider.token)
	request.Header.Set("Accept", "application/json")
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	response, err := provider.client.Do(request)
	if err != nil {
		return Result{}, ErrUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode != 200 && response.StatusCode != 201 {
		return Result{}, ErrUnavailable
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 16*1024))
	decoder.DisallowUnknownFields()
	var result Result
	if decoder.Decode(&result) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return Result{}, ErrUnavailable
	}
	if result.ContinueURL != "" {
		hosted, err := url.Parse(result.ContinueURL)
		if err != nil || hosted.Scheme != "https" || !provider.hosts[strings.ToLower(hosted.Host)] || hosted.User != nil || hosted.Fragment != "" {
			return Result{}, ErrUnavailable
		}
	}
	return result, nil
}
