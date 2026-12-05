package adminshell

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/google/uuid"
	"golang.org/x/oauth2"
)

const (
	AdminOIDCLoginPath    = "/admin/api/v1/auth/login"
	AdminOIDCCallbackPath = "/admin/api/v1/auth/callback"
	oidcFlowCookie        = "__Host-p4u_admin_signin"
	oidcFlowLifetime      = 5 * time.Minute
	oidcLiveRoles         = "p4u-oidc-live-roles"
)

// OIDCSubject binds a provider subject to an existing administrator identity.
// Role grants are resolved through the current administrative policy.
type OIDCSubject struct {
	Subject     string   `json:"subject"`
	SubjectID   string   `json:"subject_id"`
	TenantID    string   `json:"tenant_id"`
	DisplayName string   `json:"display_name"`
	Countries   []string `json:"countries"`
}

type OIDCSignInConfig struct {
	Issuer, ClientID, ClientSecret, RedirectURI, MFAACR string
	AllowLoopbackHTTP                                   bool
	Subjects                                            []OIDCSubject
	FlowKey                                             []byte
	Sessions                                            interface {
		SessionIssuer
		SessionResolver
	}
	Policy     PolicyReader
	Clock      func() time.Time
	SessionTTL time.Duration
}

type oidcSignIn struct {
	config   OIDCSignInConfig
	subjects map[string]OIDCSubject
	oauth    oauth2.Config
	verifier *oidc.IDTokenVerifier
	client   *http.Client
	flowAEAD cipher.AEAD
}

type oidcFlow struct {
	SessionID, State, Nonce, Verifier, PreviousSession string
	IssuedAt                                           time.Time
}

func NewOIDCSignInHandler(ctx context.Context, config OIDCSignInConfig) (http.Handler, error) {
	redirect, ok := adminOIDCURL(config.RedirectURI, config.AllowLoopbackHTTP)
	if !ok || redirect.Path != AdminOIDCCallbackPath || redirect.RawPath != "" || redirect.RawQuery != "" ||
		config.ClientID == "" || config.ClientSecret == "" || len(config.FlowKey) < 32 ||
		config.Sessions == nil || config.Policy == nil || config.Clock == nil ||
		config.SessionTTL < 5*time.Minute || config.SessionTTL > 24*time.Hour {
		return nil, ErrInvalidRequest
	}
	issuer, ok := adminOIDCURL(config.Issuer, config.AllowLoopbackHTTP)
	if !ok || issuer.RawQuery != "" {
		return nil, ErrInvalidRequest
	}
	subjects, err := indexOIDCSubjects(config.Subjects)
	if err != nil {
		return nil, err
	}
	// Separate the cookie encryption key from all signed assertion uses.
	key := hmac.New(sha256.New, config.FlowKey)
	_, _ = key.Write([]byte("planext4u/admin/oidc-cookie/v1"))
	block, err := aes.NewCipher(key.Sum(nil))
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	client := &http.Client{
		Timeout: 8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, client), config.Issuer)
	if err != nil {
		return nil, errors.New("administrator OIDC discovery failed")
	}
	var discovery struct {
		JWKS string `json:"jwks_uri"`
	}
	if err := provider.Claims(&discovery); err != nil {
		return nil, ErrInvalidRequest
	}
	endpoint := provider.Endpoint()
	for _, raw := range []string{endpoint.AuthURL, endpoint.TokenURL, discovery.JWKS} {
		if _, valid := adminOIDCURL(raw, config.AllowLoopbackHTTP); !valid {
			return nil, ErrInvalidRequest
		}
	}
	handler := &oidcSignIn{
		config: config, subjects: subjects, client: client, flowAEAD: aead,
		oauth: oauth2.Config{
			ClientID: config.ClientID, ClientSecret: config.ClientSecret,
			Endpoint: endpoint, RedirectURL: config.RedirectURI, Scopes: []string{oidc.ScopeOpenID},
		},
		verifier: provider.VerifierContext(oidc.ClientContext(context.Background(), client),
			&oidc.Config{ClientID: config.ClientID, Now: config.Clock}),
	}
	return adminOIDCRoutes(handler.begin, handler.callback), nil
}

func adminOIDCURL(value string, loopback bool) (*url.URL, bool) {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" || parsed.Opaque != "" {
		return nil, false
	}
	if parsed.Scheme == "https" {
		return parsed, true
	}
	address := net.ParseIP(parsed.Hostname())
	return parsed, loopback && parsed.Scheme == "http" &&
		(parsed.Hostname() == "localhost" || address != nil && address.IsLoopback())
}

