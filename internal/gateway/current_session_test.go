package gateway

import (
	"context"
	"errors"
	"github.com/yazhsab/planext4u-backend/internal/sessionauthority"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type currentSessionStub struct {
	decision sessionauthority.Decision
	err      error
	calls    int
}

func (s *currentSessionStub) Check(context.Context, sessionauthority.Scope) (sessionauthority.Decision, error) {
	s.calls++
	return s.decision, s.err
}
func TestGatewayRequiresCurrentSessionBeforeTrustedForwarding(t *testing.T) {
	p := Principal{TenantID: "tenant-synthetic", Subject: "subject-synthetic", SessionID: "session-synthetic", Country: "IN", Roles: []string{"CUSTOMER", "VENDOR"}}
	scope := sessionauthority.Scope{TenantID: p.TenantID, SubjectID: p.Subject, SessionID: p.SessionID, Country: p.Country}
	for _, kind := range []string{"current", "denied", "outage", "expired", "wrongscope", "unclaimed", "unknownrole"} {
		t.Run(kind, func(t *testing.T) {
			stub := &currentSessionStub{decision: sessionauthority.Decision{Scope: scope, Allowed: true, Roles: []string{"CUSTOMER"}, ValidUntil: time.Now().Add(time.Second)}}
			switch kind {
			case "denied":
				stub.err = sessionauthority.ErrDenied
			case "outage":
				stub.err = errors.New("private DB unavailable")
			case "expired":
				stub.decision.ValidUntil = time.Now().Add(-time.Second)
			case "wrongscope":
				stub.decision.Scope.Country = "NG"
			case "unclaimed":
				stub.decision.Roles = []string{"RIDER"}
			case "unknownrole":
				stub.decision.Roles = []string{"SUPER_ADMIN"}
			}
			called := false
			cfg := DefaultConfig(nil)
			cfg.RequireCurrentSession = true
			cfg.SessionAuthority = stub
			cfg.UpstreamHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				if r.Header.Get("X-Planext4u-Roles") != "CUSTOMER" {
					t.Error("stale vendor role forwarded")
				}
				w.WriteHeader(200)
			})
			h, e := NewHandler(cfg, fixedVerifier{principal: p}, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if e != nil {
				t.Fatal(e)
			}
			r := httptest.NewRequest("GET", "/v1/orders", nil)
			r.Header.Set("Authorization", "Bearer synthetic-token")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			want := 503
			if kind == "current" {
				want = 200
			}
			if kind == "denied" || kind == "unclaimed" {
				want = 401
			}
			if w.Code != want || called != (kind == "current") || stub.calls != 1 {
				t.Fatal(kind, w.Code, called, stub.calls)
			}
		})
	}
	cfg := DefaultConfig(nil)
	cfg.RequireCurrentSession = true
	cfg.UpstreamHandler = http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	if _, e := NewHandler(cfg, fixedVerifier{principal: p}, slog.New(slog.NewTextHandler(io.Discard, nil))); !errors.Is(e, ErrInvalidConfiguration) {
		t.Fatal("required authority absent", e)
	}
}
