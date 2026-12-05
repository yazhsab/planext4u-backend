//go:build integration

package fulfillment

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPostgresLocationCaptureMigrationRestartAndScopedOperations(t *testing.T) {
	url := os.Getenv("FULFILLMENT_DATABASE_TEST_URL")
	if url == "" {
		t.Skip("FULFILLMENT_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err = pool.Exec(ctx, `DROP SCHEMA IF EXISTS fulfillment CASCADE`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DROP SCHEMA IF EXISTS fulfillment CASCADE`) })
	paths, _ := filepath.Glob("../../migrations/fulfillment/*.up.sql")
	paths = append([]string{"../../migrations/platform/000005_phase4_roles.up.sql"}, paths...)
	const dutyMigration = "000027_exact_rider_duty_locations.up.sql"
	for _, path := range paths {
		switch filepath.Base(path) {
		case "000003_seed_demo.up.sql", "000010_location_capture_freshness.up.sql", dutyMigration:
			continue
		}
		migration, e := os.ReadFile(path)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = pool.Exec(ctx, string(migration)); e != nil {
			t.Fatalf("%s: %v", path, e)
		}
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	seedPostgresFulfillment(t, ctx, pool, now)
	// A receipt-only legacy sample must never acquire an invented capture time.
	if _, err = pool.Exec(ctx, `INSERT INTO fulfillment.scoped_rider_locations
		(rider_identity_id,country,tenant_id,sequence,latitude,longitude,accuracy_m,updated_at,expires_at)
		VALUES($1,'IN',$2,1,13.08,80.27,8,$3,$4)`, fulfillmentRiderOne, fulfillmentTenantOne, now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	up, _ := os.ReadFile("../../migrations/fulfillment/000010_location_capture_freshness.up.sql")
	if _, err = pool.Exec(ctx, string(up)); err != nil {
		t.Fatal(err)
	}
	var captured *time.Time
	var expires time.Time
	var databaseNow time.Time
	// The migration uses the database clock. A VM may be slightly ahead of the
	// host, so compare the expiry against that same authoritative clock.
	if err = pool.QueryRow(ctx, `SELECT captured_at,expires_at,clock_timestamp() FROM fulfillment.scoped_rider_locations`).Scan(&captured, &expires, &databaseNow); err != nil || captured != nil || expires.After(databaseNow) {
		t.Fatalf("legacy freshness invented: %v %v %v", captured, expires, err)
	}
	dutySQL, err := os.ReadFile(filepath.Join("../../migrations/fulfillment", dutyMigration))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, string(dutySQL)); err != nil {
		t.Fatal(err)
	}
	rider := Actor{TenantID: fulfillmentTenantOne, Country: "IN", Subject: fulfillmentRiderOne, Roles: []string{"RIDER"}}
	admin := Actor{TenantID: fulfillmentTenantOne, Country: "IN", Subject: fulfillmentAdmin, Roles: []string{"OPS_ADMIN"}, MFAVerified: true}
	service, _ := NewPostgresService(pool, func() time.Time { return now })
	service.SetMediaValidator(domainTestMediaAuthority{})
	service.SetBankAuthority(domainTestBankAuthority{})
	service.SetDispatchAuthority(domainTestDispatchAuthority{})
	profile, _, err := service.RegisterRider(rider, "capture-location-rider-registration", RiderRegistrationRequest{
		FullName: "Capture Test Rider", VehicleType: "BIKE", VehicleNumber: "TN01AB1234",
		Documents:     []RiderDocument{{Kind: "IDENTITY", AssetID: fulfillmentDocumentOne}, {Kind: "LICENSE", AssetID: fulfillmentDocumentTwo}},
		BankReference: "bankref_production001", Zones: []string{"600001"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = service.ReviewRider(admin, "capture-location-rider-approval", rider.Subject, profile.Revision, true, "Verified synthetic onboarding"); err != nil {
		t.Fatal(err)
	}
	if _, _, err = service.StartDuty(rider, "capture-location-active-duty", "600001"); err != nil {
		t.Fatal(err)
	}
	if _, err = service.Location(admin, rider.Subject); !errors.Is(err, ErrNotFound) {
		t.Fatalf("legacy sample visible: %v", err)
	}
	now = now.Add(90 * time.Second)
	input := LocationUpdate{Sequence: 2, Point: Point{Latitude: 13.08, Longitude: 80.27}, AccuracyM: 8, CapturedAt: now.Add(-90 * time.Second)}
	first, replay, err := service.UpdateLocation(rider, "postgres-capture-first-001", input)
	if err != nil || replay || first.CapturedAt == nil || !first.CapturedAt.Equal(input.CapturedAt) || !first.ExpiresAt.Equal(now.Add(30*time.Second)) {
		t.Fatalf("delayed sample: %+v %t %v", first, replay, err)
	}
	now = now.Add(10 * time.Second)
	second := input
	second.Sequence = 3
	second.CapturedAt = now
	if _, _, err = service.UpdateLocation(rider, "postgres-capture-second-001", second); err != nil {
		t.Fatal(err)
	}
	runtimeConfig, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	runtimeConfig.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, `SET ROLE planext4u_fulfillment_runtime`)
		return err
	}
	runtime, err := pgxpool.NewWithConfig(ctx, runtimeConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	restarted, _ := NewPostgresService(runtime, func() time.Time { return now })
	if err := restarted.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	got, replay, err := restarted.UpdateLocation(rider, "postgres-capture-first-001", input)
	// Replay JSON intentionally excludes private in-process scope fields.
	first.tenantID, first.country = "", ""
	if err != nil || !replay || !reflect.DeepEqual(first, got) {
		t.Fatalf("replay changed: %+v want %+v %t %v", got, first, replay, err)
	}
	bad := second
	bad.Sequence = 4
	bad.CapturedAt = now.Add(-time.Second)
	if _, _, err = restarted.UpdateLocation(rider, "postgres-capture-regression", bad); !errors.Is(err, ErrLocationStale) {
		t.Fatalf("regression accepted: %v", err)
	}
	dashboard, err := restarted.RegionalDashboard(admin, "CHENNAI")
	if err != nil || len(dashboard.LatestLocations) != 1 || dashboard.LatestLocations[0].CapturedAt == nil || !dashboard.LatestLocations[0].CapturedAt.Equal(second.CapturedAt) {
		t.Fatalf("scoped dashboard location: %+v %v", dashboard, err)
	}
	foreign := admin
	foreign.TenantID = fulfillmentTenantTwo
	if _, err = restarted.Location(foreign, rider.Subject); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross tenant GPS: %v", err)
	}
	now = now.Add(3 * time.Minute)
	if _, err = restarted.Location(admin, rider.Subject); !errors.Is(err, ErrLocationStale) {
		t.Fatalf("expired GPS: %v", err)
	}
	dashboard, err = restarted.RegionalDashboard(admin, "CHENNAI")
	if err != nil || len(dashboard.LatestLocations) != 0 {
		t.Fatalf("expired dashboard GPS: %+v %v", dashboard, err)
	}
	t.Run("operational readers hide a still-fresh point from the replaced duty", func(t *testing.T) {
		oldDuty, err := service.Duty(rider)
		if err != nil {
			t.Fatal(err)
		}
		point := LocationUpdate{Sequence: 4, Point: input.Point, AccuracyM: 8, CapturedAt: now}
		if _, _, err = service.UpdateLocationForDuty(rider, "postgres-live-old-point", oldDuty.ID, point); err != nil {
			t.Fatal(err)
		}
		if _, _, err = service.EndDuty(rider, "postgres-live-old-duty-end", oldDuty.Revision); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Second)
		currentDuty, _, err := service.StartDuty(rider, "postgres-live-new-duty", "600001")
		if err != nil || currentDuty.ID == oldDuty.ID {
			t.Fatalf("replacement duty: %+v %v", currentDuty, err)
		}
		var retainedDuty string
		var retainedExpiry time.Time
		if err = pool.QueryRow(ctx, `SELECT duty_session_id::text,expires_at FROM fulfillment.scoped_rider_locations
			WHERE tenant_id=$1 AND country=$2 AND rider_identity_id=$3`, rider.TenantID, rider.Country, rider.Subject).
			Scan(&retainedDuty, &retainedExpiry); err != nil || retainedDuty != oldDuty.ID || !retainedExpiry.After(now) {
			t.Fatalf("old operational scope did not retain its raw point: %v", err)
		}
		seed := postgresFulfillmentTaskSeed(fulfillmentTask, fulfillmentOrder)
		seed.ShipmentID = "b0000000-0000-4000-8000-000000000011"
		task, err := service.SeedTask(admin, seed)
		if err != nil {
			t.Fatal(err)
		}
		task, _, err = service.OfferTask(admin, "postgres-live-first-offer", task.ID, task.Revision)
		if err != nil {
			t.Fatal(err)
		}
		task, _, err = service.AcceptOffer(rider, "postgres-live-first-accept", task.ID, task.Revision)
		if err != nil {
			t.Fatal(err)
		}
		customer := Actor{TenantID: rider.TenantID, Country: rider.Country, Subject: seed.CustomerID, Roles: []string{"CUSTOMER"}}
		for _, actor := range []Actor{admin, customer} {
			if _, err = restarted.Location(actor, rider.Subject); !errors.Is(err, ErrNotFound) {
				t.Fatalf("direct tracking exposed the replaced duty: %v", err)
			}
		}
		tracking, err := restarted.TrackShipment(customer, seed.OrderID, seed.ShipmentID)
		if err != nil || tracking.Status != "ASSIGNED" || tracking.Location != nil {
			t.Fatalf("shipment tracking exposed the replaced duty: %+v %v", tracking, err)
		}
		dashboard, err := restarted.RegionalDashboard(admin, "CHENNAI")
		if err != nil || dashboard.OnlineRiders != 1 || dashboard.AtRiskTasks != 1 || len(dashboard.LatestLocations) != 0 {
			t.Fatalf("retained point masked assignment risk: %+v %v", dashboard, err)
		}
		if count, err := restarted.SweepStaleAssignments(admin, "CHENNAI", "No location for the active duty"); err != nil || count != 1 {
			t.Fatalf("retained point prevented reassignment flag: %d %v", count, err)
		}
		task, _, err = service.Reassign(admin, "postgres-live-reassignment", task.ID, task.Revision+1, "Confirm reassignment for new duty")
		if err != nil {
			t.Fatal(err)
		}
		task, _, err = service.AcceptOffer(rider, "postgres-live-second-accept", task.ID, task.Revision)
		if err != nil {
			t.Fatal(err)
		}
		point.Sequence, point.CapturedAt = 5, now
		if _, _, err = service.UpdateLocationForDuty(rider, "postgres-live-current-point", currentDuty.ID, point); err != nil {
			t.Fatal(err)
		}
		if value, err := restarted.Location(customer, rider.Subject); err != nil || value.Sequence != point.Sequence {
			t.Fatalf("current point unavailable to delivery participant: %+v %v", value, err)
		}
		tracking, err = restarted.TrackShipment(customer, seed.OrderID, seed.ShipmentID)
		if err != nil || tracking.Location == nil || !tracking.Location.CapturedAt.Equal(point.CapturedAt) {
			t.Fatalf("shipment missing current duty point: %+v %v", tracking, err)
		}
		dashboard, err = restarted.RegionalDashboard(admin, "CHENNAI")
		if err != nil || dashboard.AtRiskTasks != 0 || len(dashboard.LatestLocations) != 1 || dashboard.LatestLocations[0].Sequence != point.Sequence {
			t.Fatalf("current location did not remove assignment risk: %+v %v", dashboard, err)
		}
		if count, err := restarted.SweepStaleAssignments(admin, "CHENNAI", "Check active duty location"); err != nil || count != 0 {
			t.Fatalf("valid current point did not protect assignment: %d %v", count, err)
		}
		wrongRole := customer
		wrongRole.Roles = []string{"VENDOR"}
		if _, err = restarted.TrackShipment(wrongRole, seed.OrderID, seed.ShipmentID); !errors.Is(err, ErrForbidden) {
			t.Fatalf("wrong participant role acquired shipment tracking: %v", err)
		}
		if _, err = pool.Exec(ctx, `UPDATE fulfillment.conversations SET participant_identity_ids[3]=$4
			WHERE tenant_id=$1 AND country=$2 AND shipment_id=$3`, rider.TenantID, rider.Country, seed.ShipmentID, fulfillmentRiderTwo); err != nil {
			t.Fatal(err)
		}
		tracking, err = restarted.TrackShipment(customer, seed.OrderID, seed.ShipmentID)
		if err != nil || tracking.Location != nil {
			t.Fatalf("mismatched rider conversation exposed GPS: %+v %v", tracking, err)
		}
		if _, err = restarted.Location(customer, rider.Subject); !errors.Is(err, ErrNotFound) {
			t.Fatalf("direct GPS used a mismatched rider conversation: %v", err)
		}
		if _, err = pool.Exec(ctx, `UPDATE fulfillment.rider_profiles SET status='SUSPENDED'
			WHERE tenant_id=$1 AND country=$2 AND rider_identity_id=$3`, rider.TenantID, rider.Country, rider.Subject); err != nil {
			t.Fatal(err)
		}
		if _, err = restarted.Location(admin, rider.Subject); !errors.Is(err, ErrNotFound) {
			t.Fatalf("suspended rider still published a current point: %v", err)
		}
	})
	down, _ := os.ReadFile("../../migrations/fulfillment/000010_location_capture_freshness.down.sql")
	if _, err = pool.Exec(ctx, string(down)); err == nil || !strings.Contains(err.Error(), "cannot discard recorded GPS capture timestamps") {
		t.Fatalf("historical rollback did not preserve recorded capture timestamps: %v", err)
	}
}