func indexOIDCSubjects(bindings []OIDCSubject) (map[string]OIDCSubject, error) {
	if len(bindings) == 0 || len(bindings) > 1000 {
		return nil, ErrInvalidRequest
	}
	subjects := make(map[string]OIDCSubject, len(bindings))
	for _, binding := range bindings {
		if binding.Subject == "" || len(binding.Subject) > 255 || strings.TrimSpace(binding.Subject) != binding.Subject ||
			!canonicalUUID(binding.SubjectID) || !canonicalUUID(binding.TenantID) ||
			strings.TrimSpace(binding.DisplayName) == "" || len(binding.DisplayName) > 128 ||
			len(binding.Countries) == 0 || len(binding.Countries) > 32 {
			return nil, ErrInvalidRequest
		}
		if _, exists := subjects[binding.Subject]; exists {
			return nil, ErrInvalidRequest
		}
		for i, country := range binding.Countries {
			if !validCountry(country) || contains(binding.Countries[:i], country) {
				return nil, ErrInvalidRequest
			}
		}
		binding.Countries = append([]string(nil), binding.Countries...)
		subjects[binding.Subject] = binding
	}
	return subjects, nil
}

func UnconfiguredOIDCSignInHandler() http.Handler {
	unavailable := func(w http.ResponseWriter, r *http.Request) {
		signInResult(w, r, "unavailable")
	}
	return adminOIDCRoutes(unavailable, unavailable)
}

func adminOIDCRoutes(begin, callback http.HandlerFunc) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+AdminOIDCLoginPath, begin)
	mux.HandleFunc("GET "+AdminOIDCCallbackPath, callback)
	return securityHeaders(mux)
}

func signInResult(w http.ResponseWriter, r *http.Request, issue string) {
	target := "/"
	if issue != "" {
		target = "/login?issue=" + issue
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (h *oidcSignIn) begin(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		http.Error(w, "Open Planext4u Administration to start sign-in.", http.StatusForbidden)
		return
	}
	id, err := uuid.NewRandom()
	if err != nil {
		signInResult(w, r, "unavailable")
		return
	}
	flow := oidcFlow{
		SessionID: id.String(), IssuedAt: h.config.Clock().UTC(),
		State: oauth2.GenerateVerifier(), Nonce: oauth2.GenerateVerifier(), Verifier: oauth2.GenerateVerifier(),
	}
	if previous, err := h.config.Sessions.Resolve(r); err == nil {
		flow.PreviousSession = previous.Principal.SessionID
	}
	clear, err := json.Marshal(flow)
	if err != nil {
		signInResult(w, r, "unavailable")
		return
	}
	cookie := h.flowAEAD.Seal(nil, nil, clear, []byte(h.config.RedirectURI))
	setOIDCFlowCookie(w, base64.RawURLEncoding.EncodeToString(cookie), int(oidcFlowLifetime.Seconds()))
	options := []oauth2.AuthCodeOption{
		oauth2.S256ChallengeOption(flow.Verifier), oidc.Nonce(flow.Nonce), oauth2.SetAuthURLParam("max_age", "0"),
	}
	if h.config.MFAACR != "" {
		options = append(options, oauth2.SetAuthURLParam("acr_values", h.config.MFAACR))
	}
	http.Redirect(w, r, h.oauth.AuthCodeURL(flow.State, options...), http.StatusSeeOther)
}

func setOIDCFlowCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: oidcFlowCookie, Value: value, Path: "/", MaxAge: maxAge,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
}

func (h *oidcSignIn) readFlow(r *http.Request) (oidcFlow, bool) {
	var flow oidcFlow
	cookie, err := r.Cookie(oidcFlowCookie)
	if err != nil || len(cookie.Value) > 2048 {
		return flow, false
	}
	ciphertext, err := base64.RawURLEncoding.DecodeString(cookie.Value)
	if err != nil {
		return flow, false
	}
	clear, err := h.flowAEAD.Open(nil, nil, ciphertext, []byte(h.config.RedirectURI))
	if err != nil || json.Unmarshal(clear, &flow) != nil {
		return oidcFlow{}, false
	}
	age := h.config.Clock().Sub(flow.IssuedAt)
	return flow, age >= -30*time.Second && age <= oidcFlowLifetime
}

