//go:build integration

package releaseworkload

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/yazhsab/planext4u-backend/internal/gateway"
	"github.com/yazhsab/planext4u-backend/internal/identity"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/sessionauthority"
)

const edgeRedisEnv = "P4U_RELEASE_WORKLOAD_REDIS_URL"

type countedSessionAuthority struct {
	*identity.SessionAuthority
	checks atomic.Int64
}

func (source *countedSessionAuthority) Check(ctx context.Context, scope sessionauthority.Scope) (sessionauthority.Decision, error) {
	source.checks.Add(1)
	return source.SessionAuthority.Check(ctx, scope)
}

type edgeActor struct {
	subject, session, token string
}

type Edge struct {
	authority                       *countedSessionAuthority
	repository                      *identity.PostgresRepository
	main, limited                   *httptest.Server
	viewer, other                   edgeActor
	wrongCountryToken               string
	forwarded, badScope, wrongRoute atomic.Int64
	measuredAuth, measuredForward   int64
}

func NewEdge(t *testing.T, ctx context.Context, root *pgxpool.Pool, handler http.Handler, route, tenant, customer, otherCustomer string, planned int) *Edge {
	t.Helper()
	return newEdge(t, ctx, root, handler, route, tenant, customer, otherCustomer, planned, "")
}

func NewRiderEdge(t *testing.T, ctx context.Context, root *pgxpool.Pool, handler http.Handler, route, tenant, rider, otherRider string, planned int) *Edge {
	t.Helper()
	return newEdge(t, ctx, root, handler, route, tenant, rider, otherRider, planned, identity.RoleRider)
}

