package adminshell

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"golang.org/x/oauth2"
)

type oidcFixtureCode struct {
	challenge string
	claims    map[string]any
	wrongKey  bool
}

type oidcFixtureIssuer struct {
	*httptest.Server
	mu    sync.Mutex
	codes map[string]oidcFixtureCode
}

func newOIDCFixtureIssuer(t *testing.T) *oidcFixtureIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	fixture := &oidcFixtureIssuer{codes: map[string]oidcFixtureCode{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer": fixture.URL, "authorization_endpoint": fixture.URL + "/authorize",
			"token_endpoint": fixture.URL + "/token", "jwks_uri": fixture.URL + "/keys",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "fixture", "alg": "RS256", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		id, secret, basic := r.BasicAuth()
		if !basic || id != "test-admin" || secret != "test-secret" || r.ParseForm() != nil ||
			r.PostForm.Get("grant_type") != "authorization_code" ||
			r.PostForm.Get("redirect_uri") != "https://admin.planext4u.test"+AdminOIDCCallbackPath {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		code := r.PostForm.Get("code")
		fixture.mu.Lock()
		value, ok := fixture.codes[code]
		if ok && value.challenge == oauth2.S256ChallengeFromVerifier(r.PostForm.Get("code_verifier")) {
			delete(fixture.codes, code)
		} else {
			ok = false
		}
		fixture.mu.Unlock()
		if !ok {
			http.Error(w, "invalid grant", http.StatusBadRequest)
			return
		}
		header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"fixture"}`))
		payload, _ := json.Marshal(value.claims)
		message := header + "." + base64.RawURLEncoding.EncodeToString(payload)
		digest := sha256.Sum256([]byte(message))
		signer := key
		if value.wrongKey {
			signer = otherKey
		}
		signature, err := rsa.SignPKCS1v15(rand.Reader, signer, crypto.SHA256, digest[:])
		if err != nil {
			http.Error(w, "fixture signing failed", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"access_token": "fixture-access-token", "token_type": "Bearer", "expires_in": 300,
			"id_token": message + "." + base64.RawURLEncoding.EncodeToString(signature),
		})
	})
	fixture.Server = httptest.NewServer(mux)
	t.Cleanup(fixture.Close)
	return fixture
}

type oidcFixturePolicy struct {
	roles map[string][]string
}

func (p *oidcFixturePolicy) Evaluate(_ context.Context, _, country, _ string, fallback []string) (adminpolicy.Access, error) {
	roles, managed := p.roles[country]
	if !managed {
		roles = fallback
	}
	return adminpolicy.DefaultAccess(roles, managed), nil
}

func (*oidcFixturePolicy) Workspace(context.Context, string, string) (adminpolicy.Workspace, error) {
	return adminpolicy.Workspace{}, nil
}

func TestOIDCSignInVerifiesProviderAndCurrentAdministrativeRole(t *testing.T) {
	issuer := newOIDCFixtureIssuer(t)
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }
	const subject = "planext4u-fixture-operator"
	const subjectID = "36b9333a-a80b-4e4a-bbcd-03b86c948f93"
	const tenantID = "d72863da-da42-4a6b-8ae5-f6bbb320e414"
	for _, test := range []struct {
		name, issue, state string
		changeClaims       func(map[string]any)
		wrongKey           bool
		unassigned         bool
	}{
		{name: "valid flow"},
		{name: "invalid state", issue: "failed", state: "foreign-state"},
		{name: "invalid signature", issue: "failed", wrongKey: true},
		{name: "wrong nonce", issue: "failed", changeClaims: func(claims map[string]any) { claims["nonce"] = "different-nonce" }},
		{name: "wrong client", issue: "failed", changeClaims: func(claims map[string]any) { claims["aud"] = "unrelated-client" }},
		{name: "single-factor provider session", issue: "mfa", changeClaims: func(claims map[string]any) { claims["amr"] = []string{"otp"} }},
		{name: "stale provider authentication", issue: "mfa", changeClaims: func(claims map[string]any) { claims["auth_time"] = now.Add(-10 * time.Minute).Unix() }},
		{name: "unbound provider subject", issue: "denied", changeClaims: func(claims map[string]any) { claims["sub"] = "unbound" }},
		{name: "no assigned role", issue: "denied", unassigned: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			sessions, err := NewMemorySessionStore(clock)
			if err != nil {
				t.Fatal(err)
			}
			policy := &oidcFixturePolicy{roles: map[string][]string{"IN": {"COUNTRY_ADMIN"}}}
			if test.unassigned {
				delete(policy.roles, "IN")
			}
			handler, err := NewOIDCSignInHandler(t.Context(), OIDCSignInConfig{
				Issuer: issuer.URL, ClientID: "test-admin", ClientSecret: "test-secret",
				RedirectURI: "https://admin.planext4u.test" + AdminOIDCCallbackPath, AllowLoopbackHTTP: true,
				FlowKey: []byte(strings.Repeat("f", 32)), Clock: clock, SessionTTL: time.Hour,
				Subjects: []OIDCSubject{{Subject: subject, SubjectID: subjectID, TenantID: tenantID,
					DisplayName: "Fixture operator", Countries: []string{"NG", "IN"}}},
				Sessions: sessions, Policy: policy,
			})
			if err != nil {
				t.Fatal(err)
			}
			begin := httptest.NewRecorder()
			handler.ServeHTTP(begin, httptest.NewRequest(http.MethodGet, AdminOIDCLoginPath, nil))
			redirect, err := url.Parse(begin.Header().Get("Location"))
			if err != nil || begin.Code != http.StatusSeeOther {
				t.Fatalf("begin response = %d", begin.Code)
			}
			params := redirect.Query()
			if params.Get("code_challenge_method") != "S256" || params.Get("max_age") != "0" ||
				params.Get("state") == "" || params.Get("nonce") == "" || params.Get("response_type") != "code" {
				t.Fatalf("invalid authorization parameters: %v", params)
			}
			flowCookie := begin.Result().Cookies()[0]
			if flowCookie.Name != oidcFlowCookie || !flowCookie.HttpOnly || !flowCookie.Secure ||
				flowCookie.SameSite != http.SameSiteLaxMode || flowCookie.MaxAge != 300 {
				t.Fatal("invalid sign-in cookie")
			}
			claims := map[string]any{
				"iss": issuer.URL, "sub": subject, "aud": "test-admin", "nonce": params.Get("nonce"),
				"auth_time": now.Unix(), "iat": now.Unix(), "exp": now.Add(10 * time.Minute).Unix(),
				"amr": []string{"mfa"}, "roles": []string{"SUPER_ADMIN"},
			}
			if test.changeClaims != nil {
				test.changeClaims(claims)
			}
			code := uuid.NewString()
			issuer.mu.Lock()
			issuer.codes[code] = oidcFixtureCode{challenge: params.Get("code_challenge"), claims: claims, wrongKey: test.wrongKey}
			issuer.mu.Unlock()
			state := params.Get("state")
			if test.state != "" {
				state = test.state
			}
			r := httptest.NewRequest(http.MethodGet, AdminOIDCCallbackPath+"?"+url.Values{"state": {state}, "code": {code}}.Encode(), nil)
			r.AddCookie(flowCookie)
			result := httptest.NewRecorder()
			handler.ServeHTTP(result, r)
			want := "/"
			if test.issue != "" {
				want = "/login?issue=" + test.issue
			}
			if result.Code != http.StatusSeeOther || result.Header().Get("Location") != want {
				t.Fatalf("callback = %d %s, want 303 %s", result.Code, result.Header().Get("Location"), want)
			}
			cookies := result.Result().Cookies()
			if test.state != "" {
				if len(cookies) != 0 {
					t.Fatal("unrelated callback changed the active sign-in")
				}
				return
			}
			if len(cookies) == 0 || cookies[0].Name != oidcFlowCookie || cookies[0].MaxAge >= 0 {
				t.Fatal("callback did not clear sign-in cookie")
			}
			if test.issue != "" {
				if len(cookies) != 1 {
					t.Fatal("denied callback issued a session")
				}
				return
			}
			if len(cookies) != 2 || cookies[1].Name != sessionCookieName ||
				!cookies[1].Secure || !cookies[1].HttpOnly || cookies[1].SameSite != http.SameSiteStrictMode {
				t.Fatal("invalid administration session cookie")
			}
			request := httptest.NewRequest(http.MethodGet, "/admin/api/v1/session", nil)
			request.AddCookie(cookies[1])
			resolved, err := sessions.Resolve(request)
			if err != nil || resolved.Principal.SelectedCountry != "IN" || len(resolved.Principal.AllowedCountries) != 1 ||
				len(resolved.Principal.Roles) != 1 || resolved.Principal.Roles[0] != RoleCountryAdmin {
				t.Fatal("resolved session lacks the current country-scoped role")
			}
			bff := &Handler{sessions: sessions, policy: policy, clock: clock, requireMFA: true}
			if _, _, allowed := bff.authorize(httptest.NewRecorder(), request, CapabilityShellRead); !allowed {
				t.Fatal("live assignment should permit access")
			}
			delete(policy.roles, "IN")
			// A removed assignment must not inherit the role saved at sign-in.
			denied := httptest.NewRecorder()
			if _, _, allowed := bff.authorize(denied, request, CapabilityShellRead); allowed || denied.Code != http.StatusForbidden {
				t.Fatal("revoked assignment still permits access")
			}
			replay := httptest.NewRecorder()
			handler.ServeHTTP(replay, r)
			if replay.Header().Get("Location") != "/login?issue=failed" {
				t.Fatal("provider authorization code was accepted twice")
			}
		})
	}
}
