package gateway

import (
	"context"
	"github.com/yazhsab/planext4u-backend/internal/sessionauthority"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestExportCredentialDelegationUsesVerifiedTokenOnlyForExactPaths(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		allowed      bool
	}{{"POST", "/v1/me/data-export-jobs", true}, {"GET", "/v1/me/data-export-jobs", true}, {"POST", "/v1/me/data-export-jobs/11111111-1111-4111-8111-111111111111/resume", true}, {"GET", "/v1/export-sources/identity/authority", true}, {"GET", "/v1/export-sources/transaction/transaction.orders", true}, {"POST", "/v1/export-sources/transaction/transaction.orders", false}, {"GET", "/v1/export-sources/transaction/identity.profile", false}, {"GET", "/v1/export-sources/unknown/unknown.profile", false}, {"GET", "/v1/me", false}, {"POST", "/v1/me/data-export-jobs/../auth", false}, {"GET", "/v1/me/data-export-jobs%2f11111111-1111-4111-8111-111111111111", false}} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.path, nil)
			r.Header.Set("Authorization", "Bearer forged")
			out := http.Header{}
			forwardExportBearer(out, r)
			if out.Get("Authorization") != "" {
				t.Fatal("unverified token forwarded")
			}
			r = r.WithContext(context.WithValue(r.Context(), exportBearerKey, "verified"))
			forwardExportBearer(out, r)
			if (out.Get("Authorization") == "Bearer verified") != tc.allowed {
				t.Fatal(tc, out)
			}
		})
	}
}

func TestExportPathsUseOwnerAuthorityWithoutWeakeningOrdinaryRoleChecks(t *testing.T) {
	p := Principal{Subject: "retained-owner", TenantID: "tenant", SessionID: "session", Country: "IN", Roles: []string{"VENDOR"}}
	stub := &currentSessionStub{err: sessionauthority.ErrDenied}
	cfg := DefaultConfig(nil)
	cfg.RequireCurrentSession = true
	cfg.SessionAuthority = stub
	called := 0
	cfg.UpstreamHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called++
		if r.Header.Get("Authorization") != "Bearer synthetic-token" {
			t.Error("verified credential missing")
		}
		w.WriteHeader(200)
	})
	h, e := NewHandler(cfg, fixedVerifier{principal: p}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if e != nil {
		t.Fatal(e)
	}
	for _, tc := range []struct {
		path string
		want int
	}{{"/v1/me/data-export-jobs", 200}, {"/v1/export-sources/identity/authority", 200}, {"/v1/export-sources/transaction/transaction.orders", 200}, {"/v1/orders", 401}, {"/v1/me/data-export", 401}, {"/v1/export-sources/transaction/identity.profile", 401}} {
		r := httptest.NewRequest("GET", tc.path, nil)
		r.Header.Set("Authorization", "Bearer synthetic-token")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatal(tc.path, w.Code)
		}
	}
	if called != 3 || stub.calls != 3 {
		t.Fatal(called, stub.calls)
	}
}
