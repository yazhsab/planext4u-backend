//go:build integration

package fulfillment

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPostgresRiderOffDutyOffersAreEmptyScopedAndReadOnly(t *testing.T) {
	raw := os.Getenv("RIDER_OFFDUTY_DATABASE_TEST_URL")
	if raw == "" {
		t.Skip("RIDER_OFFDUTY_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	owner, err := pgxpool.New(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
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
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = owner.Exec(ctx, string(body)); err != nil {
			t.Fatalf("apply %s: %v", path, err)
		}
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	seedPostgresFulfillment(t, ctx, owner, now)
	_, err = owner.Exec(ctx, `INSERT INTO fulfillment.rider_profiles(id,tenant_id,country,rider_identity_id,revision,status,full_name,phone_masked,vehicle_type,vehicle_number,bank_reference,bank_status,zones,max_concurrent,documents,created_at,updated_at) VALUES($1,$2,'IN',$3,1,'APPROVED','Synthetic test rider','****1234','BIKE','TEST','test-only','VERIFIED',ARRAY['600001'],2,'[]',$4,$4)`, fulfillmentDocumentOne, fulfillmentTenantOne, fulfillmentRiderOne, now)
	if err != nil {
		t.Fatal(err)
	}
	config, err := pgxpool.ParseConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	config.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, `SET ROLE planext4u_fulfillment_runtime`)
		return err
	}
	runtime, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	service, _ := NewPostgresService(runtime, func() time.Time { return now })
	service.SetDispatchAuthority(domainTestDispatchAuthority{})
	admin := Actor{TenantID: fulfillmentTenantOne, Country: "IN", Subject: fulfillmentDispatch, Roles: []string{"DISPATCH"}, MFAVerified: true}
	rider := Actor{TenantID: fulfillmentTenantOne, Country: "IN", Subject: fulfillmentRiderOne, Roles: []string{"RIDER"}}
	task, err := service.SeedTask(admin, postgresFulfillmentTaskSeed(fulfillmentTask, fulfillmentOrder))
	if err != nil {
		t.Fatal(err)
	}
	task, _, err = service.OfferTask(admin, "offduty-postgres-publish", task.ID, task.Revision)
	if err != nil {
		t.Fatal(err)
	}
	assertEmpty := func() {
		t.Helper()
		values, err := service.Offers(rider)
		if err != nil || values == nil || len(values) != 0 {
			t.Fatalf("off-duty offers=%#v err=%v", values, err)
		}
		handler, _ := NewHandler(service)
		request := fulfillmentRequest(http.MethodGet, "/v1/rider/offers", nil, rider.Subject, "RIDER", false)
		request.Header.Set("X-Planext4u-Tenant", rider.TenantID)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != `{"items":[]}` {
			t.Fatalf("off-duty HTTP response: %d %s", response.Code, response.Body.String())
		}
		if _, _, err := service.AcceptOffer(rider, "offduty-postgres-accept", task.ID, task.Revision); !errors.Is(err, ErrForbidden) {
			t.Fatalf("off-duty acceptance=%v", err)
		}
	}
	assertEmpty()
	var dutyCount int
	if err = owner.QueryRow(ctx, `SELECT count(*) FROM fulfillment.duty_sessions`).Scan(&dutyCount); err != nil || dutyCount != 0 {
		t.Fatalf("read created duty: %d %v", dutyCount, err)
	}
	duty, _, err := service.StartDuty(rider, "offduty-postgres-start", "600001")
	if err != nil {
		t.Fatal(err)
	}
	if offers, err := service.Offers(rider); err != nil || len(offers) != 1 || offers[0].ID != task.ID {
		t.Fatalf("active offers=%#v err=%v", offers, err)
	}
	if _, _, err = service.EndDuty(rider, "offduty-postgres-end", duty.Revision); err != nil {
		t.Fatal(err)
	}
	service, _ = NewPostgresService(runtime, func() time.Time { return now })
	assertEmpty()
	for _, status := range []RiderStatus{RiderKYCReview, RiderSuspended} {
		if _, err = owner.Exec(ctx, `UPDATE fulfillment.rider_profiles SET status=$1 WHERE rider_identity_id=$2`, status, rider.Subject); err != nil {
			t.Fatal(err)
		}
		if _, err = service.Offers(rider); !errors.Is(err, ErrForbidden) {
			t.Fatalf("status %s error=%v", status, err)
		}
	}
	if _, err = owner.Exec(ctx, `UPDATE fulfillment.rider_profiles SET status='APPROVED' WHERE rider_identity_id=$1`, rider.Subject); err != nil {
		t.Fatal(err)
	}
	for _, actor := range []Actor{
		{TenantID: fulfillmentTenantTwo, Country: "IN", Subject: rider.Subject, Roles: []string{"RIDER"}},
		{TenantID: rider.TenantID, Country: "GB", Subject: rider.Subject, Roles: []string{"RIDER"}},
		{TenantID: rider.TenantID, Country: "IN", Subject: fulfillmentRiderTwo, Roles: []string{"RIDER"}},
		{TenantID: rider.TenantID, Country: "IN", Subject: rider.Subject, Roles: []string{"CUSTOMER"}},
	} {
		if _, err = service.Offers(actor); !errors.Is(err, ErrForbidden) {
			t.Fatalf("unauthorized actor=%#v error=%v", actor, err)
		}
	}
	// A real duty-reader failure must remain a failure, not become an empty success.
	if _, err = owner.Exec(ctx, `REVOKE SELECT ON fulfillment.duty_sessions FROM planext4u_fulfillment_runtime`); err != nil {
		t.Fatal(err)
	}
	if _, err = service.Offers(rider); err == nil || errors.Is(err, ErrForbidden) {
		t.Fatalf("duty dependency failure hidden: %v", err)
	}
}
