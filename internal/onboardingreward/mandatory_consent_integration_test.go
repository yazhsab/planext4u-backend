//go:build integration

package onboardingreward

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/identity"
)

func mandatoryConsentService(t *testing.T, f *rewardFixture) (*identity.Service, *identity.PostgresRepository, *PolicyService) {
	t.Helper()
	cfg := f.identityPool.Config()
	cfg.MaxConns, cfg.MinConns = 1, 0
	pool, err := pgxpool.NewWithConfig(f.ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	repository, err := identity.NewPostgresRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := identity.NewJWTIssuer(identity.JWTIssuerConfig{Issuer: "https://synthetic.invalid", Audience: "mandatory-consent-gate", KeyID: "synthetic", Key: key, AccessTTL: 5 * time.Minute, Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	hasher, err := identity.NewHMACRefreshHasher([]byte("synthetic-consent-private-refresh-key-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	service, err := identity.NewService(identity.ServiceConfig{TenantID: f.tenant, AllowedCountries: []string{"IN", "NG"}, SessionTTL: 30 * 24 * time.Hour, Repository: repository, ProviderVerifier: localVerifier{}, TokenIssuer: issuer, RefreshFactory: identity.RandomRefreshTokenFactory{}, RefreshHasher: hasher, Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	policy, err := NewPolicyService(pool, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	service.SetRequiredConsentValidator(policy.ValidateRequiredConsent)
	return service, repository, policy
}

func waitConsentSourceLock(t *testing.T, ctx context.Context, root *pgxpool.Pool, blockerPID int, result <-chan error) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		select {
		case err := <-result:
			t.Fatal("consent returned before the source writer committed", err)
		default:
		}
		var blocked bool
		if err := root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid() AND wait_event_type='Lock' AND $1=ANY(pg_blocking_pids(pid)))`, blockerPID).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("consent did not wait on the actual held source transaction")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPostgresMandatoryConsentSerializesPublishedPolicyAndReadinessWithoutRewards(t *testing.T) {
	dsn := os.Getenv("MANDATORY_CONSENT_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("MANDATORY_CONSENT_DATABASE_TEST_URL is not set")
	}
	t.Setenv("ONBOARDING_REWARD_DATABASE_TEST_URL", dsn)
	ctx, root := rewardDatabase(t)
	f := newRewardFixture(t, ctx, root)
	service, repository, policy := mandatoryConsentService(t, f)
	customer := f.exchange(t, "synthetic-mandatory-policy-customer")
	count := func(actor identity.TrustedIdentity, want int) {
		t.Helper()
		var actual int
		if err := root.QueryRow(ctx, `SELECT count(*) FROM identity.consent_evidence WHERE identity_id=$1`, actor.Subject).Scan(&actual); err != nil || actual != want {
			t.Fatal("unexpected actual consent appends", actual, want, err)
		}
	}

	t.Run("published-change-blocks-before-append-and-invalidates-old-version", func(t *testing.T) {
		blocker, err := root.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		if err != nil {
			t.Fatal(err)
		}
		defer blocker.Rollback(ctx)
		if _, err = blocker.Exec(ctx, `SET LOCAL ROLE planext4u_configuration_owner`); err != nil {
			t.Fatal(err)
		}
		var pid int
		if err = blocker.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		// This owner-local fixture is an already-published CMS update. Its real
		// trigger holds the same source lock until commit as a governed publisher.
		if _, err = blocker.Exec(ctx, `UPDATE configuration.snapshots SET revision=revision+1, document=jsonb_set(jsonb_set(document,'{consent_policies,0,policy_version}','"terms-v2"'::jsonb),'{revision}',to_jsonb(revision+1)),published_at=clock_timestamp() WHERE tenant_id=$1 AND country='IN'`, f.tenant); err != nil {
			t.Fatal(err)
		}
		result := make(chan error, 1)
		go func() {
			_, err := service.RecordConsent(ctx, customer, identity.ConsentUpdate{Purpose: identity.ConsentTermsOfService, PolicyVersion: "terms-v1", Granted: true})
			result <- err
		}()
		waitConsentSourceLock(t, ctx, root, pid, result)
		count(customer, 0)
		if err = blocker.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err = <-result; !errors.Is(err, identity.ErrInvalidInput) {
			t.Fatal("old published version appended after waiting", err)
		}
		count(customer, 0)
		var audits int
		if err = root.QueryRow(ctx, `SELECT count(*) FROM identity.security_events WHERE identity_id=$1 AND event_type='CONSENT_CHANGED'`, customer.Subject).Scan(&audits); err != nil || audits != 0 {
			t.Fatal("rejected consent created an audit receipt", audits, err)
		}
		value, err := service.RecordConsent(ctx, customer, identity.ConsentUpdate{Purpose: identity.ConsentTermsOfService, PolicyVersion: "terms-v2", Granted: true})
		if err != nil || value.Version != 1 || value.PolicyVersion != "terms-v2" || !value.Granted {
			t.Fatal("current policy failed under owner MaxConns1", value, err)
		}
		count(customer, 1)
	})

	t.Run("trusted-session-country-is-used-even-after-a-new-country-login", func(t *testing.T) {
		var providerToken string
		if err := root.QueryRow(ctx, `SELECT provider_subject FROM identity.identities WHERE id=$1`, customer.Subject).Scan(&providerToken); err != nil {
			t.Fatal(err)
		}
		latest, err := f.identity.Exchange(ctx, identity.ExchangeInput{Provider: "firebase", ProviderToken: providerToken, Country: "NG", DeviceID: "synthetic-new-country-session"})
		if err != nil || latest.IdentityID != customer.Subject {
			t.Fatal("could not create the second real country session", err)
		}
		raw, _ := json.Marshal(map[string]any{"tenant_id": f.tenant, "country": "NG", "revision": 1, "consent_policies": []map[string]any{{"purpose": "TERMS_OF_SERVICE", "policy_version": "ng-terms-v1", "required": true}}})
		if _, err = root.Exec(ctx, `INSERT INTO configuration.snapshots(tenant_id,country,revision,document,published_at) VALUES($1,'NG',1,$2,clock_timestamp())`, f.tenant, raw); err != nil {
			t.Fatal(err)
		}
		forged := customer
		forged.Country = "NG"
		if _, err = service.RecordConsent(ctx, forged, identity.ConsentUpdate{Purpose: identity.ConsentTermsOfService, PolicyVersion: "ng-terms-v1", Granted: true}); !errors.Is(err, identity.ErrForbidden) {
			t.Fatal("trusted session accepted a different country", err)
		}
		if _, err = service.RecordConsent(ctx, customer, identity.ConsentUpdate{Purpose: identity.ConsentTermsOfService, PolicyVersion: "ng-terms-v1", Granted: true}); !errors.Is(err, identity.ErrInvalidInput) {
			t.Fatal("latest country replaced the request's actual session country", err)
		}
		if _, err = service.RecordConsent(ctx, customer, identity.ConsentUpdate{Purpose: identity.ConsentTermsOfService, PolicyVersion: "terms-v2", Granted: true}); err != nil {
			t.Fatal("original IN session incorrectly adopted the latest NG policy", err)
		}
		ng := identity.TrustedIdentity{TenantID: latest.TenantID, Country: latest.Country, Subject: latest.IdentityID, Session: latest.Session.ID}
		if _, err = service.RecordConsent(ctx, ng, identity.ConsentUpdate{Purpose: identity.ConsentTermsOfService, PolicyVersion: "ng-terms-v1", Granted: true}); err != nil {
			t.Fatal("actual NG session could not grant its own published policy", err)
		}
		count(customer, 3)
	})

	t.Run("revocation-while-source-is-locked-rechecks-the-live-session", func(t *testing.T) {
		actor := f.exchange(t, "synthetic-revoked-consent-session")
		blocker, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer blocker.Rollback(ctx)
		var pid int
		if err = blocker.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		if _, err = blocker.Exec(ctx, `UPDATE identity.sessions SET revoked_at=clock_timestamp() WHERE id=$1`, actor.Session); err != nil {
			t.Fatal(err)
		}
		result := make(chan error, 1)
		go func() {
			_, err := service.RecordConsent(ctx, actor, identity.ConsentUpdate{Purpose: identity.ConsentTermsOfService, PolicyVersion: "terms-v2", Granted: true})
			result <- err
		}()
		waitConsentSourceLock(t, ctx, root, pid, result)
		if err = blocker.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err = <-result; !errors.Is(err, identity.ErrSessionInvalid) {
			t.Fatal("session revoked during the lock wait appended consent", err)
		}
		count(actor, 0)
	})

	t.Run("read-revocation-is-not-ready-even-when-rewards-are-off-and-withdrawals-still-work", func(t *testing.T) {
		var rewards *Service // no keyring/award observer: supported rewards-off mode
		handler, err := identity.NewHandler(service, func() bool {
			return repository.Ready(ctx) == nil && policy.RequiredConsentReady(ctx) == nil && (rewards == nil || rewards.Ready(ctx) == nil)
		})
		if err != nil {
			t.Fatal(err)
		}
		ready := func(want int) {
			t.Helper()
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			if recorder.Code != want {
				t.Fatal("readiness did not reflect the actual source grant", recorder.Code, recorder.Body.String())
			}
		}
		ready(http.StatusOK)
		var publishAllowed bool
		if err = f.identityPool.QueryRow(ctx, `SELECT has_table_privilege(current_user,'configuration.registration_reward_heads','INSERT')`).Scan(&publishAllowed); err != nil || publishAllowed {
			t.Fatal("identity unexpectedly has policy publication authority", publishAllowed, err)
		}
		const revoke = `REVOKE SELECT(tenant_id,country,revision,document,published_at) ON configuration.snapshots FROM planext4u_identity_runtime`
		const restore = `GRANT SELECT(tenant_id,country,revision,document,published_at) ON configuration.snapshots TO planext4u_identity_runtime`
		if _, err = root.Exec(ctx, revoke); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if _, err := root.Exec(ctx, restore); err != nil {
				t.Error("restore isolated fixture source grant", err)
			}
		}()
		ready(http.StatusServiceUnavailable)
		if _, err = service.RecordConsent(ctx, customer, identity.ConsentUpdate{Purpose: identity.ConsentPrivacyPolicy, PolicyVersion: "privacy-v1", Granted: true}); !errors.Is(err, identity.ErrProviderUnavailable) {
			t.Fatal("source outage looked like valid consent", err)
		}
		count(customer, 3)
		for _, update := range []identity.ConsentUpdate{{Purpose: identity.ConsentAnalytics, PolicyVersion: "optional-v1", Granted: false}, {Purpose: identity.ConsentTermsOfService, PolicyVersion: "terms-v1", Granted: false}} {
			value, err := service.RecordConsent(ctx, customer, update)
			if err != nil || value.Granted {
				t.Fatal("withdrawal required unavailable policy reads", value, err)
			}
		}
		count(customer, 5)
		if _, err = root.Exec(ctx, restore); err != nil {
			t.Fatal(err)
		}
		ready(http.StatusOK)
		for _, table := range []string{"identity.registration_reward_completions", "wallet.ledger_entries"} {
			var count int
			if err = root.QueryRow(ctx, `SELECT count(*) FROM `+table+` WHERE tenant_id=$1`, f.tenant).Scan(&count); err != nil || count != 0 {
				t.Fatal("consent-only readiness test caused rewards", table, count, err)
			}
		}
		// The old unscoped API stays available for withdrawal, but cannot infer
		// a country from the latest login to grant an account policy.
		if _, err = repository.RecordConsent(ctx, customer.Subject, identity.Consent{EvidenceID: uuid.NewString(), Purpose: identity.ConsentTermsOfService, PolicyVersion: "terms-v2", Granted: true}, time.Now()); !errors.Is(err, identity.ErrProviderUnavailable) {
			t.Fatal("unscoped compatibility API guessed a policy country", err)
		}
	})
}
