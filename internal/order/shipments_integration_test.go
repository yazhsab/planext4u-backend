//go:build integration

package order

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPostgresMerchantShipmentConcurrencyRestartIsolationAndRecovery(t *testing.T) {
	databaseURL := os.Getenv("SHIPMENT_ORDER_DATABASE_TEST_URL")
	if databaseURL == "" {
		t.Skip("SHIPMENT_ORDER_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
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
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = pool.Exec(cleanup, `DROP SCHEMA IF EXISTS ordering CASCADE`)
	})
	for _, path := range []string{"../../migrations/platform/000001_service_roles.up.sql", "../../migrations/platform/000003_transaction_roles.up.sql", "../../migrations/ordering/000001_ordering.up.sql", "../../migrations/ordering/000002_durable_lifecycle.up.sql", "../../migrations/ordering/000003_rejection_compensation.up.sql", "../../migrations/ordering/000004_merchant_shipments.up.sql", "../../migrations/ordering/000005_return_recovery.up.sql", "../../migrations/ordering/000006_cancellation_recovery.up.sql"} {
		migration, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(migration)); err != nil {
			t.Fatalf("apply %s: %v", path, err)
		}
	}
	now := orderClock()
	clock := func() time.Time { return now }
	service, _ := NewPostgresService(pool, clock)
	scope := Scope{TenantID: uuid.NewString(), Country: "IN", CustomerID: uuid.NewString()}
	value, _, err := service.Create(scope, "postgres-mixed-create-001", mixedShipmentSnapshot(), true)
	if err != nil {
		t.Fatal(err)
	}
	if len(value.Shipments) != 2 {
		t.Fatalf("no merchant partitions: %+v", value)
	}
	ids := []string{value.Shipments[0].ID, value.Shipments[1].ID}
	results := make(chan error, 2)
	var group sync.WaitGroup
	for i, id := range ids {
		group.Add(1)
		go func(i int, id string) {
			defer group.Done()
			_, _, err := service.TransitionShipment(scope, "postgres-merchant-accept-00"+string(rune('1'+i)), value.ID, id, 1, StatusAccepted, "VENDOR", "")
			results <- err
		}(i, id)
	}
	group.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatalf("unrelated shipment revision conflicted: %v", err)
		}
	}
	restarted, _ := NewPostgresService(pool, clock)
	value, err = restarted.Get(scope, value.ID)
	if err != nil || value.Status != StatusAccepted || value.Shipments[0].Revision != 2 || value.Shipments[1].Revision != 2 {
		t.Fatalf("restart: %+v %v", value, err)
	}
	if replay, replayed, err := restarted.TransitionShipment(scope, "postgres-merchant-accept-001", value.ID, ids[0], 1, StatusAccepted, "VENDOR", ""); err != nil || !replayed || replay.Shipments[0].Revision != 2 {
		t.Fatalf("lost response replay: %+v %v", replay, err)
	}
	wrong := scope
	wrong.TenantID = uuid.NewString()
	if _, err := restarted.GetShipment(wrong, value.ID, ids[0]); !errors.Is(err, ErrOrderNotFound) {
		t.Fatalf("cross-tenant read: %v", err)
	}
	if _, _, err := restarted.TransitionShipment(scope, "postgres-wrong-shipment-01", value.ID, uuid.NewString(), 1, StatusAccepted, "VENDOR", ""); !errors.Is(err, ErrOrderNotFound) {
		t.Fatalf("unknown shipment mutation: %v", err)
	}
	for _, target := range []Status{StatusPacking, StatusReadyForHandover} {
		s, _ := restarted.GetShipment(scope, value.ID, ids[0])
		value, _, err = restarted.TransitionShipment(scope, "postgres-stage-"+string(target), value.ID, ids[0], s.Revision, target, "VENDOR", "")
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []struct {
		status Status
		actor  string
	}{{StatusAssigned, "PLATFORM"}, {StatusPickedUp, "RIDER"}, {StatusOutForDelivery, "RIDER"}} {
		s, _ := restarted.GetShipment(scope, value.ID, ids[0])
		value, _, err = restarted.TransitionShipment(scope, "postgres-stage-"+string(step.status), value.ID, ids[0], s.Revision, step.status, step.actor, "")
		if err != nil {
			t.Fatal(err)
		}
	}
	s, _ := restarted.GetShipment(scope, value.ID, ids[0])
	value, _, err = restarted.RecordShipmentPOD(scope, "postgres-shipment-proof-01", value.ID, ids[0], s.Revision, Proof{PolicyVersion: "private-v1", PhotoAssetID: uuid.NewString()})
	if err != nil || value.Status != StatusAccepted || value.Proof != nil || value.Shipments[0].Proof == nil || value.Shipments[1].Proof != nil {
		t.Fatalf("aggregate delivered prematurely: %+v %v", value, err)
	}
	// The second merchant can reject independently while the first delivery is
	// waiting for the customer. No whole-order compensation intent is created.
	second, _ := restarted.GetShipment(scope, value.ID, ids[1])
	_, _, err = restarted.TransitionShipment(scope, "postgres-second-reject-01", value.ID, ids[1], second.Revision, StatusRejected, "VENDOR", "Stock is unavailable")
	if err == nil {
		t.Fatal("accepted merchant rejected outside initial decision")
	}
	// A separate order exercises rejection before acceptance and durable leases.
	rejected, _, err := restarted.Create(scope, "postgres-mixed-reject-001", mixedShipmentSnapshot(), true)
	if err != nil {
		t.Fatal(err)
	}
	rejected, _, err = restarted.TransitionShipment(scope, "postgres-merchant-reject01", rejected.ID, rejected.Shipments[1].ID, 1, StatusRejected, "VENDOR", "Stock is unavailable")
	if err != nil {
		t.Fatal(err)
	}
	intent, found, err := restarted.ClaimShipmentRejection(ctx)
	if err != nil || !found || intent.OrderID != rejected.ID {
		t.Fatalf("pending intent: %+v %v", intent, err)
	}
	if _, found, err := restarted.ClaimRejection(ctx); err != nil || found {
		t.Fatalf("unsafe whole-order intent: %v", err)
	}
	now = now.Add(61 * time.Second)
	afterCrash, _ := NewPostgresService(pool, clock)
	resumed, found, err := afterCrash.ClaimShipmentRejection(ctx)
	if err != nil || !found || resumed.Token == intent.Token {
		t.Fatalf("lease recovery: %+v %v", resumed, err)
	}
	if err := afterCrash.FinishShipmentRejection(ctx, intent, true); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("stale lease acknowledged: %v", err)
	}
	if err := afterCrash.FinishShipmentRejection(ctx, resumed, true); err != nil {
		t.Fatal(err)
	}
	final, err := afterCrash.Get(scope, rejected.ID)
	if err != nil || final.Shipments[1].RefundState != "REFUNDED" || final.Shipments[0].Status != StatusPlaced {
		t.Fatalf("settlement projection: %+v %v", final, err)
	}
	var projections, intents int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM ordering.shipments WHERE order_id=$1),(SELECT count(*) FROM ordering.shipment_rejection_compensations WHERE order_id=$1 AND completed_at IS NOT NULL)`, rejected.ID).Scan(&projections, &intents); err != nil || projections != 2 || intents != 1 {
		t.Fatalf("projection persistence: %d %d %v", projections, intents, err)
	}
	// Confirming one customer-owned parcel cannot complete the other parcel.
	s, _ = afterCrash.GetShipment(scope, value.ID, ids[0])
	confirmed, _, err := afterCrash.TransitionShipment(scope, "postgres-parcel-confirm01", value.ID, ids[0], s.Revision, StatusCompleted, "CUSTOMER", "")
	if err != nil || confirmed.Status != StatusAccepted || confirmed.Shipments[0].Status != StatusCompleted {
		t.Fatalf("independent confirmation: %+v %v", confirmed, err)
	}
	exerciseIndependentShipmentReturns(t, afterCrash, Scope{TenantID: uuid.NewString(), Country: "IN", CustomerID: uuid.NewString()}, func(delta time.Duration) { now = now.Add(delta) })
	exerciseStagedCreation(t, afterCrash, Scope{TenantID: uuid.NewString(), Country: "IN", CustomerID: uuid.NewString()})
}
