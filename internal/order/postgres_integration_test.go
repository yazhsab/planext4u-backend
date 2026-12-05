//go:build integration

package order

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPostgresOrderLifecycleReplayNotificationsAndIsolation(t *testing.T) {
	databaseURL := os.Getenv("ORDER_DATABASE_TEST_URL")
	if databaseURL == "" {
		t.Skip("ORDER_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `DROP SCHEMA IF EXISTS ordering CASCADE`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_, _ = pool.Exec(cleanup, `DROP SCHEMA IF EXISTS ordering CASCADE`)
	})
	for _, path := range []string{
		"../../migrations/platform/000001_service_roles.up.sql",
		"../../migrations/platform/000003_transaction_roles.up.sql",
		"../../migrations/ordering/000001_ordering.up.sql",
		"../../migrations/ordering/000002_durable_lifecycle.up.sql",
		"../../migrations/ordering/000003_rejection_compensation.up.sql",
		"../../migrations/ordering/000004_merchant_shipments.up.sql", "../../migrations/ordering/000005_return_recovery.up.sql", "../../migrations/ordering/000006_cancellation_recovery.up.sql",
	} {
		migration, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if _, applyErr := pool.Exec(ctx, string(migration)); applyErr != nil {
			t.Fatalf("apply %s: %v", path, applyErr)
		}
	}
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	notifier := &postgresOrderNotifier{failures: 1}
	service, err := NewPostgresServiceWithNotifier(pool, func() time.Time { return now }, notifier)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	scope := Scope{TenantID: postgresOrderTenantOne, Country: "IN", CustomerID: postgresOrderCustomerOne}
	created, replay, err := service.Create(scope, "order-create-postgres-001", orderSnapshot(), true)
	if err != nil || replay || created.Status != StatusPlaced || created.Revision != 1 {
		t.Fatalf("created=%#v replay=%t err=%v", created, replay, err)
	}
	restarted, _ := NewPostgresServiceWithNotifier(pool, func() time.Time { return now }, notifier)
	replayed, replay, err := restarted.Create(scope, "order-create-postgres-001", orderSnapshot(), true)
	if err != nil || !replay || replayed.ID != created.ID || len(replayed.Timeline) != 1 {
		t.Fatalf("create replay=%#v replay=%t err=%v", replayed, replay, err)
	}
	if _, _, err := restarted.Create(scope, "order-create-postgres-001", orderSnapshot(), false); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("create conflict=%v", err)
	}

	results := make(chan error, 2)
	var wait sync.WaitGroup
	for index, reason := range []string{"Vendor accepted one", "Vendor accepted two"} {
		wait.Add(1)
		go func(index int, reason string) {
			defer wait.Done()
			_, _, callErr := restarted.Transition(scope, "order-concurrent-00000"+string(rune('1'+index)), created.ID, 1, StatusAccepted, "VENDOR", reason)
			results <- callErr
		}(index, reason)
	}
	wait.Wait()
	close(results)
	succeeded, conflicted := 0, 0
	for callErr := range results {
		switch {
		case callErr == nil:
			succeeded++
		case errors.Is(callErr, ErrRevisionConflict):
			conflicted++
		default:
			t.Fatalf("unexpected concurrent transition error: %v", callErr)
		}
	}
	if succeeded != 1 || conflicted != 1 {
		t.Fatalf("concurrent transitions succeeded=%d conflicted=%d", succeeded, conflicted)
	}
	loaded, err := restarted.Get(scope, created.ID)
	if err != nil || loaded.Status != StatusAccepted || loaded.Revision != 2 || len(loaded.Timeline) != 2 {
		t.Fatalf("loaded=%#v err=%v", loaded, err)
	}
	listed, err := restarted.List(scope)
	if err != nil || len(listed) != 1 || listed[0].ID != created.ID {
		t.Fatalf("listed=%#v err=%v", listed, err)
	}
	otherScope := Scope{TenantID: postgresOrderTenantTwo, Country: "IN", CustomerID: postgresOrderCustomerOne}
	if _, err := restarted.Get(otherScope, created.ID); !errors.Is(err, ErrOrderNotFound) {
		t.Fatalf("cross tenant get=%v", err)
	}

	if delivered, err := restarted.ProcessNotifications(ctx, 10); err != nil || delivered != 1 {
		// The create intent fails and is backed off; the transition intent is
		// independent and succeeds in the same drain.
		t.Fatalf("first notification drain=%d err=%v", delivered, err)
	}
	pending, err := restarted.PendingNotifications(scope)
	if err != nil || len(pending) != 1 || pending[0].Attempts != 1 || pending[0].LastError != "NOTIFICATION_PROVIDER_FAILED" {
		t.Fatalf("pending=%#v err=%v", pending, err)
	}
	if current, err := restarted.Get(scope, created.ID); err != nil || current.Status != StatusAccepted {
		t.Fatalf("notification failure changed order=%#v err=%v", current, err)
	}
	now = now.Add(3 * time.Second)
	if delivered, err := restarted.ProcessNotifications(ctx, 10); err != nil || delivered != 1 {
		t.Fatalf("retry notification drain=%d err=%v", delivered, err)
	}
	pending, _ = restarted.PendingNotifications(scope)
	if len(pending) != 0 || notifier.CallCount() != 3 {
		t.Fatalf("pending=%#v calls=%d", pending, notifier.CallCount())
	}
	var timelineCount, intentCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ordering.timeline_events WHERE order_id=$1`, created.ID).Scan(&timelineCount); err != nil || timelineCount != 2 {
		t.Fatalf("timeline rows=%d err=%v", timelineCount, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ordering.notification_intents WHERE order_id=$1`, created.ID).Scan(&intentCount); err != nil || intentCount != 2 {
		t.Fatalf("notification rows=%d err=%v", intentCount, err)
	}
	rejectedOrder, _, err := restarted.Create(scope, "order-rejection-durable-001", orderSnapshot(), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `CREATE FUNCTION ordering.reject_test_compensation() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'simulated intent failure'; END $$; CREATE TRIGGER reject_test_compensation BEFORE INSERT ON ordering.rejection_compensations FOR EACH ROW EXECUTE FUNCTION ordering.reject_test_compensation()`); err != nil {
		t.Fatal(err)
	}
	if _, _, err = restarted.Transition(scope, "reject-atomic-failure-001", rejectedOrder.ID, rejectedOrder.Revision, StatusRejected, "VENDOR", "Vendor cannot fulfill"); err == nil {
		t.Fatal("rejection escaped without compensation intent")
	}
	if current, err := restarted.Get(scope, rejectedOrder.ID); err != nil || current.Status != StatusPlaced || current.Revision != rejectedOrder.Revision {
		t.Fatalf("failed intent changed source: %+v %v", current, err)
	}
	if _, err = pool.Exec(ctx, `DROP TRIGGER reject_test_compensation ON ordering.rejection_compensations; DROP FUNCTION ordering.reject_test_compensation()`); err != nil {
		t.Fatal(err)
	}
	rejectedOrder, _, err = restarted.Transition(scope, "reject-durable-intent-001", rejectedOrder.ID, rejectedOrder.Revision, StatusRejected, "VENDOR", "Vendor cannot fulfill")
	if err != nil {
		t.Fatal(err)
	}
	first, found, err := restarted.ClaimRejection(ctx)
	if err != nil || !found || first.OrderID != rejectedOrder.ID || first.Scope != scope {
		t.Fatalf("rejection claim: %+v %v", first, err)
	}
	afterRestart, _ := NewPostgresService(pool, func() time.Time { return now })
	if _, found, err := afterRestart.ClaimRejection(ctx); err != nil || found {
		t.Fatalf("live lease stolen: %v", err)
	}
	now = now.Add(61 * time.Second)
	recovered, found, err := afterRestart.ClaimRejection(ctx)
	if err != nil || !found || recovered.Attempts != 2 || recovered.Token == first.Token {
		t.Fatalf("crash lease recovery: %+v %v", recovered, err)
	}
	if err := afterRestart.FinishRejection(ctx, first, true); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("stale lease ack accepted: %v", err)
	}
	if err := afterRestart.FinishRejection(ctx, recovered, true); err != nil {
		t.Fatal(err)
	}
	if _, found, err := afterRestart.ClaimRejection(ctx); err != nil || found {
		t.Fatalf("completed intent repeated: %v", err)
	}

}

type postgresOrderNotifier struct {
	mu       sync.Mutex
	failures int
	calls    int
}

func (notifier *postgresOrderNotifier) Send(_ context.Context, _ Notification) error {
	notifier.mu.Lock()
	defer notifier.mu.Unlock()
	notifier.calls++
	if notifier.failures > 0 {
		notifier.failures--
		return errors.New("synthetic notification failure")
	}
	return nil
}

func (notifier *postgresOrderNotifier) CallCount() int {
	notifier.mu.Lock()
	defer notifier.mu.Unlock()
	return notifier.calls
}

const (
	postgresOrderTenantOne   = "559d37a4-2458-43f8-886d-89d33aa8e482"
	postgresOrderTenantTwo   = "009523a1-4c7d-4530-a2d0-ece121f75b37"
	postgresOrderCustomerOne = "78b2e2e4-bc18-45af-89f9-b139aceab1e4"
)
