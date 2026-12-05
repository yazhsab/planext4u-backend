//go:build integration

package identity

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"testing"
	"time"
)

func deletionDigest() string {
	v := sha256.Sum256([]byte(uuid.NewString()))
	return hex.EncodeToString(v[:])
}

type deletionAuthFixture struct {
	params  StartSessionParams
	account Identity
	session Session
	trusted TrustedIdentity
}

func TestPostgresEffectiveDeletionDeniesCurrentAuthRefreshAndProviderReentry(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "EFFECTIVE_DELETION_DATABASE_TEST_URL")
	config := root.Config().Copy()
	config.MaxConns = 1
	config.MinConns = 0
	config.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, e := c.Exec(ctx, `SET ROLE planext4u_identity_runtime`)
		return e
	}
	pool, e := pgxpool.NewWithConfig(ctx, config)
	if e != nil {
		t.Fatal(e)
	}
	defer pool.Close()
	repo, _ := NewPostgresRepository(pool)
	if e = repo.Ready(ctx); e != nil {
		t.Fatal(e)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := root.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	clock := func() time.Time {
		t.Helper()
		var now time.Time
		if e := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); e != nil {
			t.Fatal(e)
		}
		return now.UTC()
	}
	fresh := func() deletionAuthFixture {
		t.Helper()
		now := clock()
		params := StartSessionParams{TenantID: uuid.NewString(), IdentityID: uuid.NewString(), SessionID: uuid.NewString(), Provider: ProviderIdentity{Provider: "synthetic", Subject: uuid.NewString()}, Country: "IN", DeviceID: "synthetic-private-device", DeviceReference: "synthetic-hash-reference", RefreshDigest: deletionDigest(), Now: now, RefreshExpires: now.Add(24 * time.Hour)}
		account, session, e := repo.StartSession(ctx, params)
		if e != nil {
			t.Fatal(e)
		}
		return deletionAuthFixture{params, account, session, TrustedIdentity{TenantID: params.TenantID, Subject: account.ID, Session: session.ID, Country: "IN"}}
	}
	scheduled := func(f deletionAuthFixture, state string, due time.Time) {
		t.Helper()
		exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,$3,$4,$5)`, uuid.NewString(), f.account.ID, state, due.Add(-time.Hour), due)
	}
	for _, state := range []string{"NONE", "FUTURE", "CANCELLED", "SCHEDULED", "COMPLETED"} {
		t.Run(state, func(t *testing.T) {
			f := fresh()
			if state != "NONE" {
				due := clock().Add(-time.Second)
				status := state
				if state == "FUTURE" {
					status = "SCHEDULED"
					due = clock().Add(time.Hour)
				}
				if state == "COMPLETED" {
					due = clock().Add(time.Hour)
				}
				scheduled(f, status, due)
			}
			denied := state == "SCHEDULED" || state == "COMPLETED"
			stale := f.params.Now.Add(-48 * time.Hour)
			_, _, e := repo.Authenticate(ctx, f.trusted, stale)
			if denied && !errors.Is(e, ErrForbidden) || !denied && e != nil {
				t.Fatal("database deadline did not govern authentication", state, e)
			}
			next := deletionDigest()
			_, _, e = repo.RotateSession(ctx, RotateSessionParams{CurrentDigest: f.params.RefreshDigest, NextDigest: next, Now: stale})
			if denied && !errors.Is(e, ErrForbidden) || !denied && e != nil {
				t.Fatal("refresh authority", state, e)
			}
			p := f.params
			p.IdentityID = uuid.NewString()
			p.SessionID = uuid.NewString()
			p.RefreshDigest = deletionDigest()
			p.Now = stale
			p.RefreshExpires = f.params.RefreshExpires
			_, _, e = repo.StartSession(ctx, p)
			if denied && !errors.Is(e, ErrForbidden) || !denied && e != nil {
				t.Fatal("existing-provider identity resurrection", state, e)
			}
			if denied {
				var sessions int
				if e = root.QueryRow(ctx, `SELECT count(*) FROM identity.sessions WHERE identity_id=$1`, f.account.ID).Scan(&sessions); e != nil || sessions != 1 {
					t.Fatal("denied exchange created session", sessions, e)
				}
				if _, e = repo.RecordTrustedConsent(ctx, f.trusted, Consent{EvidenceID: uuid.NewString(), Purpose: ConsentAnalytics, Granted: true, PolicyVersion: "synthetic-v1"}, stale); !errors.Is(e, ErrForbidden) {
					t.Fatal("post-deletion consent append", e)
				}
			}
			wrong := f.trusted
			wrong.Session = uuid.NewString()
			if _, _, e = repo.Authenticate(ctx, wrong, stale); !errors.Is(e, ErrSessionInvalid) {
				t.Fatal("unknown session", e)
			}
			wrong = f.trusted
			wrong.TenantID = uuid.NewString()
			if _, _, e = repo.Authenticate(ctx, wrong, stale); !errors.Is(e, ErrForbidden) {
				t.Fatal("foreign tenant", e)
			}
			p.TenantID = uuid.NewString()
			p.IdentityID = uuid.NewString()
			p.SessionID = uuid.NewString()
			p.RefreshDigest = deletionDigest()
			if other, _, e := repo.StartSession(ctx, p); e != nil || other.ID == f.account.ID {
				t.Fatal("provider association crossed tenant", e)
			}
		})
	}
	wait := func(t *testing.T, pid int, result <-chan error) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			select {
			case e := <-result:
				t.Fatal("returned before actual source wait", e)
			default:
			}
			var yes bool
			if e := root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid() AND wait_event_type='Lock' AND $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&yes); e != nil {
				t.Fatal(e)
			}
			if yes {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("no actual lock wait observed")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	for _, operation := range []string{"authenticate", "refresh", "exchange"} {
		t.Run("database-clock-after-source-wait-"+operation, func(t *testing.T) {
			f := fresh()
			scheduled(f, "SCHEDULED", clock().Add(250*time.Millisecond))
			blocker, e := root.Begin(ctx)
			if e != nil {
				t.Fatal(e)
			}
			defer blocker.Rollback(ctx)
			var pid int
			if e = blocker.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); e != nil {
				t.Fatal(e)
			}
			if _, e = blocker.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "commercialgeo:"+f.params.TenantID); e != nil {
				t.Fatal(e)
			}
			next := deletionDigest()
			result := make(chan error, 1)
			go func() {
				switch operation {
				case "authenticate":
					_, _, e := repo.Authenticate(ctx, f.trusted, f.params.Now)
					result <- e
				case "refresh":
					_, _, e := repo.RotateSession(ctx, RotateSessionParams{CurrentDigest: f.params.RefreshDigest, NextDigest: next, Now: f.params.Now})
					result <- e
				case "exchange":
					p := f.params
					p.IdentityID = uuid.NewString()
					p.SessionID = uuid.NewString()
					p.RefreshDigest = next
					_, _, e := repo.StartSession(ctx, p)
					result <- e
				}
			}()
			wait(t, pid, result)
			if _, e = blocker.Exec(ctx, `SELECT pg_sleep(0.3)`); e != nil {
				t.Fatal(e)
			}
			if e = blocker.Commit(ctx); e != nil {
				t.Fatal(e)
			}
			if e = <-result; !errors.Is(e, ErrForbidden) {
				t.Fatal("wait crossed deletion deadline", e)
			}
			var count int
			if e = root.QueryRow(ctx, `SELECT count(*) FROM identity.refresh_tokens WHERE digest=$1`, next).Scan(&count); e != nil || count != 0 {
				t.Fatal("late authority persisted", count, e)
			}
		})
	}
	t.Run("deadline-crossed-after-original-authorization-rolls-back-new-token", func(t *testing.T) {
		f := fresh()
		scheduled(f, "SCHEDULED", clock().Add(250*time.Millisecond))
		blocker, e := root.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer blocker.Rollback(ctx)
		if _, e = blocker.Exec(ctx, `LOCK TABLE identity.security_events IN ACCESS EXCLUSIVE MODE`); e != nil {
			t.Fatal(e)
		}
		var pid int
		_ = blocker.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid)
		next := deletionDigest()
		result := make(chan error, 1)
		go func() {
			_, _, e := repo.RotateSession(ctx, RotateSessionParams{CurrentDigest: f.params.RefreshDigest, NextDigest: next, Now: f.params.Now})
			result <- e
		}()
		wait(t, pid, result)
		if _, e = blocker.Exec(ctx, `SELECT pg_sleep(0.3)`); e != nil {
			t.Fatal(e)
		}
		if e = blocker.Commit(ctx); e != nil {
			t.Fatal(e)
		}
		if e = <-result; !errors.Is(e, ErrForbidden) {
			t.Fatal("final deadline recheck missing", e)
		}
		var state string
		if e = root.QueryRow(ctx, `SELECT status FROM identity.refresh_tokens WHERE digest=$1`, f.params.RefreshDigest).Scan(&state); e != nil || state != "ACTIVE" {
			t.Fatal("denied rotation partially committed", state, e)
		}
		var exists bool
		_ = root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM identity.refresh_tokens WHERE digest=$1)`, next).Scan(&exists)
		if exists {
			t.Fatal("late refresh receipt persisted")
		}
	})
	t.Run("current-deletion-source-change-is-rechecked-after-wait", func(t *testing.T) {
		f := fresh()
		blocker, e := root.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer blocker.Rollback(ctx)
		if _, e = blocker.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "commercialgeo:"+f.params.TenantID); e != nil {
			t.Fatal(e)
		}
		var pid int
		_ = blocker.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid)
		result := make(chan error, 1)
		go func() { _, _, e := repo.Authenticate(ctx, f.trusted, f.params.Now); result <- e }()
		wait(t, pid, result)
		if _, e = blocker.Exec(ctx, `INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,'COMPLETED',clock_timestamp(),clock_timestamp()+interval '1 day')`, uuid.NewString(), f.account.ID); e != nil {
			t.Fatal(e)
		}
		if e = blocker.Commit(ctx); e != nil {
			t.Fatal(e)
		}
		if e = <-result; !errors.Is(e, ErrForbidden) {
			t.Fatal("stale deletion snapshot used", e)
		}
	})
	t.Run("source-outage-and-readiness-do-not-look-like-an-active-account", func(t *testing.T) {
		f := fresh()
		exec(`REVOKE SELECT ON identity.account_deletion_requests FROM planext4u_identity_runtime`)
		defer exec(`GRANT SELECT ON identity.account_deletion_requests TO planext4u_identity_runtime`)
		if e = repo.Ready(ctx); e == nil {
			t.Fatal("readiness ignored deletion authority outage")
		}
		if _, _, e = repo.Authenticate(ctx, f.trusted, f.params.Now); e == nil || errors.Is(e, ErrForbidden) {
			t.Fatal("source error became authorized or fabricated deletion", e)
		}
	})
	t.Run("refresh-and-revocation-share-lock-order", func(t *testing.T) {
		f := fresh()
		second, e := pgxpool.NewWithConfig(ctx, config.Copy())
		if e != nil {
			t.Fatal(e)
		}
		defer second.Close()
		other, _ := NewPostgresRepository(second)
		bounded, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		result := make(chan error, 2)
		go func() {
			_, _, e := repo.RotateSession(bounded, RotateSessionParams{CurrentDigest: f.params.RefreshDigest, NextDigest: deletionDigest(), Now: f.params.Now})
			result <- e
		}()
		go func() { result <- other.RevokeByRefresh(bounded, f.params.RefreshDigest, f.params.Now) }()
		for range 2 {
			if e := <-result; e != nil && !errors.Is(e, ErrRefreshInvalid) && !errors.Is(e, ErrRefreshReuse) {
				t.Fatal("concurrent revoke/refresh failed", e)
			}
		}
		if _, _, e = repo.Authenticate(ctx, f.trusted, f.params.Now); !errors.Is(e, ErrSessionInvalid) {
			t.Fatal("revoked family still authenticated", e)
		}
	})
	for _, operation := range []string{"exchange", "refresh"} {
		t.Run("effective-deletion-during-token-issuance-"+operation, func(t *testing.T) {
			tenant := uuid.NewString()
			hasher, _ := NewHMACRefreshHasher([]byte("synthetic-deletion-boundary-key-32-bytes" + tenant))
			issuer := &deletionBoundaryIssuer{}
			svc, e := NewService(ServiceConfig{TenantID: tenant, AllowedCountries: []string{"IN"}, SessionTTL: 24 * time.Hour, Repository: repo, ProviderVerifier: &staticProviderVerifier{}, TokenIssuer: issuer, RefreshFactory: &testRefreshFactory{}, RefreshHasher: hasher, Now: clock, IDFactory: func(string) (string, error) { return uuid.NewString(), nil }})
			if e != nil {
				t.Fatal(e)
			}
			input := ExchangeInput{Provider: "local", ProviderToken: "synthetic-current-provider-token", DeviceID: "synthetic-device", Country: "IN"}
			first, e := svc.Exchange(ctx, input)
			if e != nil {
				t.Fatal(e)
			}
			issuer.before = func(p Principal) {
				if pool.Stat().AcquiredConns() != 0 {
					t.Error("issuer retained owner transaction")
				}
				exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,'COMPLETED',clock_timestamp(),clock_timestamp()+interval '1 day')`, uuid.NewString(), p.Subject)
			}
			var result Authentication
			if operation == "exchange" {
				input.DeviceID = "another-device"
				result, e = svc.Exchange(ctx, input)
			} else {
				result, e = svc.Refresh(ctx, first.Tokens.RefreshToken)
			}
			if !errors.Is(e, ErrForbidden) || result.Tokens.AccessToken != "" || result.Tokens.RefreshToken != "" {
				t.Fatal("late authentication response", e)
			}
		})
	}
	if pool.Stat().AcquiredConns() != 0 {
		t.Fatal(fmt.Sprintf("owner connection retained: %d", pool.Stat().AcquiredConns()))
	}
}
