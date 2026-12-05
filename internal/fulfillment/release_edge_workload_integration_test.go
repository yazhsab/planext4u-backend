//go:build integration

package fulfillment_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/releaseworkload"
)

type releaseDispatchSource map[string]fulfillment.TaskSeed

func (source releaseDispatchSource) ValidateDispatch(_ context.Context, actor fulfillment.Actor, seed fulfillment.TaskSeed) error {
	want, ok := source[seed.ID]
	if !ok || actor.Country != "IN" || seed.OrderID != want.OrderID || seed.TerritoryID != want.TerritoryID || seed.ZoneID != want.ZoneID {
		return fulfillment.ErrSourceUnavailable
	}
	return nil
}

func TestPostgresReleaseRiderDispatchEdgeWorkload(t *testing.T) {
	profile, sustained := releaseworkload.Sustained(t)
	const budget = 250 * time.Millisecond
	planned := 96
	if sustained {
		var duration time.Duration
		planned, duration = profile.Plan()
		if duration > 14*time.Minute {
			t.Fatal("rider dispatch edge profile exceeds the signed-session validation window")
		}
	}
	ctx, root := releaseworkload.Database(t)
	runtime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_runtime")
	service, err := fulfillment.NewPostgresService(runtime, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	service.SetRequireExactDuty(true)
	if err = service.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	tenant, rider, other, territory := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	const activeZone, otherZone = "600001", "600002"
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO fulfillment.policies
		(tenant_id,country,version,offer_ttl_seconds,location_ttl_seconds,chat_after_delivery_seconds,
		 settlement_cooling_seconds,commission_basis_points,tax_basis_points,updated_at)
		VALUES($1,'IN','synthetic-edge',1800,1800,7200,0,500,500,clock_timestamp())`, tenant)
	exec(`INSERT INTO fulfillment.territories
		(id,tenant_id,country,region_id,franchise_identity_id,name,center_latitude,center_longitude,radius_km,postal_codes)
		VALUES($1,$2,'IN','SYNTHETIC_CITY',$3,'Synthetic dispatch territory',0,0,5,ARRAY[$4,$5])`,
		territory, tenant, uuid.NewString(), activeZone, otherZone)
	for subject, zone := range map[string]string{rider: activeZone, other: otherZone} {
		exec(`INSERT INTO fulfillment.rider_profiles
			(id,tenant_id,country,rider_identity_id,revision,status,full_name,phone_masked,vehicle_type,vehicle_number,
			 bank_reference,bank_status,zones,max_concurrent,documents,created_at,updated_at)
			VALUES ($1,$2,'IN',$3,1,'APPROVED','Synthetic edge rider','****0001','BIKE','FIXTURE',
			        'synthetic-reference','VERIFIED',ARRAY[$4],2,'[]',clock_timestamp(),clock_timestamp())`,
			uuid.NewString(), tenant, subject, zone)
	}
	source := releaseDispatchSource{}
	seeds := make([]fulfillment.TaskSeed, 0, 2)
	for _, zone := range []string{activeZone, otherZone} {
		seed := fulfillment.TaskSeed{ID: uuid.NewString(), OrderID: uuid.NewString(), OrderType: "PRODUCT",
			RegionID: "SYNTHETIC_CITY", TerritoryID: territory, ZoneID: zone, CustomerID: uuid.NewString(), CounterpartyID: uuid.NewString(),
			Pickup:         fulfillment.Stop{Label: "Synthetic pickup", AddressToken: "pickup_fixture", Point: fulfillment.Point{Latitude: 0, Longitude: 0.001}},
			Dropoff:        fulfillment.Stop{Label: "Synthetic dropoff", AddressToken: "dropoff_fixture", Point: fulfillment.Point{Latitude: 0, Longitude: 0.002}},
			DistanceMeters: 1200, Earning: fulfillment.Money{AmountMinor: 15000, Currency: "INR"}, DeliveryOTP: "123456"}
		seeds = append(seeds, seed)
		source[seed.ID] = seed
	}
	service.SetDispatchAuthority(source)
	dispatch := fulfillment.Actor{TenantID: tenant, Country: "IN", Subject: uuid.NewString(), Roles: []string{"DISPATCH"}, MFAVerified: true}
	var expectedOffer fulfillment.DeliveryTask
	for _, seed := range seeds {
		task, err := service.SeedTask(dispatch, seed)
		if err != nil {
			t.Fatal(err)
		}
		task, replay, err := service.OfferTask(dispatch, "release-edge-offer-"+seed.ID, task.ID, task.Revision)
		if err != nil || replay {
			t.Fatal("fixture did not publish the dispatch offer:", err)
		}
		if seed.ZoneID == activeZone {
			expectedOffer = task
		}
	}
	handler, err := fulfillment.NewHandler(service)
	if err != nil {
		t.Fatal(err)
	}
	edge := releaseworkload.NewRiderEdge(t, ctx, root, handler, "/v1/rider", tenant, rider, other, planned)
	dutyRequest := releaseworkload.EdgeRequest{Method: http.MethodGet, Path: "/v1/rider/duty"}
	offerRequest := releaseworkload.EdgeRequest{Method: http.MethodGet, Path: "/v1/rider/offers"}
	send := func(input releaseworkload.EdgeRequest, status int, code string) releaseworkload.EdgeResponse {
		t.Helper()
		response, err := edge.Request(ctx, input)
		if err != nil || response.Status != status || code != "" && response.ProblemCode() != code {
			t.Fatalf("dispatch HTTP %d %s, want %d %s (%v)", response.Status, response.ProblemCode(), status, code, err)
		}
		return response
	}
	readOffers := func(ctx context.Context, active bool) error {
		response, err := edge.Request(ctx, offerRequest)
		if err != nil || response.Status != http.StatusOK || response.Header.Get("Cache-Control") != "no-store" {
			return fmt.Errorf("rider offers HTTP %d %s (%v)", response.Status, response.ProblemCode(), err)
		}
		var page struct {
			Items []fulfillment.DeliveryTask `json:"items"`
		}
		if err := json.Unmarshal(response.Body, &page); err != nil {
			return err
		}
		if !active {
			if page.Items == nil || len(page.Items) != 0 {
				return fmt.Errorf("off-duty rider received dispatch offers")
			}
			return nil
		}
		if len(page.Items) != 1 {
			return fmt.Errorf("active rider received %d offers, want 1", len(page.Items))
		}
		item := page.Items[0]
		if item.ID != expectedOffer.ID || item.OrderID != expectedOffer.OrderID || item.TerritoryID != territory ||
			item.ZoneID != activeZone || item.Revision != expectedOffer.Revision || item.Status != "OFFERED" || item.AssignedRiderID != "" {
			return fmt.Errorf("rider offer changed or crossed the duty zone")
		}
		return nil
	}
	start := func(key string) fulfillment.DutySession {
		t.Helper()
		result := send(releaseworkload.EdgeRequest{Method: http.MethodPost, Path: "/v1/rider/duty/start",
			Key: key, Body: []byte(`{"zone_id":"600001"}`)}, http.StatusCreated, "")
		var duty fulfillment.DutySession
		if json.Unmarshal(result.Body, &duty) != nil || duty.ID == "" || duty.RiderID != rider ||
			duty.Revision != 1 || duty.Status != "ACTIVE" || duty.ZoneID != activeZone || result.Header.Get("ETag") != `"1"` {
			t.Fatal("gateway did not return the new exact rider duty")
		}
		return duty
	}
	location := func(dutyID, key string, sequence int64, captured time.Time) releaseworkload.EdgeRequest {
		body, _ := json.Marshal(fulfillment.LocationUpdate{Sequence: sequence, Point: fulfillment.Point{Latitude: 0, Longitude: 0.001},
			AccuracyM: 8, CapturedAt: captured})
		path := "/v1/rider/location"
		if dutyID != "" {
			path = "/v1/rider/duties/" + dutyID + "/location"
		}
		return releaseworkload.EdgeRequest{Method: http.MethodPost, Path: path, Key: key, Body: body}
	}
	checkPoint := func(ctx context.Context, duty string, sequence int64, visible int) {
		t.Helper()
		var gotDuty string
		var gotSequence int64
		var gotVisible int
		if err := root.QueryRow(ctx, `
			SELECT duty_session_id::text,sequence,(SELECT count(*) FROM fulfillment.operational_rider_locations
				WHERE tenant_id=$1 AND country='IN' AND rider_identity_id=$2)
			FROM fulfillment.scoped_rider_locations WHERE tenant_id=$1 AND country='IN' AND rider_identity_id=$2`,
			tenant, rider).Scan(&gotDuty, &gotSequence, &gotVisible); err != nil || gotDuty != duty || gotSequence != sequence || gotVisible != visible {
			t.Fatalf("retained point diverged from exact duty: seq=%d, visible=%d (%v)", gotSequence, gotVisible, err)
		}
	}

	send(dutyRequest, http.StatusNotFound, "FULFILLMENT_NOT_FOUND")
	if err := readOffers(ctx, false); err != nil {
		t.Fatal(err)
	}
	first := start("release-edge-duty-first")
	firstLocation := location(first.ID, "release-edge-first-location", 1, time.Now().UTC())
	firstReceipt := send(firstLocation, http.StatusOK, "")
	checkPoint(ctx, first.ID, 1, 1)
	if err := readOffers(ctx, true); err != nil {
		t.Fatal(err)
	}
	end := releaseworkload.EdgeRequest{Method: http.MethodPost, Path: "/v1/rider/duties/" + first.ID + "/end",
		Key: "release-edge-end-first", IfMatch: first.Revision}
	endReceipt := send(end, http.StatusOK, "")
	if endReceipt.Header.Get("ETag") != `"2"` {
		t.Fatal("end receipt did not advance the exact first duty")
	}
	send(dutyRequest, http.StatusNotFound, "FULFILLMENT_NOT_FOUND")
	if err := readOffers(ctx, false); err != nil {
		t.Fatal(err)
	}
	checkPoint(ctx, first.ID, 1, 0)

	current := start("release-edge-duty-second")
	if current.ID == first.ID || current.Revision != first.Revision {
		t.Fatal("expected two distinct duties starting at the same revision")
	}
	send(location(first.ID, "release-edge-stale-location", 2, time.Now().UTC()), http.StatusConflict, "FULFILLMENT_REVISION_CONFLICT")
	send(location("", "release-edge-unbound-location", 2, time.Now().UTC()), http.StatusUnprocessableEntity, "FULFILLMENT_DUTY_REQUIRED")
	send(location(current.ID, "release-edge-old-capture", 2, first.StartedAt), http.StatusGone, "FULFILLMENT_LOCATION_STALE")
	staleEnd := end
	staleEnd.Key = "release-edge-stale-end"
	send(staleEnd, http.StatusConflict, "FULFILLMENT_REVISION_CONFLICT")
	for _, previous := range []struct {
		request releaseworkload.EdgeRequest
		result  releaseworkload.EdgeResponse
	}{{end, endReceipt}, {firstLocation, firstReceipt}} {
		replay := send(previous.request, http.StatusOK, "")
		if replay.Header.Get("Idempotency-Replayed") != "true" || !bytes.Equal(replay.Body, previous.result.Body) {
			t.Fatal("historical exact replay did not return its original receipt")
		}
	}
	checkPoint(ctx, first.ID, 1, 0)
	readDuty := func(ctx context.Context) error {
		response, err := edge.Request(ctx, dutyRequest)
		if err != nil || response.Status != http.StatusOK || response.Header.Get("ETag") != `"1"` ||
			response.Header.Get("Cache-Control") != "no-store" {
			return fmt.Errorf("rider duty HTTP %d %s (%v)", response.Status, response.ProblemCode(), err)
		}
		var duty fulfillment.DutySession
		if json.Unmarshal(response.Body, &duty) != nil || duty.ID != current.ID || duty.RiderID != rider ||
			duty.Revision != 1 || duty.Status != "ACTIVE" || duty.ZoneID != activeZone || duty.ActiveTasks != 0 || duty.EndedAt != nil {
			return fmt.Errorf("active duty changed or crossed rider scope")
		}
		return nil
	}
	secondLocation := location(current.ID, "release-edge-second-location", 2, time.Now().UTC())
	edge.CheckAuthority(t, ctx, root, releaseworkload.EdgeAuthorityScenario{
		Request: dutyRequest, FaultRequest: secondLocation, PrimaryStatus: http.StatusOK, OtherStatus: http.StatusNotFound,
		OtherCode: "FULFILLMENT_NOT_FOUND",
		Recover: func() {
			checkPoint(ctx, first.ID, 1, 0)
			result := send(secondLocation, http.StatusOK, "")
			if result.Header.Get("Idempotency-Replayed") != "" {
				t.Fatal("a location was admitted during the Identity fault")
			}
			replay := send(secondLocation, http.StatusOK, "")
			if replay.Header.Get("Idempotency-Replayed") != "true" || !bytes.Equal(replay.Body, result.Body) {
				t.Fatal("recovered location did not replay its exact receipt")
			}
			checkPoint(ctx, current.ID, 2, 1)
			if err := readDuty(ctx); err != nil {
				t.Fatal(err)
			}
			if err := readOffers(ctx, true); err != nil {
				t.Fatal(err)
			}
		},
	})

	operation := func(ctx context.Context, i int) error {
		if i%2 == 0 {
			return readDuty(ctx)
		}
		return readOffers(ctx, true)
	}
	if sustained {
		releaseworkload.RunSustained(t, t.Context(), "dispatch_edge_duty_offer_http", profile, budget, operation)
	} else {
		releaseworkload.Run(t, ctx, "dispatch_edge_duty_offer_http", planned, 8, budget, operation)
	}
	proofCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	checkPoint(proofCtx, current.ID, 2, 1)
	var active, ended, attendance, offered, outbox, receipts int
	if err = root.QueryRow(proofCtx, `SELECT
		(SELECT count(*) FROM fulfillment.duty_sessions WHERE tenant_id=$1 AND status='ACTIVE'),
		(SELECT count(*) FROM fulfillment.duty_sessions WHERE tenant_id=$1 AND status='ENDED'),
		(SELECT count(*) FROM fulfillment.attendance_entries WHERE tenant_id=$1),
		(SELECT count(*) FROM fulfillment.delivery_tasks WHERE tenant_id=$1 AND status='OFFERED'),
		(SELECT count(*) FROM fulfillment.delivery_sync_outbox WHERE tenant_id=$1),
		(SELECT count(*) FROM fulfillment.idempotency_records WHERE tenant_id=$1 AND subject_id=$2)`,
		tenant, rider).Scan(&active, &ended, &attendance, &offered, &outbox, &receipts); err != nil ||
		active != 1 || ended != 1 || attendance != 3 || offered != 2 || outbox != 0 || receipts != 5 {
		t.Fatalf("rider workflow changed owner state: active=%d ended=%d attendance=%d offered=%d outbox=%d receipts=%d (%v)",
			active, ended, attendance, offered, outbox, receipts, err)
	}
	edge.CheckMeasuredRequests(t, planned, map[string]any{
		"current_duty_reads": (planned + 1) / 2, "scoped_offer_reads": planned / 2,
		"off_duty_empty_offer_queue_verified": true, "other_rider_cannot_read_duty": true,
		"stale_duty_commands_and_unbound_location_denied": true, "historical_replay_preserved_without_operational_visibility": true,
		"identity_recovery_admitted_same_location_once": true, "rider_command_receipts": receipts, "delivery_sync_events": outbox,
	})
}