func (h *oidcSignIn) callback(w http.ResponseWriter, r *http.Request) {
	if len(r.URL.RawQuery) > 16*1024 {
		signInResult(w, r, "failed")
		return
	}
	flow, ok := h.readFlow(r)
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || !ok || len(query["state"]) != 1 || !hmac.Equal([]byte(query.Get("state")), []byte(flow.State)) {
		signInResult(w, r, "failed")
		return
	}
	setOIDCFlowCookie(w, "", -1)
	if len(query["code"]) != 1 || query.Get("code") == "" || query.Has("error") ||
		query.Has("iss") && (len(query["iss"]) != 1 || query.Get("iss") != h.config.Issuer) {
		signInResult(w, r, "failed")
		return
	}
	ctx, cancel := context.WithTimeout(oidc.ClientContext(r.Context(), h.client), 15*time.Second)
	defer cancel()
	token, err := h.oauth.Exchange(ctx, query.Get("code"), oauth2.VerifierOption(flow.Verifier))
	if err != nil {
		signInResult(w, r, "failed")
		return
	}
	raw, _ := token.Extra("id_token").(string)
	if raw == "" || len(raw) > 16*1024 {
		signInResult(w, r, "failed")
		return
	}
	verified, err := h.verifier.Verify(ctx, raw)
	if err != nil || !hmac.Equal([]byte(verified.Nonce), []byte(flow.Nonce)) {
		signInResult(w, r, "failed")
		return
	}
	var claims struct {
		AuthTime int64    `json:"auth_time"`
		AMR      []string `json:"amr"`
		ACR      string   `json:"acr"`
		AZP      string   `json:"azp"`
	}
	if verified.Claims(&claims) != nil || len(verified.Audience) > 1 && claims.AZP == "" ||
		claims.AZP != "" && claims.AZP != h.config.ClientID {
		signInResult(w, r, "failed")
		return
	}
	authenticatedAt := time.Unix(claims.AuthTime, 0).UTC()
	now := h.config.Clock().UTC()
	age := now.Sub(authenticatedAt)
	mfa := contains(claims.AMR, "mfa")
	if h.config.MFAACR != "" {
		mfa = claims.ACR == h.config.MFAACR
	}
	if !mfa || age < -30*time.Second || age > oidcFlowLifetime {
		signInResult(w, r, "mfa")
		return
	}
	binding, ok := h.subjects[verified.Subject]
	if !ok {
		signInResult(w, r, "denied")
		return
	}
	principal, err := h.principal(ctx, binding, flow.SessionID, authenticatedAt)
	if err != nil {
		signInResult(w, r, "unavailable")
		return
	}
	if !validPrincipal(principal) {
		signInResult(w, r, "denied")
		return
	}
	sessionToken, err := h.config.Sessions.Issue(principal, h.config.SessionTTL)
	if errors.Is(err, ErrSessionExists) {
		signInResult(w, r, "failed")
		return
	}
	if err != nil {
		signInResult(w, r, "unavailable")
		return
	}
	if flow.PreviousSession != "" {
		err := h.config.Sessions.Revoke(ctx, flow.PreviousSession)
		if err != nil && !errors.Is(err, ErrSessionNotFound) {
			_ = h.config.Sessions.Revoke(ctx, principal.SessionID)
			signInResult(w, r, "unavailable")
			return
		}
	}
	if err := SetSessionCookie(w, sessionToken, now.Add(h.config.SessionTTL)); err != nil {
		_ = h.config.Sessions.Revoke(ctx, principal.SessionID)
		signInResult(w, r, "unavailable")
		return
	}
	signInResult(w, r, "")
}

func (h *oidcSignIn) principal(ctx context.Context, binding OIDCSubject, sessionID string, authTime time.Time) (Principal, error) {
	principal := Principal{SubjectID: binding.SubjectID, SessionID: sessionID, TenantID: binding.TenantID,
		DisplayName: binding.DisplayName, AuthenticatedAt: authTime, AuthMethods: []string{"mfa", oidcLiveRoles}}
	for _, country := range binding.Countries {
		access, err := h.config.Policy.Evaluate(ctx, binding.TenantID, country, binding.SubjectID, nil)
		if err != nil {
			return Principal{}, err
		}
		if len(access.Roles) == 0 || !access.Capabilities[CapabilityShellRead] {
			continue
		}
		principal.AllowedCountries = append(principal.AllowedCountries, country)
		if principal.SelectedCountry == "" {
			principal.SelectedCountry = country
			principal.Roles = effectiveRoles(access.Roles)
		}
	}
	return principal, nil
}
