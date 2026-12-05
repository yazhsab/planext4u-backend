//go:build integration

package wallet

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

func TestPostgresPointPurchaseConsentSurvivesLockWaitAndLostAcknowledgement(t *testing.T) {
	raw := os.Getenv("POINT_PURCHASE_CONSENT_DATABASE_TEST_URL")
	if raw == "" {
		t.Skip("POINT_PURCHASE_CONSENT_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	root, err := pgxpool.New(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	all, err := migrations.Discover(migrationRoot)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := root.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	err = runner.Up(ctx, all, "all")
	conn.Release()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	application := "p4u-point-consent-" + uuid.NewString()
	cfg.ConnConfig.RuntimeParams["application_name"] = application
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, "SET ROLE planext4u_wallet_runtime")
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	databaseNow := func() time.Time {
		t.Helper()
		var value time.Time
		if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value.UTC()
	}
	var mu sync.Mutex
	now := databaseNow()
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	s, _ := NewPostgresService(pool, clock, RewardPolicy{}, Program{})
	if err := s.PurchaseAuthorizationReady(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := root.Exec(ctx, `ALTER TABLE wallet.ledger_entries DISABLE TRIGGER point_purchase_authorization`); err != nil {
		t.Fatal(err)
	}
	if err := s.PurchaseAuthorizationReady(ctx); !errors.Is(err, ErrConsentUnavailable) {
		t.Fatal("disabled database consent enforcement reported ready", err)
	}
	if _, err := root.Exec(ctx, `ALTER TABLE wallet.ledger_entries ENABLE TRIGGER point_purchase_authorization`); err != nil {
		t.Fatal(err)
	}
	scope := Scope{TenantID: uuid.NewString(), Country: "IN", CustomerID: uuid.NewString()}
	if _, _, err := s.Credit(scope, "point-consent-funding", "TEST", "synthetic-funded-points", 1000, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	t.Run("blocked-first-debit-cannot-cross-expiry", func(t *testing.T) {
		locked, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer locked.Rollback(ctx)
		if _, err := locked.Exec(ctx, `SELECT 1 FROM wallet.accounts WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 FOR UPDATE`, scope.TenantID, scope.Country, scope.CustomerID); err != nil {
			t.Fatal(err)
		}
		expiry := databaseNow().Add(750 * time.Millisecond)
		result := make(chan error, 1)
		go func() {
			_, _, err := s.RedeemBefore(ctx, scope, "blocked-point-consent", "blocked-purchase", 100, expiry)
			result <- err
		}()
		waiting := false
		for stop := time.Now().Add(3 * time.Second); time.Now().Before(stop); {
			if err := root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE application_name=$1 AND wait_event_type='Lock')`, application).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if !waiting {
			t.Fatal("did not observe account-lock wait")
		}
		// The host and database clocks can differ. Observe the enforcing clock
		// cross the original deadline while the actual account lock is still held;
		// a host sleep alone can otherwise release a legitimately unexpired debit.
		crossed := false
		for stop := time.Now().Add(3 * time.Second); time.Now().Before(stop); {
			if err := locked.QueryRow(ctx, `SELECT clock_timestamp() >= $1::timestamptz`, expiry.Add(40*time.Millisecond)).Scan(&crossed); err != nil {
				t.Fatal(err)
			}
			if crossed {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if !crossed {
			t.Fatal("database clock did not cross the original debit deadline while the account remained locked")
		}
		if err := locked.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-result; !errors.Is(err, ErrConsentExpired) {
			t.Fatal("database clock did not reject expired first debit", err)
		}
		var entries, authorizations int
		if err := root.QueryRow(ctx, `SELECT (SELECT count(*) FROM wallet.ledger_entries WHERE tenant_id=$1 AND entry_type='DEBIT'),(SELECT count(*) FROM wallet.point_purchase_authorizations WHERE tenant_id=$1)`, scope.TenantID).Scan(&entries, &authorizations); err != nil || entries != 0 || authorizations != 0 {
			t.Fatal("expired transaction left financial effects", entries, authorizations, err)
		}
	})

	expiry := databaseNow().Add(time.Minute).Truncate(time.Microsecond)
	debit, replay, err := s.RedeemBefore(ctx, scope, "point-consent-original", "point-purchase-original", 200, expiry)
	if err != nil || replay || debit.DeltaPoints != -200 {
		t.Fatal("original debit", debit, replay, err)
	}
	mu.Lock()
	now = expiry.Add(time.Second)
	mu.Unlock()
	restarted, _ := NewPostgresService(pool, clock, RewardPolicy{}, Program{})
	read, replay, err := restarted.RedeemBefore(ctx, scope, "point-consent-original", "point-purchase-original", 200, expiry)
	if err != nil || !replay || read.ID != debit.ID {
		t.Fatal("restart lost-ack replay", read, replay, err)
	}
	if _, _, err := restarted.RedeemBefore(ctx, scope, "point-consent-original", "point-purchase-original", 200, expiry.Add(time.Hour)); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatal("changed original deadline", err)
	}
	if _, _, err := restarted.Redeem(scope, "point-consent-original", "point-purchase-original", 200); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatal("legacy downgrade", err)
	}
	if _, _, err := restarted.RedeemBefore(ctx, scope, "point-consent-fresh-expired", "point-purchase-original", 200, expiry); !errors.Is(err, ErrConsentExpired) {
		t.Fatal("fresh expired authorization", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE wallet.point_purchase_authorizations SET expires_at=expires_at+interval '1 hour' WHERE debit_entry_id=$1`, debit.ID); err == nil {
		t.Fatal("restricted runtime rewrote original deadline")
	}
	a, err := restarted.Account(scope)
	if err != nil || a.Balance != 800 {
		t.Fatal("replay changed financial balance", a, err)
	}

	t.Run("database-time-refuses-backdated-first-effect", func(t *testing.T) {
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		id := uuid.NewString()
		past := databaseNow().Add(-time.Second)
		_, err = tx.Exec(ctx, `INSERT INTO wallet.point_purchase_authorizations(debit_entry_id,tenant_id,country,customer_identity_id,idempotency_key,source_reference,points,request_fingerprint,expires_at) VALUES($1,$2,'IN',$3,'db-deadline-purchase','db-purchase',1,$4,$5)`, id, scope.TenantID, scope.CustomerID, strings.Repeat("d", 64), past)
		if err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(ctx, `INSERT INTO wallet.ledger_entries(id,tenant_id,country,customer_identity_id,entry_type,category,source_reference,delta_points,balance_after,idempotency_key,request_fingerprint,created_at) VALUES($1,$2,'IN',$3,'DEBIT','CHECKOUT_REDEMPTION','db-purchase',-1,799,'db-deadline-purchase',$4,$5)`, id, scope.TenantID, scope.CustomerID, strings.Repeat("d", 64), past.Add(-time.Second))
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.ConstraintName != "point_purchase_consent_deadline" {
			t.Fatal("backdated effect bypassed database time", err)
		}
	})

	for _, direction := range []string{"down", "up"} {
		sql, err := os.ReadFile(filepath.Join(migrationRoot, "wallet", "000008_point_purchase_authorization."+direction+".sql"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := root.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("migration %s: %v", direction, err)
		}
	}
	if err := restarted.PurchaseAuthorizationReady(ctx); err != nil {
		t.Fatal("migration rollback/reapply readiness", err)
	}
}
