package advertising

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

var ErrProviderUnavailable = errors.New("advertising reporting provider unavailable")

// OAuthCredentials are server-only offline user-consent credentials. The AdMob
// API is not authenticated by a mobile app key or a service-account assumption.
type OAuthCredentials struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RefreshToken string `json:"refresh_token"`
}

type GoogleClient struct {
	publisher   string
	credentials OAuthCredentials
	http        *http.Client
	clock       func() time.Time
	mu          sync.Mutex
	token       string
	validUntil  time.Time
}

// NewGoogleClient uses only the fixed Google OAuth and AdMob HTTPS origins.
// Redirects are denied so bearer and refresh credentials cannot follow a redirect.
// An optional transport supports tracing and deterministic protocol tests.
func NewGoogleClient(publisher string, credentials OAuthCredentials, transport http.RoundTripper) (*GoogleClient, error) {
	if !publisherPattern.MatchString(publisher) || !credential(credentials.ClientID) || !credential(credentials.ClientSecret) || !credential(credentials.RefreshToken) {
		return nil, ErrInvalid
	}
	if transport == nil {
		transport = http.DefaultTransport
	}
	return &GoogleClient{publisher: publisher, credentials: credentials, clock: time.Now, http: &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func credential(value string) bool {
	if len(value) == 0 || len(value) > 4096 || strings.TrimSpace(value) != value {
		return false
	}
	for _, ch := range value {
		if ch <= 32 || ch == 127 {
			return false
		}
	}
	return true
}

func (c *GoogleClient) accessToken(ctx context.Context) (string, error) {
	if ctx.Err() != nil {
		return "", ErrProviderUnavailable
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && c.clock().Before(c.validUntil) {
		return c.token, nil
	}
	form := url.Values{"client_id": {c.credentials.ClientID}, "client_secret": {c.credentials.ClientSecret}, "refresh_token": {c.credentials.RefreshToken}, "grant_type": {"refresh_token"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://oauth2.googleapis.com/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", ErrProviderUnavailable
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	body, err := c.send(req, 64<<10)
	if err != nil {
		return "", err
	}
	var token struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		ExpiresIn   int64  `json:"expires_in"`
		Scope       string `json:"scope"`
	}
	if err := decodeJSON(body, &token, false); err != nil || !credential(token.AccessToken) || !strings.EqualFold(token.TokenType, "Bearer") || token.ExpiresIn < 1 || token.ExpiresIn > 86_400 {
		return "", ErrProviderUnavailable
	}
	if token.Scope != "" {
		permitted := false
		for _, scope := range strings.Fields(token.Scope) {
			if scope == "https://www.googleapis.com/auth/admob.readonly" || scope == "https://www.googleapis.com/auth/admob.report" {
				permitted = true
			}
		}
		if !permitted {
			return "", ErrProviderUnavailable
		}
	}
	c.token = token.AccessToken
	c.validUntil = c.clock().Add(time.Duration(token.ExpiresIn)*time.Second - 30*time.Second)
	return c.token, nil
}

func (c *GoogleClient) send(req *http.Request, limit int64) ([]byte, error) {
	req.Header.Set("Accept", "application/json")
	response, err := c.http.Do(req)
	if err != nil {
		return nil, ErrProviderUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized && req.Header.Get("Authorization") != "" {
		c.mu.Lock()
		if req.Header.Get("Authorization") == "Bearer "+c.token {
			c.token, c.validUntil = "", time.Time{}
		}
		c.mu.Unlock()
	}
	if response.StatusCode != http.StatusOK {
		return nil, ErrProviderUnavailable
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || int64(len(body)) > limit {
		return nil, ErrProviderUnavailable
	}
	return body, nil
}

func decodeJSON(body []byte, target any, strict bool) error {
	d := json.NewDecoder(bytes.NewReader(body))
	if strict {
		d.DisallowUnknownFields()
	}
	if err := d.Decode(target); err != nil {
		return ErrProviderUnavailable
	}
	if d.Decode(new(any)) != io.EOF {
		return ErrProviderUnavailable
	}
	return nil
}

// Report authenticates the configured publisher before requesting an exactly
// scoped, closed-day report. Estimates never become platform cash receipts.
func (c *GoogleClient) Report(ctx context.Context, requested ReportRequest) (ProviderReport, error) {
	start, end, err := requested.dates()
	if err != nil || requested.PublisherID != c.publisher {
		return ProviderReport{}, ErrInvalid
	}
	token, err := c.accessToken(ctx)
	if err != nil {
		return ProviderReport{}, err
	}
	accountRequest, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://admob.googleapis.com/v1/accounts/"+c.publisher, nil)
	if err != nil {
		return ProviderReport{}, ErrProviderUnavailable
	}
	accountRequest.Header.Set("Authorization", "Bearer "+token)
	accountBody, err := c.send(accountRequest, 64<<10)
	if err != nil {
		return ProviderReport{}, err
	}
	var account struct {
		Name      string `json:"name"`
		Publisher string `json:"publisherId"`
		Currency  string `json:"currencyCode"`
		TimeZone  string `json:"reportingTimeZone"`
	}
	if decodeJSON(accountBody, &account, false) != nil || account.Name != "accounts/"+c.publisher || account.Publisher != c.publisher || account.Currency != requested.Currency {
		return ProviderReport{}, ErrProviderUnavailable
	}
	zone, err := time.LoadLocation(account.TimeZone)
	if err != nil || account.TimeZone == "" {
		return ProviderReport{}, ErrProviderUnavailable
	}
	// A request for today's incomplete date must not appear as a complete report.
	now := c.clock().In(zone)
	if !end.Before(time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)) {
		return ProviderReport{}, ErrInvalid
	}
	type filter struct {
		Dimension string `json:"dimension"`
		Matches   struct {
			Values []string `json:"values"`
		} `json:"matchesAny"`
	}
	filters := make([]filter, 0, 3)
	for _, pair := range [][2]string{{"COUNTRY", requested.Country}, {"APP", requested.AppID}, {"PLATFORM", requested.Platform}} {
		f := filter{Dimension: pair[0]}
		f.Matches.Values = []string{pair[1]}
		filters = append(filters, f)
	}
	payload := struct {
		Spec struct {
			Dates        reportDateRange    `json:"dateRange"`
			Dimensions   []string           `json:"dimensions"`
			Metrics      []string           `json:"metrics"`
			Filters      []filter           `json:"dimensionFilters"`
			Localization reportLocalization `json:"localizationSettings"`
			MaxRows      int                `json:"maxReportRows"`
		} `json:"reportSpec"`
	}{}
	payload.Spec.Dates = reportDateRange{Start: dateValue(start), End: dateValue(end)}
	payload.Spec.Dimensions = []string{"DATE", "APP", "PLATFORM", "COUNTRY"}
	payload.Spec.Metrics = []string{"IMPRESSIONS", "CLICKS", "ESTIMATED_EARNINGS"}
	payload.Spec.Filters, payload.Spec.MaxRows = filters, maxReportRows
	payload.Spec.Localization = reportLocalization{Currency: requested.Currency, Language: "en-US"}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return ProviderReport{}, ErrInvalid
	}
	reportRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://admob.googleapis.com/v1/accounts/"+c.publisher+"/networkReport:generate", bytes.NewReader(encoded))
	if err != nil {
		return ProviderReport{}, ErrProviderUnavailable
	}
	reportRequest.Header.Set("Authorization", "Bearer "+token)
	reportRequest.Header.Set("Content-Type", "application/json")
	body, err := c.send(reportRequest, maxReportBytes)
	if err != nil {
		return ProviderReport{}, err
	}
	report, err := ParseNetworkReport(body, requested, account.TimeZone)
	if err != nil {
		return ProviderReport{}, ErrProviderUnavailable
	}
	return report, nil
}
