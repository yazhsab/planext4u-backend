package advertising

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func googleResponse(r *http.Request, code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}
}

func googleCredentials() OAuthCredentials {
	return OAuthCredentials{ClientID: "client.apps.googleusercontent.com", ClientSecret: "local-protocol-test-secret", RefreshToken: "local-protocol-test-refresh"}
}
func googleTokenBody() string {
	return `{"access_token":"protocol-test-bearer","token_type":"Bearer","expires_in":3600,"scope":"https://www.googleapis.com/auth/admob.report"}`
}
func googleAccountBody() string {
	return `{"name":"accounts/pub-1234567890123456","publisherId":"pub-1234567890123456","currencyCode":"INR","reportingTimeZone":"America/Los_Angeles"}`
}

func TestGoogleOAuthPublisherReportProtocolAndConcurrentTokenReuse(t *testing.T) {
	var refreshes, reports atomic.Int64
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" || r.URL.RawQuery != "" {
			t.Error("non-fixed HTTPS request")
		}
		switch r.URL.Host {
		case "oauth2.googleapis.com":
			refreshes.Add(1)
			body, _ := io.ReadAll(r.Body)
			form, _ := url.ParseQuery(string(body))
			if r.Method != http.MethodPost || r.URL.Path != "/token" || form.Get("grant_type") != "refresh_token" || form.Get("refresh_token") != googleCredentials().RefreshToken || r.Header.Get("Authorization") != "" {
				t.Error("invalid OAuth request")
			}
			return googleResponse(r, 200, googleTokenBody()), nil
		case "admob.googleapis.com":
			if r.Header.Get("Authorization") != "Bearer protocol-test-bearer" {
				t.Error("missing server OAuth authorization")
			}
			if r.URL.Path == "/v1/accounts/pub-1234567890123456" {
				if r.Method != http.MethodGet {
					t.Error("account identity must be independently read")
				}
				return googleResponse(r, 200, googleAccountBody()), nil
			}
			if r.Method != http.MethodPost || r.URL.Path != "/v1/accounts/pub-1234567890123456/networkReport:generate" {
				t.Error("unexpected Google endpoint")
			}
			var payload struct {
				Spec struct {
					Filters []struct {
						Dimension string `json:"dimension"`
						Matches   struct {
							Values []string `json:"values"`
						} `json:"matchesAny"`
					} `json:"dimensionFilters"`
					MaxRows int      `json:"maxReportRows"`
					Metrics []string `json:"metrics"`
				} `json:"reportSpec"`
			}
			if json.NewDecoder(r.Body).Decode(&payload) != nil || payload.Spec.MaxRows != maxReportRows || len(payload.Spec.Filters) != 3 || len(payload.Spec.Metrics) != 3 {
				t.Error("unbounded or unscoped report request")
			}
			want := map[string]string{"COUNTRY": "IN", "APP": exampleReportRequest().AppID, "PLATFORM": "Android"}
			for _, filter := range payload.Spec.Filters {
				if len(filter.Matches.Values) != 1 || filter.Matches.Values[0] != want[filter.Dimension] {
					t.Error("report filter lost authority scope")
				}
			}
			reports.Add(1)
			return googleResponse(r, 200, string(exampleReport())), nil
		default:
			t.Error("credentials sent outside Google origins")
			return nil, errors.New("unexpected host")
		}
	})
	c, err := NewGoogleClient(exampleReportRequest().PublisherID, googleCredentials(), transport)
	if err != nil {
		t.Fatal(err)
	}
	c.clock = func() time.Time { return time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC) }
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Go(func() {
			report, err := c.Report(context.Background(), exampleReportRequest())
			if err != nil || !report.Complete || report.RecognizedRevenue {
				t.Errorf("report: %+v %v", report, err)
			}
		})
	}
	wg.Wait()
	if refreshes.Load() != 1 || reports.Load() != 12 {
		t.Fatalf("unexpected refresh/report counts %d/%d", refreshes.Load(), reports.Load())
	}
}

