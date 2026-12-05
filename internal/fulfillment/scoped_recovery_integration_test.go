//go:build integration

package fulfillment

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5/pgxpool"
	"os"
	"testing"
	"time"
)

func TestScopedRecoveryMigrationPreservesLegacyAndRejectsAmbiguousScope(t *testing.T) {
	databaseURL := os.Getenv("FULFILLMENT_DATABASE_TEST_URL")
	if databaseURL == "" {
		t.Skip("FULFILLMENT_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err = pool.Exec(ctx, `DROP SCHEMA IF EXISTS fulfillment CASCADE`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DROP SCHEMA IF EXISTS fulfillment CASCADE`) })
	for _, path := range []string{"../../migrations/platform/000005_phase4_roles.up.sql", "../../migrations/fulfillment/000001_fulfillment.up.sql", "../../migrations/fulfillment/000002_durable_driver_runtime.up.sql", "../../migrations/fulfillment/000004_offer_declines.up.sql", "../../migrations/fulfillment/000005_onboarding_review_reason.up.sql"} {
		contents, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, string(contents)); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	insertProfile := func(id, tenant, country string) {
		t.Helper()
		_, err := pool.Exec(ctx, `INSERT INTO fulfillment.rider_profiles (id,tenant_id,country,rider_identity_id,revision,status,full_name,phone_masked,vehicle_type,vehicle_number,bank_reference,bank_status,zones,max_concurrent,documents,created_at,updated_at) VALUES ($1,$2,$3,$4,1,'APPROVED','Fixture Rider','****1234','BIKE','TN01AB1234','bankref_test_only','VERIFIED',ARRAY['600001'],2,'[]',$5,$5)`, id, tenant, country, fulfillmentRiderOne, now)
		if err != nil {
			t.Fatal(err)
		}
	}
	insertProfile("20000000-0000-4000-8000-000000000081", fulfillmentTenantOne, "IN")
	if _, err = pool.Exec(ctx, `INSERT INTO fulfillment.rider_locations VALUES ($1,$2,'IN',1,13.08,80.27,8,$3,$4);`, fulfillmentRiderOne, fulfillmentTenantOne, now, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO fulfillment.offline_commands VALUES ($1,1,'legacy-command-0001','LOCATION','APPLIED','{"device_sequence":1,"command_id":"legacy-command-0001","status":"APPLIED"}',$2)`, fulfillmentRiderOne, now); err != nil {
		t.Fatal(err)
	}
	up, err := os.ReadFile("../../migrations/fulfillment/000006_scoped_rider_recovery.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	down, err := os.ReadFile("../../migrations/fulfillment/000006_scoped_rider_recovery.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, string(up)); err != nil {
		t.Fatal(err)
	}
	service, _ := NewPostgresService(pool, func() time.Time { return now })
	actor := Actor{TenantID: fulfillmentTenantOne, Country: "IN", Subject: fulfillmentRiderOne, Roles: []string{"RIDER"}}
	if _, err = service.RecoverOffline(actor, []OfflineCommand{{DeviceSequence: 1, CommandID: "legacy-command-0001", Kind: "LOCATION"}}); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("legacy replay trusted without fingerprint: %v", err)
	}
	var copied int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM fulfillment.scoped_offline_commands WHERE tenant_id=$1 AND country='IN' AND rider_identity_id=$2 AND request_fingerprint IS NULL`, fulfillmentTenantOne, fulfillmentRiderOne).Scan(&copied); err != nil || copied != 1 {
		t.Fatalf("backfill missing: %d %v", copied, err)
	}
	if _, err = pool.Exec(ctx, `UPDATE fulfillment.scoped_rider_locations SET sequence=2 WHERE rider_identity_id=$1`, fulfillmentRiderOne); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, string(down)); err == nil {
		t.Fatal("rollback silently discarded new location")
	}
	if _, err = pool.Exec(ctx, `UPDATE fulfillment.scoped_rider_locations SET sequence=1 WHERE rider_identity_id=$1`, fulfillmentRiderOne); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, string(down)); err != nil {
		t.Fatal(err)
	}
	insertProfile("20000000-0000-4000-8000-000000000082", fulfillmentTenantTwo, "NG")
	if _, err = pool.Exec(ctx, string(up)); err == nil {
		t.Fatal("ambiguous historic owner was guessed")
	}
	var original int
	var newSchema *string
	if err = pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM fulfillment.offline_commands),to_regclass('fulfillment.scoped_offline_commands')::text`).Scan(&original, &newSchema); err != nil || original != 1 || newSchema != nil {
		t.Fatalf("failed migration lost state: original=%d new=%v err=%v", original, newSchema, err)
	}
}
