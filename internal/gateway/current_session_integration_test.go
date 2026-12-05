//go:build integration

package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/identity"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/sessionauthority"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type currentSessionReader struct {
	source *identity.SessionAuthority
	pool   *pgxpool.Pool
	t      *testing.T
	calls  atomic.Int64
	mu     sync.Mutex
	after  func()
}

func (s *currentSessionReader) Check(ctx context.Context, scope sessionauthority.Scope) (sessionauthority.Decision, error) {
	s.calls.Add(1)
	d, e := s.source.Check(ctx, scope)
	s.mu.Lock()
	hook := s.after
	s.mu.Unlock()
	if hook != nil {
		if s.pool.Stat().AcquiredConns() != 0 {
			s.t.Error("authority retained owner connection during transport/delay")
		}
		hook()
	}
	return d, e
}
func (s *currentSessionReader) Ready(ctx context.Context) error { return s.source.Ready(ctx) }

type sessionReplayTransport struct {
	inner  http.RoundTripper
	mu     sync.Mutex
	raw    []byte
	header http.Header
	status int
}

func (s *sessionReplayTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.raw != nil {
		return &http.Response{StatusCode: s.status, Header: s.header.Clone(), Body: io.NopCloser(bytes.NewReader(s.raw)), Request: r}, nil
	}
	res, e := s.inner.RoundTrip(r)
	if e != nil {
		return nil, e
	}
	raw, e := io.ReadAll(res.Body)
	res.Body.Close()
	if e != nil {
		return nil, e
	}
	s.raw = raw
	s.header = res.Header.Clone()
	s.status = res.StatusCode
	res.Body = io.NopCloser(bytes.NewReader(raw))
	return res, nil
}
func TestPostgresGatewayCurrentSessionRejectsRevokedRolesDeletionAndReplayedAuthority(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "CURRENT_SESSION_AUTHORITY_DATABASE_TEST_URL")
	config := root.Config().Copy()
	config.MaxConns = 1
	config.MinConns = 0
	config.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, e := c.Exec(ctx, `SET ROLE planext4u_identity_runtime`)
		return e
	}
	owner, e := pgxpool.NewWithConfig(ctx, config)
	if e != nil {
		t.Fatal(e)
	}
	defer owner.Close()
	repo, _ := identity.NewPostgresRepository(owner)
	tenant := uuid.NewString()
	source, e := identity.NewSessionAuthority(repo, tenant, []string{"IN", "NG"})
	if e != nil {
		t.Fatal(e)
	}
	reader := &currentSessionReader{source: source, pool: owner, t: t}
	secret := []byte("synthetic-gateway-current-session-secret-32")
	authorityHandler, e := sessionauthority.NewServer(reader, secret, time.Now)
	if e != nil {
		t.Fatal(e)
	}
	authorityServer := httptest.NewTLSServer(authorityHandler)
	defer authorityServer.Close()
	authority, e := sessionauthority.NewClient(sessionauthority.ClientOptions{BaseURL: authorityServer.URL, Key: secret, Transport: authorityServer.Client().Transport})
	if e != nil {
		t.Fatal(e)
	}
	defer authority.CloseIdleConnections()
	key, e := rsa.GenerateKey(rand.Reader, 2048)
	if e != nil {
		t.Fatal(e)
	}
	issuer, _ := identity.NewJWTIssuer(identity.JWTIssuerConfig{Issuer: "https://synthetic-identity.example", Audience: "synthetic-mobile", KeyID: "synthetic-session-key", Key: key, AccessTTL: 10 * time.Minute})
	verifier, _ := NewJWTVerifier(JWTVerifierConfig{Issuer: "https://synthetic-identity.example", Audience: "synthetic-mobile", Keys: map[string]*rsa.PublicKey{"synthetic-session-key": &key.PublicKey}, ClockSkew: time.Second})
	var forwarded atomic.Int64
	var lastRoles atomic.Value
	var lastSubject atomic.Value
	cfg := DefaultConfig(nil)
	cfg.RequireCurrentSession = true
	cfg.SessionAuthority = authority
	cfg.Readiness = authority.Ready
	cfg.UpstreamHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded.Add(1)
		lastRoles.Store(r.Header.Get("X-Planext4u-Roles"))
		lastSubject.Store(r.Header.Get("X-Planext4u-Subject"))
		if r.Header.Get("Authorization") != "" || r.Header.Get(sessionauthority.SignatureHeader) != "" {
			t.Error("private auth material forwarded to product service")
		}
		w.WriteHeader(200)
	})
	gateway, e := NewHandler(cfg, verifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if e != nil {
		t.Fatal(e)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := root.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	now := func() time.Time {
		t.Helper()
		var now time.Time
		if e := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); e != nil {
			t.Fatal(e)
		}
		return now.UTC()
	}
	type actor struct{ subject, session, token string }
	fresh := func() actor {
		t.Helper()
		clock := now()
		digest := sha256.Sum256([]byte(uuid.NewString()))
		id, s, e := repo.StartSession(ctx, identity.StartSessionParams{TenantID: tenant, IdentityID: uuid.NewString(), SessionID: uuid.NewString(), Provider: identity.ProviderIdentity{Provider: "synthetic", Subject: uuid.NewString()}, Country: "IN", DeviceID: "synthetic-private-device", DeviceReference: "synthetic-device-digest", RefreshDigest: hex.EncodeToString(digest[:]), Now: clock.Add(-time.Hour), RefreshExpires: clock.Add(time.Hour)})
		if e != nil {
			t.Fatal(e)
		}
		exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at)VALUES($1,'VENDOR',clock_timestamp())`, id.ID)
		token, _, e := issuer.Issue(identity.Principal{Subject: id.ID, Session: s.ID, TenantID: tenant, Country: "IN", Roles: []identity.Role{identity.RoleCustomer, identity.RoleVendor}, AuthTime: s.AuthenticatedAt})
		if e != nil {
			t.Fatal(e)
		}
		return actor{id.ID, s.ID, token}
	}
	request := func(handler http.Handler, path, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-Planext4u-Subject", "forged-subject")
		r.Header.Set("X-Planext4u-Roles", "SUPER_ADMIN")
		r.Header.Set(sessionauthority.SignatureHeader, "forged-private-authority")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	t.Run("signed-scope-current-roles-and-fresh-every-request", func(t *testing.T) {
		a := fresh()
		calls := reader.calls.Load()
		for range 2 {
			w := request(gateway, "/v1/orders", a.token)
			if w.Code != 200 || lastRoles.Load() != "CUSTOMER,VENDOR" || lastSubject.Load() != a.subject {
				t.Fatal(w.Code, w.Body.String(), lastRoles.Load())
			}
		}
		if reader.calls.Load() != calls+2 {
			t.Fatal("gateway cached authority")
		}
		exec(`DELETE FROM identity.identity_roles WHERE identity_id=$1 AND role='VENDOR'`, a.subject)
		if w := request(gateway, "/v1/orders", a.token); w.Code != 200 || lastRoles.Load() != "CUSTOMER" {
			t.Fatal("revoked role forwarded", w.Code, lastRoles.Load())
		}
		exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at)VALUES($1,'RIDER',clock_timestamp())`, a.subject)
		if w := request(gateway, "/v1/orders", a.token); w.Code != 200 || lastRoles.Load() != "CUSTOMER" {
			t.Fatal("unclaimed role upgraded", w.Code, lastRoles.Load())
		}
		exec(`DELETE FROM identity.identity_roles WHERE identity_id=$1 AND role='CUSTOMER'`, a.subject)
		if w := request(gateway, "/v1/orders", a.token); w.Code != 401 {
			t.Fatal("empty role intersection accepted", w.Code)
		}
	})
	for _, condition := range []string{"session-revoked", "session-expired", "identity-disabled", "deletion-due", "deletion-completed"} {
		t.Run(condition, func(t *testing.T) {
			a := fresh()
			if w := request(gateway, "/v1/orders", a.token); w.Code != 200 {
				t.Fatal(w.Code)
			}
			before := forwarded.Load()
			switch condition {
			case "session-revoked":
				exec(`UPDATE identity.sessions SET revoked_at=clock_timestamp() WHERE id=$1`, a.session)
			case "session-expired":
				exec(`UPDATE identity.sessions SET refresh_expires_at=clock_timestamp()+interval '100 milliseconds' WHERE id=$1`, a.session)
				exec(`SELECT pg_sleep(0.15)`)
			case "identity-disabled":
				exec(`UPDATE identity.identities SET disabled_at=clock_timestamp() WHERE id=$1`, a.subject)
			case "deletion-due":
				exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,'SCHEDULED',clock_timestamp()-interval '2 days',clock_timestamp()-interval '1 day')`, uuid.NewString(), a.subject)
			case "deletion-completed":
				exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,'COMPLETED',clock_timestamp(),clock_timestamp()+interval '1 day')`, uuid.NewString(), a.subject)
			}
			if _, e := verifier.Verify(ctx, a.token); e != nil {
				t.Fatal("test JWT itself expired", e)
			}
			w := request(gateway, "/v1/orders", a.token)
			if w.Code != 401 || forwarded.Load() != before || !strings.Contains(w.Body.String(), "AUTHENTICATION_REVOKED") {
				t.Fatal("live invalid session forwarded", w.Code, w.Body.String())
			}
		})
	}
	t.Run("exact-scope-no-sibling-session-or-country-borrow", func(t *testing.T) {
		a, b := fresh(), fresh()
		for _, change := range []func(*identity.Principal){func(p *identity.Principal) { p.Country = "NG" }, func(p *identity.Principal) { p.Subject = b.subject }, func(p *identity.Principal) { p.TenantID = uuid.NewString() }, func(p *identity.Principal) { p.Session = b.session }} {
			p := identity.Principal{Subject: a.subject, Session: a.session, TenantID: tenant, Country: "IN", Roles: []identity.Role{identity.RoleCustomer}, AuthTime: now()}
			change(&p)
			token, _, e := issuer.Issue(p)
			if e != nil {
				t.Fatal(e)
			}
			if w := request(gateway, "/v1/orders", token); w.Code != 401 {
				t.Fatal("scope borrowed", w.Code, w.Body.String())
			}
		}
	})
	for _, change := range []struct {
		name, query string
	}{
		{"role-revocation", `DELETE FROM identity.identity_roles WHERE identity_id=$1`},
		{"effective-deletion", `
			INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)
			VALUES(gen_random_uuid()::text,$1,'SCHEDULED',
			       clock_timestamp()-interval '1 hour',clock_timestamp()-interval '1 second')
		`},
	} {
		t.Run("actual-source-wait-observes-"+change.name, func(t *testing.T) {
			a := fresh()
			blocker, e := root.Begin(ctx)
			if e != nil {
				t.Fatal(e)
			}
			defer blocker.Rollback(ctx)
			if _, e = blocker.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "commercialgeo:"+tenant); e != nil {
				t.Fatal(e)
			}
			var pid int
			_ = blocker.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid)
			result := make(chan *httptest.ResponseRecorder, 1)
			go func() { result <- request(gateway, "/v1/orders", a.token) }()
			deadline := time.Now().Add(time.Second)
			for {
				var yes bool
				if e = root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&yes); e != nil {
					t.Fatal(e)
				}
				if yes {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("no actual current source lock wait")
				}
				time.Sleep(5 * time.Millisecond)
			}
			if _, e = blocker.Exec(ctx, change.query, a.subject); e != nil {
				t.Fatal(e)
			}
			if e = blocker.Commit(ctx); e != nil {
				t.Fatal(e)
			}
			if w := <-result; w.Code != 401 {
				t.Fatal("request survived authority change during source wait", w.Code, w.Body.String())
			}
		})
	}
	t.Run("next-deletion-deadline-bounds-response-after-transport-wait", func(t *testing.T) {
		a := fresh()
		due := now().Add(250 * time.Millisecond)
		exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,'SCHEDULED',$3,$4)`, uuid.NewString(), a.subject, due.Add(-time.Hour), due)
		reader.mu.Lock()
		reader.after = func() { time.Sleep(300 * time.Millisecond) }
		reader.mu.Unlock()
		before := forwarded.Load()
		w := request(gateway, "/v1/orders", a.token)
		reader.mu.Lock()
		reader.after = nil
		reader.mu.Unlock()
		if w.Code != 503 || forwarded.Load() != before {
			t.Fatal("expired source decision survived delay", w.Code, w.Body.String())
		}
	})
	t.Run("source-and-secret-outage-fail-readiness-and-access", func(t *testing.T) {
		a := fresh()
		exec(`REVOKE SELECT ON identity.identity_roles FROM planext4u_identity_runtime`)
		if e := authority.Ready(ctx); !errors.Is(e, sessionauthority.ErrUnavailable) {
			t.Fatal("grant outage READY", e)
		}
		before := forwarded.Load()
		w := request(gateway, "/v1/orders", a.token)
		exec(`GRANT SELECT ON identity.identity_roles TO planext4u_identity_runtime`)
		if w.Code != 503 || forwarded.Load() != before {
			t.Fatal("source outage forwarded", w.Code)
		}
		wrong, _ := sessionauthority.NewClient(sessionauthority.ClientOptions{BaseURL: authorityServer.URL, Key: []byte("different-synthetic-authority-key-32-bytes"), Transport: authorityServer.Client().Transport})
		defer wrong.CloseIdleConnections()
		badCfg := cfg
		badCfg.SessionAuthority = wrong
		badCfg.Readiness = wrong.Ready
		bad, _ := NewHandler(badCfg, verifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if w = request(bad, "/v1/orders", a.token); w.Code != 503 {
			t.Fatal("key mismatch forwarded", w.Code)
		}
		ready := httptest.NewRecorder()
		bad.ServeHTTP(ready, httptest.NewRequest("GET", "/readyz", nil))
		if ready.Code != 503 {
			t.Fatal("key mismatch READY", ready.Code)
		}
	})
	t.Run("captured-allow-cannot-authorize-another-request", func(t *testing.T) {
		a := fresh()
		replay := &sessionReplayTransport{inner: authorityServer.Client().Transport}
		client, _ := sessionauthority.NewClient(sessionauthority.ClientOptions{BaseURL: authorityServer.URL, Key: secret, Transport: replay})
		cfg := cfg
		cfg.SessionAuthority = client
		handler, _ := NewHandler(cfg, verifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if w := request(handler, "/v1/orders", a.token); w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		exec(`UPDATE identity.sessions SET revoked_at=clock_timestamp() WHERE id=$1`, a.session)
		before := forwarded.Load()
		if w := request(handler, "/v1/orders", a.token); w.Code != 503 || forwarded.Load() != before {
			t.Fatal("replayed allow accepted", w.Code, w.Body.String())
		}
	})
	t.Run("guest-exception-is-only-the-existing-read-only-storefront", func(t *testing.T) {
		token, _, e := issuer.Issue(identity.Principal{Subject: uuid.NewString(), Session: uuid.NewString(), TenantID: tenant, Country: "IN", Roles: []identity.Role{identity.RoleGuest}, AuthTime: now()})
		if e != nil {
			t.Fatal(e)
		}
		calls := reader.calls.Load()
		w := request(gateway, "/v1/catalog/items", token)
		if w.Code != 200 || reader.calls.Load() != calls {
			t.Fatal("guest requires nonexistent persistent session", w.Code)
		}
		if w = request(gateway, "/v1/orders", token); w.Code != 403 || reader.calls.Load() != calls {
			t.Fatal("guest accessed authenticated route", w.Code)
		}
	})
	if owner.Stat().AcquiredConns() != 0 {
		t.Fatal("identity owner pool connection retained")
	}
}