func newEdge(t *testing.T, ctx context.Context, root *pgxpool.Pool, handler http.Handler, route, tenant, subject, otherSubject string, planned int, extraRole identity.Role) *Edge {
	t.Helper()
	cache := edgeRedis(t, ctx)
	owner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_identity_runtime")
	repository, err := identity.NewPostgresRepository(owner)
	if err != nil {
		t.Fatal(err)
	}
	source, err := identity.NewSessionAuthority(repository, tenant, []string{"IN", "NG"})
	if err != nil {
		t.Fatal(err)
	}
	edge := &Edge{repository: repository, authority: &countedSessionAuthority{SessionAuthority: source}}
	secret := make([]byte, 32)
	if _, err = rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	authorityHandler, err := sessionauthority.NewServer(edge.authority, secret, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	authorityServer := httptest.NewTLSServer(authorityHandler)
	t.Cleanup(authorityServer.Close)
	authority, err := sessionauthority.NewClient(sessionauthority.ClientOptions{
		BaseURL: authorityServer.URL, Key: secret, Transport: authorityServer.Client().Transport,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(authority.CloseIdleConnections)

	const issuerURL, audience, keyID = "https://synthetic-edges-identity.example", "synthetic-mobile", "workload-key"
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := identity.NewJWTIssuer(identity.JWTIssuerConfig{
		Issuer: issuerURL, Audience: audience, KeyID: keyID, Key: key, AccessTTL: 15 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := gateway.NewJWTVerifier(gateway.JWTVerifierConfig{
		Issuer: issuerURL, Audience: audience, Keys: map[string]*rsa.PublicKey{keyID: &key.PublicKey},
	})
	if err != nil {
		t.Fatal(err)
	}
	roles := []identity.Role{identity.RoleCustomer}
	expectedRoles := string(identity.RoleCustomer)
	if extraRole != "" {
		roles = append(roles, extraRole)
		expectedRoles += "," + string(extraRole)
	}
	fresh := func(subject string) (edgeActor, identity.Principal) {
		t.Helper()
		now := time.Now().UTC()
		digest := sha256.Sum256([]byte(uuid.NewString()))
		account, session, err := repository.StartSession(ctx, identity.StartSessionParams{
			TenantID: tenant, IdentityID: subject, SessionID: uuid.NewString(),
			Provider: identity.ProviderIdentity{Provider: "fixture", Subject: subject},
			Country:  "IN", DeviceID: "synthetic-edge-device", DeviceReference: "synthetic-edge-device-reference",
			RefreshDigest: hex.EncodeToString(digest[:]), Now: now, RefreshExpires: now.Add(time.Hour),
		})
		if err != nil {
			t.Fatal(err)
		}
		if extraRole != "" {
			if _, err := root.Exec(ctx, `INSERT INTO identity.identity_roles(identity_id,role,granted_at)
				VALUES($1,$2,clock_timestamp())`, account.ID, string(extraRole)); err != nil {
				t.Fatal(err)
			}
		}
		principal := identity.Principal{Subject: account.ID, Session: session.ID, TenantID: tenant,
			Country: "IN", Roles: roles, AuthTime: session.AuthenticatedAt}
		token, _, err := issuer.Issue(principal)
		if err != nil {
			t.Fatal(err)
		}
		return edgeActor{subject: account.ID, session: session.ID, token: token}, principal
	}
	var viewerClaims identity.Principal
	edge.viewer, viewerClaims = fresh(subject)
	edge.other, _ = fresh(otherSubject)
	viewerClaims.Country = "NG"
	edge.wrongCountryToken, _, err = issuer.Issue(viewerClaims)
	if err != nil {
		t.Fatal(err)
	}

	ownerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		edge.forwarded.Add(1)
		session := r.Header.Get("X-Planext4u-Session")
		subject := r.Header.Get("X-Planext4u-Subject")
		validActor := subject == edge.viewer.subject && session == edge.viewer.session ||
			subject == edge.other.subject && session == edge.other.session
		if !validActor || r.Header.Get("X-Planext4u-Tenant") != tenant || r.Header.Get("X-Planext4u-Country") != "IN" ||
			r.Header.Get("X-Planext4u-Roles") != expectedRoles || r.Header.Get("X-Planext4u-MFA") != "" ||
			r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get(sessionauthority.SignatureHeader) != "" {
			edge.badScope.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(ownerServer.Close)
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		edge.wrongRoute.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(trap.Close)
	upstream, _ := url.Parse(ownerServer.URL)
	fallback, _ := url.Parse(trap.URL)
	makeGateway := func(principalLimit int64) *httptest.Server {
		t.Helper()
		prefix := "release-edge:" + uuid.NewString()
		limiter := func(name string, quota int64) gateway.Limiter {
			t.Helper()
			limit, err := gateway.NewRedisLimiter(cache, prefix+":"+name, quota, 15*time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			return limit
		}
		config := gateway.DefaultConfig(fallback)
		config.UpstreamRoutes = map[string]*url.URL{route: upstream}
		config.RequireCurrentSession = true
		config.SessionAuthority = authority
		config.AnonymousLimiter = limiter("ip", int64(planned+32))
		config.GuestLimiter = limiter("guest", 2)
		config.PrincipalLimiter = limiter("principal", principalLimit)
		config.Readiness = func(ctx context.Context) error {
			if err := cache.Ping(ctx).Err(); err != nil {
				return err
			}
			return authority.Ready(ctx)
		}
		proxy, err := gateway.NewHandler(config, verifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(proxy)
		t.Cleanup(server.Close)
		return server
	}
	edge.main, edge.limited = makeGateway(int64(planned+32)), makeGateway(2)
	return edge
}

func edgeRedis(t *testing.T, ctx context.Context) *redis.Client {
	t.Helper()
	raw := os.Getenv(edgeRedisEnv)
	endpoint, err := url.Parse(raw)
	if err != nil || endpoint.Scheme != "redis" || endpoint.Hostname() != "127.0.0.1" || endpoint.Port() == "" ||
		endpoint.Path != "/0" || endpoint.RawQuery != "" || endpoint.Fragment != "" || endpoint.User == nil || endpoint.User.Username() != "" {
		t.Fatal("release edge workload requires the runner's disposable loopback Redis")
	}
	password, ok := endpoint.User.Password()
	_, err = hex.DecodeString(password)
	if !ok || len(password) != 64 || err != nil {
		t.Fatal("release edge workload requires a synthetic Redis credential")
	}
	options, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatal("invalid release edge Redis options")
	}
	options.DialTimeout = time.Second
	options.ReadTimeout = time.Second
	options.WriteTimeout = time.Second
	client := redis.NewClient(options)
	t.Cleanup(func() { _ = client.Close() })
	startup, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for client.Ping(startup).Err() != nil {
		select {
		case <-startup.Done():
			t.Fatal("disposable Redis did not become ready")
		case <-time.After(50 * time.Millisecond):
		}
	}
	return client
}

type EdgeRequest struct {
	Method, Path, Key string
	Body              []byte
	IfMatch           int64
}

type EdgeResponse struct {
	Status int
	Header http.Header
	Body   []byte
}

func (response EdgeResponse) ProblemCode() string {
	var problem struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(response.Body, &problem) != nil {
		return ""
	}
	return problem.Error.Code
}

func (edge *Edge) Request(ctx context.Context, input EdgeRequest) (EdgeResponse, error) {
	return edgeRequest(ctx, edge.main, input, edge.viewer.token)
}

func edgeRequest(ctx context.Context, server *httptest.Server, input EdgeRequest, token string) (EdgeResponse, error) {
	request, err := http.NewRequestWithContext(ctx, input.Method, server.URL+input.Path, bytes.NewReader(input.Body))
	if err != nil {
		return EdgeResponse{}, err
	}
	if input.Key != "" {
		request.Header.Set("Idempotency-Key", input.Key)
	}
	if input.IfMatch > 0 {
		request.Header.Set("If-Match", strconv.Quote(strconv.FormatInt(input.IfMatch, 10)))
	}
	if input.Body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	for name, value := range map[string]string{
		"X-Planext4u-Tenant": "forged-tenant", "X-Planext4u-Country": "NG", "X-Planext4u-Subject": "forged-subject",
		"X-Planext4u-Roles": "SUPER_ADMIN", "X-Planext4u-Session": "forged-session", "X-Planext4u-MFA": "verified",
		"Cookie": "synthetic-forged-cookie=value", sessionauthority.SignatureHeader: "forged-private-authority",
	} {
		request.Header.Set(name, value)
	}
	response, err := server.Client().Do(request)
	if err != nil {
		return EdgeResponse{}, err
	}
	defer response.Body.Close()
	const maxBody = 256 << 10
	body, err := io.ReadAll(io.LimitReader(response.Body, maxBody+1))
	if err == nil && len(body) > maxBody {
		err = fmt.Errorf("release edge response exceeded the workload limit")
	}
	return EdgeResponse{Status: response.StatusCode, Header: response.Header, Body: body}, err
}

type EdgeAuthorityScenario struct {
	Request, FaultRequest EdgeRequest
	PrimaryStatus         int
	OtherStatus           int
	OtherCode             string
	Recover               func()
}

// CheckAuthority exercises denials and a disposable Identity database fault
// outside the measured request window. Recover runs after the grant is restored.
func (edge *Edge) CheckAuthority(t *testing.T, ctx context.Context, root *pgxpool.Pool, scenario EdgeAuthorityScenario) {
	t.Helper()
	check := func(server *httptest.Server, input EdgeRequest, token string, status int, code string) http.Header {
		t.Helper()
		response, err := edgeRequest(ctx, server, input, token)
		if err != nil || response.Status != status {
			t.Fatalf("release edge expected HTTP %d, got %d (%v)", status, response.Status, err)
		}
		if code != "" && response.ProblemCode() != code {
			t.Fatalf("release edge expected error %s, got %q", code, response.ProblemCode())
		}
		return response.Header
	}
	input := scenario.Request
	fault := scenario.FaultRequest
	if fault.Path == "" {
		fault = input
	}
	readiness := EdgeRequest{Method: http.MethodGet, Path: "/readyz"}
	forwarded, checks := edge.forwarded.Load(), edge.authority.checks.Load()
	check(edge.main, input, "", http.StatusUnauthorized, "AUTHENTICATION_REQUIRED")
	check(edge.main, input, "invalid-synthetic-bearer", http.StatusUnauthorized, "AUTHENTICATION_INVALID")
	if edge.forwarded.Load() != forwarded || edge.authority.checks.Load() != checks {
		t.Fatal("missing or invalid bearer reached authority or owner")
	}
	check(edge.main, input, edge.wrongCountryToken, http.StatusUnauthorized, "AUTHENTICATION_REVOKED")
	if edge.forwarded.Load() != forwarded || edge.authority.checks.Load() != checks+1 {
		t.Fatal("wrong signed country did not receive an exact owner authority denial")
	}

	for range 2 {
		check(edge.limited, input, edge.viewer.token, scenario.PrimaryStatus, "")
	}
	checks, forwarded = edge.authority.checks.Load(), edge.forwarded.Load()
	headers := check(edge.limited, input, edge.viewer.token, http.StatusTooManyRequests, "RATE_LIMITED")
	if seconds, err := strconv.Atoi(headers.Get("Retry-After")); err != nil || seconds <= 0 ||
		edge.forwarded.Load() != forwarded || edge.authority.checks.Load() != checks {
		t.Fatal("Redis limit did not stop before authority and owner")
	}
	check(edge.limited, input, edge.other.token, scenario.OtherStatus, scenario.OtherCode)

	check(edge.main, readiness, "", http.StatusOK, "")
	if _, err := root.Exec(ctx, `REVOKE SELECT ON identity.profiles FROM planext4u_identity_runtime`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := root.Exec(cleanup, `GRANT SELECT ON identity.profiles TO planext4u_identity_runtime`); err != nil {
			t.Errorf("restore disposable Identity grant: %v", err)
		}
	})
	checks, forwarded = edge.authority.checks.Load(), edge.forwarded.Load()
	check(edge.main, readiness, "", http.StatusServiceUnavailable, "")
	check(edge.main, fault, edge.viewer.token, http.StatusServiceUnavailable, "SESSION_AUTHORITY_UNAVAILABLE")
	if edge.forwarded.Load() != forwarded || edge.authority.checks.Load() != checks+1 {
		t.Fatal("Identity database outage reached owner or bypassed signed authority")
	}
	if _, err := root.Exec(ctx, `GRANT SELECT ON identity.profiles TO planext4u_identity_runtime`); err != nil {
		t.Fatal(err)
	}
	check(edge.main, readiness, "", http.StatusOK, "")
	scenario.Recover()
	if err := edge.repository.RevokeSession(ctx, edge.other.subject, edge.other.session, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	checks, forwarded = edge.authority.checks.Load(), edge.forwarded.Load()
	check(edge.main, input, edge.other.token, http.StatusUnauthorized, "AUTHENTICATION_REVOKED")
	if edge.forwarded.Load() != forwarded || edge.authority.checks.Load() != checks+1 {
		t.Fatal("revoked session reached owner or bypassed signed authority")
	}
	edge.measuredAuth, edge.measuredForward = edge.authority.checks.Load(), edge.forwarded.Load()
}

func (edge *Edge) CheckMeasuredRequests(t *testing.T, planned int, additional map[string]any) {
	t.Helper()
	authorized := edge.authority.checks.Load() - edge.measuredAuth
	forwarded := edge.forwarded.Load() - edge.measuredForward
	if authorized != int64(planned) || forwarded != int64(planned) || edge.badScope.Load() != 0 || edge.wrongRoute.Load() != 0 {
		t.Fatalf("release edge route or authority counts diverged: planned=%d signed_checks=%d owner_requests=%d invalid_scope=%d wrong_route=%d",
			planned, authorized, forwarded, edge.badScope.Load(), edge.wrongRoute.Load())
	}
	checks := map[string]any{
		"signed_identity_checks": authorized, "scoped_owner_requests": forwarded,
		"missing_and_invalid_bearers_denied": true, "forged_scope_stripped": true,
		"wrong_signed_country_denied": true, "redis_limit_isolates_principals": true,
		"identity_database_outage_failed_closed": true, "identity_recovery_verified": true, "revoked_session_denied": true,
	}
	for key, value := range additional {
		checks[key] = value
	}
	payload, err := json.Marshal(checks)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("P4U_RELEASE_CHECKS %s", payload)
}
