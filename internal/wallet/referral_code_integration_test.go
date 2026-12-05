//go:build integration

package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

func TestPostgresReferralCodesRemainOwnedAcrossCollisionConcurrencyAndLegacyReplay(t *testing.T) {
	dsn := os.Getenv("REFERRAL_CODE_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("REFERRAL_CODE_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	root, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	path := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if path == "" {
		path = "../../migrations"
	}
	all, err := migrations.Discover(path)
	if err != nil {
		t.Fatal(err)
	}
	c, err := root.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(c.Conn())
	err = runner.Up(ctx, all, "all")
	c.Release()
	if err != nil {
		t.Fatal(err)
	}
	cfg := root.Config()
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, e := c.Exec(ctx, `SET ROLE planext4u_wallet_runtime`)
		return e
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	now := time.Now().UTC()
	clock := func() time.Time { return now }
	s, _ := NewPostgresService(pool, clock, RewardPolicy{}, Program{ReferralBaseURL: "https://example.test/ref"})
	old := Scope{TenantID: uuid.NewString(), Country: "IN", CustomerID: uuid.NewString()}
	fresh := old
	fresh.CustomerID = uuid.NewString()
	const legacy = "P4UDEADBEEF"
	if _, err = pool.Exec(ctx, `INSERT INTO wallet.referral_codes(code,tenant_id,country,customer_identity_id,created_at) VALUES($1,$2,$3,$4,$5)`, legacy, old.TenantID, old.Country, old.CustomerID, now); err != nil {
		t.Fatal(err)
	}
	t.Run("collision-retries-without-stealing-legacy-owner", func(t *testing.T) {
		tx, e := pool.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer tx.Rollback(ctx)
		calls := 0
		code, e := ensureOwnedReferralCode(ctx, tx, fresh, now, func() (string, error) {
			calls++
			if calls == 1 {
				return legacy, nil
			}
			return "P4UINDEPENDENTCODE01", nil
		})
		if e != nil || code == legacy || calls != 2 {
			t.Fatal(code, calls, e)
		}
		if e = tx.Commit(ctx); e != nil {
			t.Fatal(e)
		}
		profile, e := s.referralProfile(old, true)
		if e != nil || profile.Code != legacy {
			t.Fatal("owned legacy code changed", profile, e)
		}
		restarted, _ := NewPostgresService(pool, clock, RewardPolicy{}, Program{})
		again, e := restarted.referralProfile(fresh, true)
		if e != nil || again.Code != code {
			t.Fatal("persisted allocation lost", again, e)
		}
	})
	t.Run("bounded-collision-fails-without-displaying-another-owner", func(t *testing.T) {
		owner := fresh
		owner.CustomerID = uuid.NewString()
		tx, e := pool.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer tx.Rollback(ctx)
		calls := 0
		code, e := ensureOwnedReferralCode(ctx, tx, owner, now, func() (string, error) { calls++; return legacy, nil })
		if !errors.Is(e, ErrRewardNotEligible) || code != "" || calls != 8 {
			t.Fatal(code, calls, e)
		}
	})
	t.Run("concurrent-profile-creation-returns-one-owned-code", func(t *testing.T) {
		owner := fresh
		owner.CustomerID = uuid.NewString()
		codes := make(chan string, 8)
		errs := make(chan error, 8)
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				v, e := s.Experience(owner)
				if e != nil {
					errs <- e
				} else {
					codes <- v.Referral.Code
				}
			}()
		}
		wg.Wait()
		close(codes)
		close(errs)
		for e := range errs {
			t.Fatal(e)
		}
		var first string
		for code := range codes {
			if first == "" {
				first = code
			}
			if code != first {
				t.Fatal("profile allocation raced", first, code)
			}
		}
		var found string
		if e := pool.QueryRow(ctx, `SELECT customer_identity_id::text FROM wallet.referral_codes WHERE code=$1`, first).Scan(&found); e != nil || found != owner.CustomerID {
			t.Fatal(found, e)
		}
	})
	t.Run("scoped-apply-and-old-replay-never-return-unowned-code", func(t *testing.T) {
		other := fresh
		other.TenantID = uuid.NewString()
		if _, _, e := s.ApplyReferral(other, "cross-tenant-referral-request", legacy); !errors.Is(e, ErrRewardNotEligible) {
			t.Fatal("cross tenant applied", e)
		}
		other = fresh
		other.Country = "NG"
		if _, _, e := s.ApplyReferral(other, "cross-country-referral-request", legacy); !errors.Is(e, ErrRewardNotEligible) {
			t.Fatal("cross country applied", e)
		}
		profile, replay, e := s.ApplyReferral(fresh, "owned-referral-legacy-replay", legacy)
		if e != nil || replay || profile.Code == legacy {
			t.Fatal(profile, replay, e)
		}
		// Preserve a historical response affected by the old code collision. Its
		// forensic row remains unchanged, but the public replay must read ownership.
		forged := profile
		forged.Code = legacy
		forged.ShareURL = "https://example.test/ref/" + legacy
		raw, _ := json.Marshal(forged)
		if _, e = pool.Exec(ctx, `UPDATE wallet.referral_requests SET response_payload=$1 WHERE tenant_id=$2 AND country=$3 AND customer_identity_id=$4 AND idempotency_key='owned-referral-legacy-replay'`, raw, fresh.TenantID, fresh.Country, fresh.CustomerID); e != nil {
			t.Fatal(e)
		}
		current, replay, e := s.ApplyReferral(fresh, "owned-referral-legacy-replay", legacy)
		if e != nil || !replay || current.Code != profile.Code || current.ShareURL != profile.ShareURL {
			t.Fatal("unowned historical code leaked", current, replay, e)
		}
	})
}
