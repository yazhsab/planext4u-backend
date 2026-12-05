//go:build integration

package fulfillment

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPostgresExactRiderDutyWritesAndScopedAttribution(t *testing.T) {
	raw := os.Getenv("RIDER_EXACT_DUTY_DATABASE_TEST_URL")
	if raw == "" {
		t.Skip("RIDER_EXACT_DUTY_DATABASE_TEST_URL is not set")
	}
	cfg, err := pgxpool.ParseConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(cfg.ConnConfig.Database, "p4u_authority_") {
		t.Fatal("exact rider duty integration requires a disposable authority database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	owner, err := pgxpool.NewWithConfig(ctx, cfg.Copy())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	apply := func(path string) {
		t.Helper()
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := owner.Exec(ctx, string(body)); err != nil {
			t.Fatalf("apply %s: %v", path, err)
		}
	}
	for _, path := range []string{
		"../../migrations/platform/000005_phase4_roles.up.sql",
		"../../migrations/fulfillment/000001_fulfillment.up.sql",
		"../../migrations/fulfillment/000002_durable_driver_runtime.up.sql",
		"../../migrations/fulfillment/000004_offer_declines.up.sql",
		"../../migrations/fulfillment/000005_onboarding_review_reason.up.sql",
		"../../migrations/fulfillment/000006_scoped_rider_recovery.up.sql",
		"../../migrations/fulfillment/000007_delivery_sync_outbox.up.sql",
		"../../migrations/fulfillment/000008_shipment_delivery_scope.up.sql",
		"../../migrations/fulfillment/000009_shipment_cash_collection.up.sql",
		"../../migrations/fulfillment/000010_location_capture_freshness.up.sql",
	} {
		apply(path)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	seedPostgresFulfillment(t, ctx, owner, now)
	_, err = owner.Exec(ctx, `INSERT INTO fulfillment.rider_profiles
        (id,tenant_id,country,rider_identity_id,revision,status,full_name,phone_masked,vehicle_type,
         vehicle_number,bank_reference,bank_status,zones,max_concurrent,documents,created_at,updated_at)
        VALUES ($1,$2,'IN',$3,1,'APPROVED','Synthetic Rider One','****0001','BIKE','TEST-1','test-1','VERIFIED',ARRAY['600001'],2,'[]',$5,$5),
               ($4,$2,'IN',$6,1,'APPROVED','Synthetic Rider Two','****0002','BIKE','TEST-2','test-2','VERIFIED',ARRAY['600001'],2,'[]',$5,$5)`,
		fulfillmentDocumentOne, fulfillmentTenantOne, fulfillmentRiderOne, fulfillmentDocumentTwo, now, fulfillmentRiderTwo)
	if err != nil {
		t.Fatal(err)
	}
	_, err = owner.Exec(ctx, `INSERT INTO fulfillment.scoped_rider_locations
        (tenant_id,country,rider_identity_id,sequence,latitude,longitude,accuracy_m,captured_at,updated_at,expires_at)
        VALUES ($1,'IN',$2,1,13.08,80.27,10,$3,$3,$4)`, fulfillmentTenantOne, fulfillmentRiderOne, now.Add(-time.Second), now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	var historic string
	if err := owner.QueryRow(ctx, `SELECT to_jsonb(l)::text FROM fulfillment.scoped_rider_locations l`).Scan(&historic); err != nil {
		t.Fatal(err)
	}
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE planext4u_fulfillment_runtime")
		return err
	}
	runtime, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	service, err := NewPostgresService(runtime, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Ready(ctx); err == nil {
		t.Fatal("runtime was ready before duty attribution migration")
	}
	const migration = "../../migrations/fulfillment/000027_exact_rider_duty_locations."
	apply(migration + "up.sql")
	if err := service.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	var retained string
	var attribution *string
	if err := owner.QueryRow(ctx, `SELECT (to_jsonb(l)-'duty_session_id')::text,duty_session_id::text
        FROM fulfillment.scoped_rider_locations l`).Scan(&retained, &attribution); err != nil || retained != historic || attribution != nil {
		t.Fatalf("legacy point was changed or attributed: %v", err)
	}
	var visible int
	if err := runtime.QueryRow(ctx, `SELECT count(*) FROM fulfillment.operational_rider_locations`).Scan(&visible); err != nil || visible != 0 {
		t.Fatalf("unproven historical location became operational: %d %v", visible, err)
	}
	down, err := os.ReadFile(migration + "down.sql")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, string(down)); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := service.Ready(ctx); err == nil {
		t.Fatal("runtime stayed ready after removing exact attribution schema")
	}
	apply(migration + "up.sql")

	rider := Actor{TenantID: fulfillmentTenantOne, Country: "IN", Subject: fulfillmentRiderOne, Roles: []string{"RIDER"}}
	checkPoint := func(dutyID string, sequence int64) {
		t.Helper()
		var recordedDuty string
		var recordedSequence int64
		if err := runtime.QueryRow(ctx, `SELECT duty_session_id::text,sequence FROM fulfillment.scoped_rider_locations
            WHERE tenant_id=$1 AND country=$2 AND rider_identity_id=$3`, rider.TenantID, rider.Country, rider.Subject).
			Scan(&recordedDuty, &recordedSequence); err != nil || recordedDuty != dutyID || recordedSequence != sequence {
			t.Fatalf("retained point scope: %s %d %v", recordedDuty, recordedSequence, err)
		}
	}
	current := exerciseExactRiderDutyWrites(t, service, rider, &now, 1, checkPoint)

	service.SetDispatchAuthority(domainTestDispatchAuthority{})
	dispatch := Actor{TenantID: fulfillmentTenantOne, Country: "IN", Subject: fulfillmentDispatch, Roles: []string{"DISPATCH"}, MFAVerified: true}
	task, err := service.SeedTask(dispatch, postgresFulfillmentTaskSeed(fulfillmentTask, fulfillmentOrder))
	if err != nil {
		t.Fatal(err)
	}
	task, _, err = service.OfferTask(dispatch, "exact-test-dispatch-offer", task.ID, task.Revision)
	if err != nil {
		t.Fatal(err)
	}
	task, _, err = service.AcceptOffer(rider, "exact-test-accept-offer", task.ID, task.Revision)
	if err != nil {
		t.Fatal(err)
	}
	unbound := OfflineCommand{DeviceSequence: 2, CommandID: "exact-test-unbound-offline", Kind: "LOCATION", Payload: map[string]any{
		"latitude": 13.08, "longitude": 80.27, "accuracy_m": 9.0, "captured_at": now.Add(-time.Hour).Format(time.RFC3339Nano),
	}}
	pickup := OfflineCommand{DeviceSequence: 3, CommandID: "exact-test-following-pickup", Kind: "PICKUP", TaskID: task.ID, Revision: task.Revision}
	result, err := service.RecoverOffline(rider, []OfflineCommand{pickup, unbound})
	if err != nil || len(result) != 2 || result[0].Status != "SKIPPED" || result[0].ErrorCode != dutyRequiredCode ||
		result[1].Status != "APPLIED" || result[1].ResourceStatus != "PICKED_UP" {
		t.Fatalf("strict offline progression: %+v %v", result, err)
	}
	checkPoint(current.ID, 5)
	restarted, err := NewPostgresService(runtime, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	restarted.SetRequireExactDuty(true)
	if got, err := restarted.RecoverOffline(rider, []OfflineCommand{unbound, pickup}); err != nil || !sameDutyResponse(result, got) {
		t.Fatalf("offline skip/recovery replay after restart: %+v %v", got, err)
	}
	unbound.Payload = map[string]any{"duty_id": current.ID}
	if _, err := restarted.RecoverOffline(rider, []OfflineCommand{unbound}); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("changed offline receipt replay: %v", err)
	}
	bound := OfflineCommand{DeviceSequence: 4, CommandID: "exact-test-bound-offline-gps", Kind: "LOCATION", Payload: map[string]any{
		"duty_id": current.ID, "latitude": 13.08, "longitude": 80.27, "accuracy_m": 9.0, "captured_at": now.Format(time.RFC3339Nano),
	}}
	if got, err := restarted.RecoverOffline(rider, []OfflineCommand{bound}); err != nil || len(got) != 1 || got[0].ResourceStatus != "LOCATION_UPDATED" {
		t.Fatalf("bound offline GPS after skipped legacy point: %+v %v", got, err)
	}
	checkPoint(current.ID, 6)

	other := rider
	other.Subject = fulfillmentRiderTwo
	raceDuty, _, err := service.StartDuty(other, "exact-test-race-start", "600001")
	if err != nil {
		t.Fatal(err)
	}
	_, err = owner.Exec(ctx, `UPDATE fulfillment.scoped_rider_locations SET duty_session_id=$1 WHERE tenant_id=$2 AND rider_identity_id=$3`,
		raceDuty.ID, rider.TenantID, rider.Subject)
	var foreignKey *pgconn.PgError
	if !errors.As(err, &foreignKey) || foreignKey.Code != "23503" {
		t.Fatalf("scoped foreign key accepted a different rider duty: %v", err)
	}

	start := make(chan struct{})
	ended := make(chan error, 1)
	located := make(chan error, 1)
	const endKey = "exact-test-race-end"
	go func() {
		<-start
		_, _, err := service.EndDutyForSession(other, endKey, raceDuty.ID, raceDuty.Revision)
		ended <- err
	}()
	go func() {
		<-start
		_, _, err := service.UpdateLocationForDuty(other, "exact-test-race-location", raceDuty.ID,
			LocationUpdate{Sequence: 1, Point: Point{Latitude: 13.08, Longitude: 80.27}, AccuracyM: 9, CapturedAt: now})
		located <- err
	}()
	close(start)
	endErr, locationErr := <-ended, <-located
	if errors.Is(endErr, ErrConflict) {
		_, _, endErr = restarted.EndDutyForSession(other, endKey, raceDuty.ID, raceDuty.Revision)
	}
	if endErr != nil || locationErr != nil && !errors.Is(locationErr, ErrConflict) && !errors.Is(locationErr, ErrNotFound) {
		t.Fatalf("end/GPS race: %v %v", endErr, locationErr)
	}
	if err := runtime.QueryRow(ctx, `SELECT count(*) FROM fulfillment.operational_rider_locations WHERE rider_identity_id=$1`, other.Subject).
		Scan(&visible); err != nil || visible != 0 {
		t.Fatalf("ended racing location remained operational: %d %v", visible, err)
	}
	tx, err = owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, string(down)); err == nil || !strings.Contains(err.Error(), "cannot discard recorded rider duty location attribution") {
		t.Fatalf("rollback could discard recorded attribution: %v", err)
	}
}
