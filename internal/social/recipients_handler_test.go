package social

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/gateway"
)

func TestRecipientHTTPMinimalSearchPrivacyAndStrictQuery(t *testing.T) {
	s, _, _ := recipientFixture(t)
	h, err := NewHandler(s)
	if err != nil {
		t.Fatal(err)
	}
	good := socialRequest(t, h, http.MethodGet, "/v1/social/message-recipients?q=public&limit=1", "", "customer-synthetic-001", "CUSTOMER", false, "", "")
	if good.Code != 200 || good.Header().Get("Cache-Control") != "no-store" || !strings.Contains(good.Body.String(), `"profile_id":"customer-public-001"`) || strings.Contains(good.Body.String(), `"bio"`) {
		t.Fatal(good.Code, good.Body.String())
	}
	hidden := socialRequest(t, h, http.MethodGet, "/v1/social/profiles/customer-private-001/messaging-entry", "", "customer-synthetic-001", "CUSTOMER", false, "", "")
	absent := socialRequest(t, h, http.MethodGet, "/v1/social/profiles/unknown-profile/messaging-entry", "", "customer-synthetic-001", "CUSTOMER", false, "", "")
	if hidden.Code != 404 || hidden.Body.String() != absent.Body.String() {
		t.Fatal("private and unknown recipients have different disclosure", hidden.Code, hidden.Body.String(), absent.Body.String())
	}
	for _, path := range []string{"/v1/social/message-recipients?q=public&q=private", "/v1/social/message-recipients?q=public&limit=31", "/v1/social/message-recipients?q=public&offset=0", "/v1/social/message-recipients?q=buyer%40example.test"} {
		r := socialRequest(t, h, http.MethodGet, path, "", "customer-synthetic-001", "CUSTOMER", false, "", "")
		if r.Code != 422 {
			t.Fatal(path, r.Code, r.Body.String())
		}
	}
	guest := socialRequest(t, h, http.MethodGet, "/v1/social/message-recipients?q=public", "", "guest-profile", "GUEST", false, "", "")
	if guest.Code != 403 {
		t.Fatal(guest.Code)
	}
}
func TestRecipientHTTPUsesExistingPrincipalRateLimitAndDoesNotFailOpen(t *testing.T) {
	s, _, viewer := recipientFixture(t)
	upstream, _ := NewHandler(s)
	cfg := gateway.DefaultConfig(nil)
	cfg.UpstreamHandler = upstream
	cfg.PrincipalLimiter, _ = gateway.NewMemoryLimiter(1, time.Minute, 10)
	verifier := recipientGatewayVerifier{gateway.Principal{Subject: viewer.Subject, TenantID: viewer.TenantID, Country: viewer.Country, Roles: viewer.Roles}}
	h, err := gateway.NewHandler(cfg, verifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	send := func(handler http.Handler) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/v1/social/message-recipients?q=public", nil)
		r.Header.Set("Authorization", "Bearer synthetic-recipient-gateway-token")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	if r := send(h); r.Code != 200 {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := send(h); r.Code != http.StatusTooManyRequests || r.Header().Get("Retry-After") == "" {
		t.Fatal("recipient endpoint bypassed principal rate limiter", r.Code, r.Body.String())
	}
	cfg.PrincipalLimiter = recipientFailedLimiter{}
	failed, err := gateway.NewHandler(cfg, verifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if r := send(failed); r.Code != http.StatusServiceUnavailable {
		t.Fatal("rate-limit outage failed open", r.Code, r.Body.String())
	}
}

type recipientGatewayVerifier struct{ principal gateway.Principal }

func (v recipientGatewayVerifier) Verify(context.Context, string) (gateway.Principal, error) {
	return v.principal, nil
}

type recipientFailedLimiter struct{}

func (recipientFailedLimiter) Allow(context.Context, string) (bool, time.Duration, error) {
	return false, 0, errors.New("rate authority unavailable")
}