func TestGoogleClientRejectsRedirectsAndNeverLeaksCredentials(t *testing.T) {
	for _, redirectAt := range []string{"oauth", "account", "report"} {
		t.Run(redirectAt, func(t *testing.T) {
			var calledOutside bool
			c, _ := NewGoogleClient(exampleReportRequest().PublisherID, googleCredentials(), roundTripFunc(func(r *http.Request) (*http.Response, error) {
				stage := "report"
				if r.URL.Host == "oauth2.googleapis.com" {
					stage = "oauth"
				} else if !strings.HasSuffix(r.URL.Path, ":generate") {
					stage = "account"
				}
				if r.URL.Host != "oauth2.googleapis.com" && r.URL.Host != "admob.googleapis.com" {
					calledOutside = true
				}
				if stage == redirectAt {
					response := googleResponse(r, 302, "")
					response.Header.Set("Location", "https://untrusted.example/token")
					return response, nil
				}
				if stage == "oauth" {
					return googleResponse(r, 200, googleTokenBody()), nil
				}
				return googleResponse(r, 200, googleAccountBody()), nil
			}))
			_, err := c.Report(context.Background(), exampleReportRequest())
			if !errors.Is(err, ErrProviderUnavailable) || calledOutside || strings.Contains(err.Error(), googleCredentials().ClientSecret) {
				t.Fatalf("redirect or secret exposure: %v", err)
			}
		})
	}
}

func TestGoogleClientRejectsForeignPublisherCurrencyIncompleteDayAndBadTokens(t *testing.T) {
	for _, tc := range []struct {
		name, token, account string
		request              ReportRequest
		invalid              bool
	}{
		{name: "foreign publisher", token: googleTokenBody(), account: strings.ReplaceAll(googleAccountBody(), "pub-1234567890123456", "pub-1111111111111111")},
		{name: "currency conversion", token: googleTokenBody(), account: strings.ReplaceAll(googleAccountBody(), "INR", "USD")},
		{name: "token wrong scope", token: strings.ReplaceAll(googleTokenBody(), "admob.report", "unrelated"), account: googleAccountBody()},
		{name: "token injection", token: `{"access_token":"secret\r\ninjected","token_type":"Bearer","expires_in":3600}`, account: googleAccountBody()},
		{name: "token expiry invalid", token: strings.ReplaceAll(googleTokenBody(), "3600", "0"), account: googleAccountBody()},
		{name: "incomplete current day", token: googleTokenBody(), account: googleAccountBody(), request: ReportRequest{PublisherID: exampleReportRequest().PublisherID, AppID: exampleReportRequest().AppID, Platform: "Android", Country: "IN", Currency: "INR", StartDate: "2026-11-04", EndDate: "2026-11-04"}, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calledReport := false
			c, _ := NewGoogleClient(exampleReportRequest().PublisherID, googleCredentials(), roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "oauth2.googleapis.com" {
					return googleResponse(r, 200, tc.token), nil
				}
				if strings.HasSuffix(r.URL.Path, ":generate") {
					calledReport = true
				}
				return googleResponse(r, 200, tc.account), nil
			}))
			c.clock = func() time.Time { return time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC) }
			r := tc.request
			if r.PublisherID == "" {
				r = exampleReportRequest()
			}
			_, err := c.Report(context.Background(), r)
			want := ErrProviderUnavailable
			if tc.invalid {
				want = ErrInvalid
			}
			if !errors.Is(err, want) || calledReport {
				t.Fatalf("invalid authority reached report: %v %t", err, calledReport)
			}
		})
	}
}

func TestGoogleClientUnauthorizedRefreshesOnNextAttemptAndBoundsBodies(t *testing.T) {
	var refreshes int
	c, _ := NewGoogleClient(exampleReportRequest().PublisherID, googleCredentials(), roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "oauth2.googleapis.com" {
			refreshes++
			return googleResponse(r, 200, googleTokenBody()), nil
		}
		return googleResponse(r, 401, `{"error":"not exposed"}`), nil
	}))
	for i := 0; i < 2; i++ {
		if _, err := c.Report(context.Background(), exampleReportRequest()); !errors.Is(err, ErrProviderUnavailable) {
			t.Fatal(err)
		}
	}
	if refreshes != 2 {
		t.Fatal("revoked token remained cached")
	}
	c, _ = NewGoogleClient(exampleReportRequest().PublisherID, googleCredentials(), roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return googleResponse(r, 200, strings.Repeat(" ", 64<<10)+"x"), nil
	}))
	if _, err := c.Report(context.Background(), exampleReportRequest()); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatal("oversized OAuth response accepted")
	}
	if _, err := NewGoogleClient("bad", googleCredentials(), nil); !errors.Is(err, ErrInvalid) {
		t.Fatal("bad publisher accepted")
	}
}
