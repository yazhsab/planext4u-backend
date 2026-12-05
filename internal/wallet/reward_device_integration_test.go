//go:build integration

package wallet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

func TestPostgresRewardDeviceBudgetSerializesDifferentAccounts(t *testing.T) {
	dsn := os.Getenv("WALLET_REWARD_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("WALLET_REWARD_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	owner, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	root := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if root == "" {
		root = "../../migrations"
	}
	all, err := migrations.Discover(root)
	if err != nil {
		t.Fatal(err)
	}
	connection, err := owner.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(connection.Conn())
	err = runner.Up(ctx, all, "all")
	connection.Release()
	if err != nil {
		t.Fatal(err)
	}
	configuration, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	configuration.AfterConnect = func(ctx context.Context, connection *pgx.Conn) error {
		_, err := connection.Exec(ctx, "SET ROLE planext4u_wallet_runtime")
		return err
	}
	runtime, err := pgxpool.NewWithConfig(ctx, configuration)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	now := time.Now().UTC().Truncate(time.Second)
	service, err := NewPostgresService(runtime, func() time.Time { return now }, RewardPolicy{DailyDeviceCap: 10}, Program{})
	if err != nil {
		t.Fatal(err)
	}
	tenant, device := uuid.NewString(), "shared-verified-device"
	digest := sha256.Sum256([]byte(device))
	lockKey := "wallet-engagement-device:" + tenant + ":IN:" + hex.EncodeToString(digest[:])
	hold, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback(ctx)
	if _, err = hold.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, lockKey); err != nil {
		t.Fatal(err)
	}
	type result struct {
		scope          Scope
		key, reference string
		entry          LedgerEntry
		err            error
	}
	results := make(chan result, 2)
	for index := 0; index < 2; index++ {
		scope := Scope{TenantID: tenant, Country: "IN", CustomerID: uuid.NewString()}
		key, reference := "reward-"+uuid.NewString(), "engagement-"+uuid.NewString()
		go func() {
			entry, _, err := service.RewardEngagement(scope, key, reference, device, 6, now.Add(time.Hour))
			results <- result{scope, key, reference, entry, err}
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	waiters := 0
	for time.Now().Before(deadline) {
		if err = owner.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event='advisory' AND query LIKE '/* wallet engagement device budget */%'`).Scan(&waiters); err != nil {
			t.Fatal(err)
		}
		if waiters == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if waiters != 2 {
		t.Fatalf("different accounts did not share the device budget lock: %d", waiters)
	}
	if err = hold.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var winner result
	accepted, rejected := 0, 0
	for index := 0; index < 2; index++ {
		value := <-results
		if value.err == nil {
			accepted++
			winner = value
		} else if errors.Is(value.err, ErrRewardNotEligible) {
			rejected++
		} else {
			t.Fatal(value.err)
		}
	}
	if accepted != 1 || rejected != 1 {
		t.Fatalf("shared device budget overspent: accepted %d rejected %d", accepted, rejected)
	}
	var total int64
	if err = owner.QueryRow(ctx, `SELECT COALESCE(sum(awarded_points),0) FROM wallet.reward_claims WHERE tenant_id=$1 AND country='IN'`, tenant).Scan(&total); err != nil || total != 6 {
		t.Fatalf("unexpected reward credits: %d %v", total, err)
	}
	restarted, _ := NewPostgresService(runtime, func() time.Time { return now }, RewardPolicy{DailyDeviceCap: 10}, Program{})
	entry, replay, err := restarted.RewardEngagement(winner.scope, winner.key, winner.reference, device, 6, now.Add(time.Hour))
	if err != nil || !replay || entry.ID != winner.entry.ID {
		t.Fatalf("exact replay consumed another budget: %+v %t %v", entry, replay, err)
	}
	other := Scope{TenantID: tenant, Country: "NG", CustomerID: uuid.NewString()}
	if _, _, err = restarted.RewardEngagement(other, "reward-"+uuid.NewString(), "engagement-"+uuid.NewString(), device, 6, now.Add(time.Hour)); err != nil {
		t.Fatalf("country-scoped device budgets interfered: %v", err)
	}
}
