//go:build integration

package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

func TestPostgresDeletionLifecycleUsesLiveSessionDatabaseDeadlineAndExactOwnedRequest(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "DELETION_LIFECYCLE_DATABASE_TEST_URL")
	cfg := root.Config().Copy()
	cfg.MaxConns = 1
	cfg.MinConns = 0
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, e := c.Exec(ctx, `SET ROLE planext4u_identity_runtime`)
		return e
	}
	pool, e := pgxpool.NewWithConfig(ctx, cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer pool.Close()
	repo, _ := NewPostgresRepository(pool)
	now := func() time.Time {
		t.Helper()
		var n time.Time
		if e := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&n); e != nil {
			t.Fatal(e)
		}
		return n.UTC()
	}
	fresh := func() TrustedIdentity {
		t.Helper()
		n := now()
		p := StartSessionParams{TenantID: uuid.NewString(), IdentityID: uuid.NewString(), SessionID: uuid.NewString(), Provider: ProviderIdentity{Provider: "synthetic", Subject: uuid.NewString()}, Country: "IN", DeviceID: "synthetic-deletion-device", DeviceReference: "synthetic-deletion-reference", RefreshDigest: deletionDigest(), Now: n, RefreshExpires: n.Add(time.Hour)}
		a, s, e := repo.StartSession(ctx, p)
		if e != nil {
			t.Fatal(e)
		}
		return TrustedIdentity{TenantID: p.TenantID, Subject: a.ID, Session: s.ID, Country: "IN"}
	}
	schedule := func(tr TrustedIdentity) DeletionRequest {
		t.Helper()
		d, e := repo.RequestTrustedDeletion(ctx, tr, DeletionRequest{ID: uuid.NewString(), Reason: "Synthetic self request", RequestedAt: now().Add(-time.Hour)})
		if e != nil {
			t.Fatal(e)
		}
		return d
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := root.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	t.Run("stable schedules current status exact owner and one cancellation receipt", func(t *testing.T) {
		tr := fresh()
		empty, e := repo.CurrentDeletion(ctx, tr, now())
		if e != nil || empty.Request != nil {
			t.Fatal(empty, e)
		}
		before := now()
		d := schedule(tr)
		if d.RequestedAt.Before(before) || d.EffectiveAt.Sub(d.RequestedAt) != 30*24*time.Hour {
			t.Fatal("application clock changed schedule", d)
		}
		replay, e := repo.RequestTrustedDeletion(ctx, tr, DeletionRequest{ID: uuid.NewString(), Reason: "Changed reason", RequestedAt: now().Add(24 * time.Hour)})
		if e != nil || replay.ID != d.ID || replay.EffectiveAt != d.EffectiveAt || replay.Reason != "Changed reason" {
			t.Fatal("replay changed terms", replay, e)
		}
		other := fresh()
		if _, e = repo.CancelDeletion(ctx, other, d.ID, now()); !errors.Is(e, ErrNotFound) {
			t.Fatal("foreign request disclosed", e)
		}
		tamper := tr
		tamper.Country = "NG"
		if _, e = repo.CancelDeletion(ctx, tamper, d.ID, now()); !errors.Is(e, ErrForbidden) {
			t.Fatal("wrong country session", e)
		}
		tamper = tr
		tamper.TenantID = other.TenantID
		if _, e = repo.CurrentDeletion(ctx, tamper, now()); !errors.Is(e, ErrForbidden) {
			t.Fatal("wrong tenant", e)
		}
		cancelled, e := repo.CancelDeletion(ctx, tr, d.ID, now())
		if e != nil || cancelled.Status != "CANCELLED" || cancelled.EffectiveAt != d.EffectiveAt {
			t.Fatal(cancelled, e)
		}
		// A new repository/process may replay the exact original acknowledgement.
		restarted, _ := NewPostgresRepository(pool)
		again, e := restarted.CancelDeletion(ctx, tr, d.ID, now())
		if e != nil || again != cancelled {
			t.Fatal(again, e)
		}
		var n int
		if e = root.QueryRow(ctx, `SELECT count(*)FROM identity.security_events WHERE identity_id=$1 AND event_type='ACCOUNT_DELETION_CANCELLED'`, tr.Subject).Scan(&n); e != nil || n != 1 {
			t.Fatal("audit replay", n, e)
		}
		next := schedule(tr)
		if next.ID == d.ID || !next.EffectiveAt.After(d.EffectiveAt) {
			t.Fatal(next)
		}
		status, e := repo.CurrentDeletion(ctx, tr, now())
		if e != nil || status.Request == nil || status.Request.ID != next.ID {
			t.Fatal(status, e)
		}
		again, e = restarted.CancelDeletion(ctx, tr, d.ID, now())
		if e != nil || again != cancelled {
			t.Fatal("old replay modified new schedule", again, e)
		}
		var state string
		root.QueryRow(ctx, `SELECT status FROM identity.account_deletion_requests WHERE id=$1`, next.ID).Scan(&state)
		if state != "SCHEDULED" {
			t.Fatal(state)
		}
	})
	for _, kind := range []string{"deadline-after-tenant-wait", "revocation-after-tenant-wait", "completed", "expired"} {
		t.Run(kind, func(t *testing.T) {
			tr := fresh()
			d := schedule(tr)
			if kind == "completed" {
				exec(`UPDATE identity.account_deletion_requests SET status='COMPLETED' WHERE id=$1`, d.ID)
				if _, e = repo.CancelDeletion(ctx, tr, d.ID, now()); !errors.Is(e, ErrForbidden) {
					t.Fatal(e)
				}
				return
			}
			if kind == "expired" {
				exec(`UPDATE identity.sessions SET refresh_expires_at=clock_timestamp()+interval '100 milliseconds' WHERE id=$1`, tr.Session)
				time.Sleep(150 * time.Millisecond)
				if _, e = repo.CancelDeletion(ctx, tr, d.ID, now()); !errors.Is(e, ErrSessionInvalid) {
					t.Fatal(e)
				}
				return
			}
			if kind == "deadline-after-tenant-wait" {
				exec(`UPDATE identity.account_deletion_requests SET requested_at=clock_timestamp()-interval '1 hour',effective_at=clock_timestamp()+interval '1 second' WHERE id=$1`, d.ID)
			}
			lock, e := root.Begin(ctx)
			if e != nil {
				t.Fatal(e)
			}
			defer lock.Rollback(ctx)
			if e = identityAuthenticationGate(ctx, lock, tr.TenantID, true); e != nil {
				t.Fatal(e)
			}
			var pid int32
			if e = pool.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); e != nil {
				t.Fatal(e)
			}
			done := make(chan error, 1)
			go func() {
				_, e := repo.CancelDeletion(ctx, tr, d.ID, time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC))
				done <- e
			}()
			waiting := false
			until := time.Now().Add(2 * time.Second)
			for time.Now().Before(until) {
				var event *string
				if e = root.QueryRow(ctx, `SELECT wait_event FROM pg_stat_activity WHERE pid=$1`, pid).Scan(&event); e != nil {
					t.Fatal(e)
				}
				if event != nil && strings.EqualFold(*event, "advisory") {
					waiting = true
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			if !waiting {
				t.Fatal("cancellation never waited on authority lock")
			}
			if kind == "deadline-after-tenant-wait" {
				if _, e = lock.Exec(ctx, `SELECT pg_sleep(1.1)`); e != nil {
					t.Fatal(e)
				}
			} else {
				if _, e = lock.Exec(ctx, `UPDATE identity.sessions SET revoked_at=clock_timestamp() WHERE id=$1`, tr.Session); e != nil {
					t.Fatal(e)
				}
			}
			if e = lock.Commit(ctx); e != nil {
				t.Fatal(e)
			}
			err := <-done
			want := ErrForbidden
			if kind == "revocation-after-tenant-wait" {
				want = ErrSessionInvalid
			}
			if !errors.Is(err, want) {
				t.Fatal("post-wait authority", err, want)
			}
			var state string
			root.QueryRow(ctx, `SELECT status FROM identity.account_deletion_requests WHERE id=$1`, d.ID).Scan(&state)
			if state != "SCHEDULED" {
				t.Fatal("denial changed request", state)
			}
		})
	}
	t.Run("audit outage rolls back schedule and cancellation", func(t *testing.T) {
		tr := fresh()
		exec(`REVOKE INSERT ON identity.security_events FROM planext4u_identity_runtime`)
		defer exec(`GRANT INSERT ON identity.security_events TO planext4u_identity_runtime`)
		_, e := repo.RequestTrustedDeletion(ctx, tr, DeletionRequest{ID: uuid.NewString(), RequestedAt: now()})
		if e == nil {
			t.Fatal("schedule survived missing receipt grant")
		}
		var n int
		root.QueryRow(ctx, `SELECT count(*)FROM identity.account_deletion_requests WHERE identity_id=$1`, tr.Subject).Scan(&n)
		if n != 0 {
			t.Fatal("partial schedule", n)
		}
		exec(`GRANT INSERT ON identity.security_events TO planext4u_identity_runtime`)
		d := schedule(tr)
		exec(`REVOKE INSERT ON identity.security_events FROM planext4u_identity_runtime`)
		if _, e = repo.CancelDeletion(ctx, tr, d.ID, now()); e == nil {
			t.Fatal("cancel survived missing audit grant")
		}
		var state string
		root.QueryRow(ctx, `SELECT status FROM identity.account_deletion_requests WHERE id=$1`, d.ID).Scan(&state)
		if state != "SCHEDULED" {
			t.Fatal(fmt.Sprintf("partial cancellation %s", state))
		}
	})
}
