//go:build integration

package onboardingreward

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

// Called by the existing required policy gate, so the full authority matrix
// always exercises publication/enrollment clock agreement without a skip path.
func testRegistrationPublicationDatabaseClock(t *testing.T, ctx context.Context, root *pgxpool.Pool) {
	dbNow := func() time.Time {
		t.Helper()
		var n time.Time
		if e := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&n); e != nil {
			t.Fatal(e)
		}
		return n.UTC()
	}
	for _, offset := range []time.Duration{-2 * time.Hour, 0, 2 * time.Hour} {
		t.Run("publication-clock-"+offset.String(), func(t *testing.T) {
			f := newRewardFixture(t, ctx, root)
			admin := rewardRuntime(t, ctx, root, "planext4u_admin_runtime")
			cfg := admin.Config().Copy()
			cfg.MaxConns = 1
			cfg.MinConns = 0
			single, e := pgxpool.NewWithConfig(ctx, cfg)
			if e != nil {
				t.Fatal(e)
			}
			defer single.Close()
			f.policy, _ = NewPolicyService(single, func() time.Time { return time.Now().Add(offset) })
			legacy := f.exchange(t, "before-database-publication")
			before := dbNow()
			f.publish(t)
			after := dbNow()
			p, _, e := currentPolicySnapshot(ctx, f.identityPool, wallet.Scope{TenantID: f.tenant, Country: "IN"})
			if e != nil || p.PublishedAt.Before(before) || p.PublishedAt.After(after) || !p.EligibleCreatedFrom.Equal(p.PublishedAt) {
				t.Fatal("host clock changed observed publication boundary", offset, p.PublishedAt.Sub(before), p.EligibleCreatedFrom.Sub(p.PublishedAt), e)
			}
			customer := f.exchange(t, "after-database-publication")
			f.consent(t, customer)
			v, e := f.service.Register(ctx, customer)
			if e != nil || v.WelcomePoints != 10 || v.State != "SETTLED" {
				t.Fatal("new database-observed registration excluded", offset, v, e)
			}
			f.balance(t, customer, 10)
			f.consent(t, legacy)
			if _, e = f.service.Register(ctx, legacy); !errors.Is(e, ErrIneligible) {
				t.Fatal("old registration retroactively enrolled", offset, e)
			}
		})
	}
	t.Run("explicit-cutoff-is-checked-after-publication-lock-wait", func(t *testing.T) {
		f := newRewardFixture(t, ctx, root)
		f.policy.clock = func() time.Time { return time.Now().Add(-24 * time.Hour) }
		f.input.EligibleCreatedFrom = dbNow().Add(250 * time.Millisecond).Truncate(time.Microsecond)
		raw, _ := json.Marshal(f.input)
		a := Authorization{TenantID: f.tenant, Country: "IN", ChangeID: uuid.NewString(), RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Synthetic explicit enrollment cutoff after lock wait"}
		tx, e := root.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer tx.Rollback(ctx)
		if e = scopeLock(ctx, tx, f.tenant, true); e != nil {
			t.Fatal(e)
		}
		done := make(chan error, 1)
		go func() { done <- f.policy.Apply(ctx, a, PublishPolicy, uuid.NewString(), raw) }()
		waiting := false
		until := time.Now().Add(2 * time.Second)
		for time.Now().Before(until) {
			if e = root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid() AND wait_event='advisory' AND query LIKE '%pg_advisory_xact_lock%')`).Scan(&waiting); e != nil {
				t.Fatal(e)
			}
			if waiting {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if !waiting {
			t.Fatal("publication did not wait on its authority lock")
		}
		for dbNow().Before(f.input.EligibleCreatedFrom.Add(time.Microsecond)) {
			time.Sleep(5 * time.Millisecond)
		}
		if e = tx.Commit(ctx); e != nil {
			t.Fatal(e)
		}
		if e = <-done; !errors.Is(e, ErrInvalid) {
			t.Fatal("lock wait backdated explicit enrollment cutoff", e)
		}
		var count int
		if e = root.QueryRow(ctx, `SELECT count(*) FROM configuration.registration_reward_heads WHERE tenant_id=$1`, f.tenant).Scan(&count); e != nil || count != 0 {
			t.Fatal("rejected policy left enrollment authority", count, e)
		}
	})
}
