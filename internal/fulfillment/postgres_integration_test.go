//go:build integration

package fulfillment

import (
	"context"
	"errors"
	"github.com/yazhsab/planext4u-backend/internal/bankverification"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	fulfillmentTenantOne   = "10000000-0000-4000-8000-000000000001"
	fulfillmentTenantTwo   = "10000000-0000-4000-8000-000000000002"
	fulfillmentRiderOne    = "20000000-0000-4000-8000-000000000001"
	fulfillmentRiderTwo    = "20000000-0000-4000-8000-000000000002"
	fulfillmentAdmin       = "30000000-0000-4000-8000-000000000001"
	fulfillmentDispatch    = "30000000-0000-4000-8000-000000000002"
	fulfillmentCustomer    = "40000000-0000-4000-8000-000000000001"
	fulfillmentVendor      = "40000000-0000-4000-8000-000000000002"
	fulfillmentFinanceOne  = "50000000-0000-4000-8000-000000000001"
	fulfillmentFinanceTwo  = "50000000-0000-4000-8000-000000000002"
	fulfillmentWorker      = "50000000-0000-4000-8000-000000000003"
	fulfillmentField       = "60000000-0000-4000-8000-000000000001"
	fulfillmentTerritory   = "70000000-0000-4000-8000-000000000001"
	fulfillmentFranchise   = "70000000-0000-4000-8000-000000000002"
	fulfillmentTask        = "80000000-0000-4000-8000-000000000001"
	fulfillmentOrder       = "90000000-0000-4000-8000-000000000001"
	fulfillmentPhoto       = "a0000000-0000-4000-8000-000000000001"
	fulfillmentDocumentOne = "a0000000-0000-4000-8000-000000000002"
	fulfillmentDocumentTwo = "a0000000-0000-4000-8000-000000000003"
)

func TestPostgresFulfillmentConcurrentAcceptanceRestartLifecycleAndControls(t *testing.T) {
	databaseURL := os.Getenv("FULFILLMENT_DATABASE_TEST_URL")
	if databaseURL == "" {
		t.Skip("FULFILLMENT_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `DROP SCHEMA IF EXISTS fulfillment CASCADE`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_, _ = pool.Exec(cleanup, `DROP SCHEMA IF EXISTS fulfillment CASCADE`)
	})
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
		"../../migrations/fulfillment/000027_exact_rider_duty_locations.up.sql",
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
	seedPostgresFulfillment(t, ctx, pool, now)
	service, err := NewPostgresService(pool, func() time.Time { return now })
	if service != nil {
		service.SetMediaValidator(domainTestMediaAuthority{})
		service.SetDispatchAuthority(domainTestDispatchAuthority{})
		service.SetBankAuthority(domainTestBankAuthority{})
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Ready(ctx); err != nil {
		t.Fatal(err)
	}

	admin := Actor{TenantID: fulfillmentTenantOne, Country: "IN", Subject: fulfillmentAdmin, Roles: []string{"OPS_ADMIN"}, MFAVerified: true}
	riders := []Actor{
		{TenantID: fulfillmentTenantOne, Country: "IN", Subject: fulfillmentRiderOne, Roles: []string{"RIDER"}},
		{TenantID: fulfillmentTenantOne, Country: "IN", Subject: fulfillmentRiderTwo, Roles: []string{"RIDER"}},
	}
	for index, rider := range riders {
		profile, replay, err := service.RegisterRider(rider, "rider-registration-postgres-000"+string(rune('1'+index)), RiderRegistrationRequest{FullName: "Production Rider", PhoneMasked: "****1234", VehicleType: "BIKE", VehicleNumber: "TN01AB1234", Documents: []RiderDocument{{Kind: "IDENTITY", AssetID: fulfillmentDocumentOne}, {Kind: "LICENSE", AssetID: fulfillmentDocumentTwo}}, BankReference: "bankref_production001", Zones: []string{"600001"}})
		if err != nil || replay || profile.Status != RiderKYCReview {
			t.Fatalf("register rider %d value=%#v replay=%t err=%v", index, profile, replay, err)
		}
		service.SetBankAuthority(nil)
		if _, _, err := service.ReviewRider(admin, "bank-review-unavailable-000"+string(rune('1'+index)), rider.Subject, profile.Revision, true, "Provider unavailable must deny"); !errors.Is(err, bankverification.ErrUnavailable) {
			t.Fatalf("rider bank authority bypass: %v", err)
		}
		service.SetBankAuthority(domainTestBankAuthority{})
		if index == 0 {
			originalID := profile.ID
			profile, _, err = service.ReviewRider(admin, "rider-reject-for-correction", rider.Subject, profile.Revision, false, "Please correct registration documents")
			if err != nil || profile.Status != RiderSuspended || profile.ReviewReason == "" {
				t.Fatalf("review feedback: %+v %v", profile, err)
			}
			draft := RiderRegistrationRequest{FullName: "Production Rider", VehicleType: "BIKE", VehicleNumber: "TN01AB1234", Documents: []RiderDocument{{Kind: "IDENTITY", AssetID: fulfillmentDocumentOne}, {Kind: "LICENSE", AssetID: fulfillmentDocumentTwo}}, BankReference: "bankref_production001", Zones: []string{"600001"}}
			if _, _, err = service.ResubmitRider(rider, "rider-resubmit-stale-key-01", 1, draft); !errors.Is(err, ErrConflict) {
				t.Fatalf("stale resubmission: %v", err)
			}
			profile, _, err = service.ResubmitRider(rider, "rider-resubmit-corrected-01", profile.Revision, draft)
			if err != nil || profile.ID != originalID || profile.Status != RiderKYCReview || profile.ReviewReason != "" {
				t.Fatalf("resubmission: %+v %v", profile, err)
			}
		}
		profile, replay, err = service.ReviewRider(admin, "rider-review-postgres-000000"+string(rune('1'+index)), rider.Subject, profile.Revision, true, "Verified production onboarding evidence")
		if err != nil || replay || profile.Status != RiderApproved || profile.BankStatus != "VERIFIED" {
			t.Fatalf("review rider %d value=%#v replay=%t err=%v", index, profile, replay, err)
		}
		duty, replay, err := service.StartDuty(rider, "rider-duty-start-postgres-000"+string(rune('1'+index)), "600001")
		if err != nil || replay || duty.Status != "ACTIVE" {
			t.Fatalf("start duty %d value=%#v replay=%t err=%v", index, duty, replay, err)
		}
	}

	dispatch := Actor{TenantID: fulfillmentTenantOne, Country: "IN", Subject: fulfillmentDispatch, Roles: []string{"DISPATCH"}, MFAVerified: true}
	task, err := service.SeedTask(dispatch, TaskSeed{ID: fulfillmentTask, OrderID: fulfillmentOrder, OrderType: "PRODUCT", RegionID: "CHENNAI", TerritoryID: fulfillmentTerritory, ZoneID: "600001", Pickup: Stop{Label: "Vendor", AddressToken: "pickup_token", Point: Point{Latitude: 13.0827, Longitude: 80.2707}}, Dropoff: Stop{Label: "Customer", AddressToken: "dropoff_token", Point: Point{Latitude: 13.083, Longitude: 80.271}}, DistanceMeters: 1200, Earning: Money{AmountMinor: 15000, Currency: "INR"}, DeliveryOTP: "123456", CustomerID: fulfillmentCustomer, CounterpartyID: fulfillmentVendor})
	if err != nil || task.Status != "READY_FOR_DISPATCH" {
		t.Fatalf("seed task=%#v err=%v", task, err)
	}
	task, _, err = service.OfferTask(dispatch, "dispatch-offer-postgres-0001", task.ID, task.Revision)
	if err != nil || task.Status != "OFFERED" {
		t.Fatalf("offer task=%#v err=%v", task, err)
	}

	type acceptance struct {
		rider Actor
		task  DeliveryTask
		err   error
	}
	results := make(chan acceptance, 2)
	var wait sync.WaitGroup
	for index, rider := range riders {
		wait.Add(1)
		go func(index int, rider Actor) {
			defer wait.Done()
			value, _, callErr := service.AcceptOffer(rider, "rider-accept-postgres-00000"+string(rune('1'+index)), task.ID, task.Revision)
			results <- acceptance{rider: rider, task: value, err: callErr}
		}(index, rider)
	}
	wait.Wait()
	close(results)
	var winner Actor
	var assigned DeliveryTask
	succeeded, conflicted := 0, 0
	for result := range results {
		if result.err == nil {
			succeeded++
			winner, assigned = result.rider, result.task
		} else if errors.Is(result.err, ErrConflict) {
			conflicted++
		} else {
			t.Fatalf("unexpected accept error: %v", result.err)
		}
	}
	if succeeded != 1 || conflicted != 1 || assigned.AssignedRiderID != winner.Subject {
		t.Fatalf("accept race succeeded=%d conflicted=%d assigned=%#v", succeeded, conflicted, assigned)
	}

	restarted, err := NewPostgresService(pool, func() time.Time { return now })
	if restarted != nil {
		restarted.SetMediaValidator(domainTestMediaAuthority{})
		restarted.SetDispatchAuthority(domainTestDispatchAuthority{})
		restarted.SetBankAuthority(domainTestBankAuthority{})
	}
	if err != nil {
		t.Fatal(err)
	}
	winnerIndex := 0
	if winner.Subject == fulfillmentRiderTwo {
		winnerIndex = 1
	}
	replayed, replay, err := restarted.AcceptOffer(winner, "rider-accept-postgres-00000"+string(rune('1'+winnerIndex)), task.ID, task.Revision)
	if err != nil || !replay || replayed.AssignedRiderID != winner.Subject {
		t.Fatalf("restart replay=%#v replay=%t err=%v", replayed, replay, err)
	}
	location, replay, err := restarted.UpdateLocation(winner, "rider-location-postgres-0001", LocationUpdate{Sequence: 1, Point: Point{Latitude: 13.0828, Longitude: 80.2708}, AccuracyM: 8, CapturedAt: now})
	if err != nil || replay || location.Sequence != 1 {
		t.Fatalf("location=%#v replay=%t err=%v", location, replay, err)
	}
	trackingCustomer := Actor{TenantID: fulfillmentTenantOne, Country: "IN", Subject: fulfillmentCustomer, Roles: []string{"CUSTOMER"}}
	if _, err := restarted.Location(trackingCustomer, winner.Subject); err != nil {
		t.Fatalf("customer tracking denied: %v", err)
	}
	unrelated := trackingCustomer
	unrelated.Subject = "40000000-0000-4000-8000-000000000099"
	if _, err := restarted.Location(unrelated, winner.Subject); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unrelated customer location leak: %v", err)
	}
	wrongRole := trackingCustomer
	wrongRole.Roles = []string{"RESTAURANT_VENDOR"}
	if _, err := restarted.Location(wrongRole, winner.Subject); !errors.Is(err, ErrNotFound) {
		t.Fatalf("customer impersonated vendor: %v", err)
	}
	offline := OfflineCommand{DeviceSequence: 1, CommandID: "offline-scoped-location-001", Kind: "LOCATION", Payload: map[string]any{"latitude": 13.083, "longitude": 80.271, "accuracy_m": 10.0, "captured_at": now.Format(time.RFC3339)}}
	recovered, err := restarted.RecoverOffline(winner, []OfflineCommand{offline})
	if err != nil || len(recovered) != 1 {
		t.Fatalf("offline apply: %v", err)
	}
	if _, err = restarted.RecoverOffline(winner, []OfflineCommand{offline}); err != nil {
		t.Fatalf("offline replay: %v", err)
	}
	tampered := offline
	tampered.Revision = 99
	if _, err = restarted.RecoverOffline(winner, []OfflineCommand{tampered}); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("tampered replay accepted: %v", err)
	}
	otherScope := winner
	otherScope.Country = "NG"
	if _, err = restarted.RecoverOffline(otherScope, []OfflineCommand{offline}); err == nil {
		t.Fatal("cross-country offline replay leaked")
	}
	otherScope = winner
	otherScope.TenantID = fulfillmentTenantTwo
	if _, err = restarted.RecoverOffline(otherScope, []OfflineCommand{offline}); err == nil {
		t.Fatal("cross-tenant offline replay leaked")
	}
	if _, err := pool.Exec(ctx, `CREATE FUNCTION fulfillment.reject_test_delivery_event() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'simulated outbox insert failure'; END $$; CREATE TRIGGER reject_test_delivery_event BEFORE INSERT ON fulfillment.delivery_sync_outbox FOR EACH ROW EXECUTE FUNCTION fulfillment.reject_test_delivery_event()`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := restarted.MarkPickedUp(winner, "pickup-atomic-outbox-test1", assigned.ID, assigned.Revision); err == nil {
		t.Fatal("pickup succeeded without durable event")
	}
	unchanged, err := loadPostgresTask(ctx, pool, winner.TenantID, winner.Country, assigned.ID, false)
	if err != nil || unchanged.Status != "ASSIGNED" || unchanged.Revision != assigned.Revision {
		t.Fatalf("pickup escaped rollback: %+v %v", unchanged, err)
	}
	if _, err := pool.Exec(ctx, `DROP TRIGGER reject_test_delivery_event ON fulfillment.delivery_sync_outbox; DROP FUNCTION fulfillment.reject_test_delivery_event()`); err != nil {
		t.Fatal(err)
	}
	pickedUp, _, err := restarted.MarkPickedUp(winner, "rider-pickup-postgres-00001", assigned.ID, assigned.Revision)
	if err != nil || pickedUp.Status != "PICKED_UP" {
		t.Fatalf("pickup=%#v err=%v", pickedUp, err)
	}

	restarted.SetMediaValidator(domainMediaValidatorFunc(func(_ context.Context, tenant, country, owner, id string, purpose media.Purpose, resources ...string) error {
		if owner != winner.Subject || id != fulfillmentPhoto || purpose != media.PurposeDeliveryPhoto || len(resources) != 1 || resources[0] != pickedUp.ID {
			t.Error("delivery media verification did not bind owner, purpose and task")
		}
		return media.ErrNotFound
	}))
	if _, _, err := restarted.CompleteDelivery(winner, "rider-complete-postgres-0001", pickedUp.ID, pickedUp.Revision, CompletionRequest{OTP: "123456", BlurredPhotoAssetID: fulfillmentPhoto}); !errors.Is(err, media.ErrNotFound) {
		t.Fatalf("invalid delivery evidence accepted: %v", err)
	}
	restarted.SetMediaValidator(domainTestMediaAuthority{})
	restarted.SetDispatchAuthority(domainTestDispatchAuthority{})
	restarted.SetBankAuthority(domainTestBankAuthority{})
	delivered, _, err := restarted.CompleteDelivery(winner, "rider-complete-postgres-0001", pickedUp.ID, pickedUp.Revision, CompletionRequest{OTP: "123456", BlurredPhotoAssetID: fulfillmentPhoto})
	if err != nil || delivered.Status != "DELIVERED" {
		t.Fatalf("delivered=%#v err=%v", delivered, err)
	}
	if _, err := restarted.Location(trackingCustomer, winner.Subject); !errors.Is(err, ErrNotFound) {
		t.Fatalf("tracking survived delivery: %v", err)
	}
	sink := &recordingDeliverySink{fail: true}
	if count, err := restarted.ProcessDeliveryEvents(ctx, sink, 100); err == nil || count != 0 || len(sink.events) != 0 {
		t.Fatalf("outbox failure did not block later revisions: count=%d events=%d err=%v", count, len(sink.events), err)
	}
	now = now.Add(3 * time.Second)
	syncRestart, _ := NewPostgresService(pool, func() time.Time { return now })
	if count, err := syncRestart.ProcessDeliveryEvents(ctx, sink, 100); err != nil || count != 3 || len(sink.events) != 3 {
		t.Fatalf("outbox recovery: count=%d events=%d err=%v", count, len(sink.events), err)
	}
	for index, status := range []string{"ASSIGNED", "PICKED_UP", "DELIVERED"} {
		event := sink.events[index]
		if event.Status != status || event.CustomerID != fulfillmentCustomer || event.CounterpartyID != fulfillmentVendor || event.RiderID != winner.Subject {
			t.Fatalf("incorrect event: %+v", event)
		}
	}
	if count, err := syncRestart.ProcessDeliveryEvents(ctx, sink, 100); err != nil || count != 0 {
		t.Fatalf("completed events repeated: %d %v", count, err)
	}
	ledger, err := restarted.Ledger(winner, winner.Subject)
	if err != nil || len(ledger) != 1 || ledger[0].Net.AmountMinor != 14213 {
		t.Fatalf("ledger=%#v err=%v", ledger, err)
	}

	customer := Actor{TenantID: fulfillmentTenantOne, Country: "IN", Subject: fulfillmentCustomer, Roles: []string{"CUSTOMER"}}
	conversation, err := restarted.Conversation(customer, fulfillmentOrder)
	if err != nil || len(conversation.ParticipantIDs) != 3 {
		t.Fatalf("conversation=%#v err=%v", conversation, err)
	}
	message, replay, err := restarted.SendMessage(customer, "chat-message-postgres-000001", conversation.ID, "Call me at +91 99999 99999")
	if err != nil || replay || !message.Redacted || message.Body == "Call me at +91 99999 99999" {
		t.Fatalf("message=%#v replay=%t err=%v", message, replay, err)
	}
	message, replay, err = restarted.MessageReceipt(winner, "chat-receipt-postgres-000001", conversation.ID, message.ID, "READ")
	if err != nil || replay || len(message.Receipts) != 2 {
		t.Fatalf("receipt=%#v replay=%t err=%v", message, replay, err)
	}

	payout, replay, err := restarted.RequestPayout(winner, "payout-request-postgres-0001", []string{ledger[0].ID})
	if err != nil || replay || payout.Status != "PENDING_REVIEW" {
		t.Fatalf("payout=%#v replay=%t err=%v", payout, replay, err)
	}
	financeOne := Actor{TenantID: fulfillmentTenantOne, Country: "IN", Subject: fulfillmentFinanceOne, Roles: []string{"FINANCE"}, MFAVerified: true}
	financeTwo := Actor{TenantID: fulfillmentTenantOne, Country: "IN", Subject: fulfillmentFinanceTwo, Roles: []string{"FINANCE"}, MFAVerified: true}
	payout, _, err = restarted.ApprovePayout(financeOne, "payout-approve-postgres-001", payout.ID, payout.Revision, "First finance approval completed")
	if err != nil || payout.Status != "FIRST_APPROVED" {
		t.Fatalf("first approval=%#v err=%v", payout, err)
	}
	payout, _, err = restarted.ApprovePayout(financeTwo, "payout-approve-postgres-002", payout.ID, payout.Revision, "Second finance approval completed")
	if err != nil || payout.Status != "APPROVED" {
		t.Fatalf("second approval=%#v err=%v", payout, err)
	}
	worker := Actor{TenantID: fulfillmentTenantOne, Country: "IN", Subject: fulfillmentWorker, Roles: []string{"PAYOUT_WORKER"}}
	_, _, err = restarted.ExecutePayout(worker, "payout-execute-postgres-001", payout.ID, payout.Revision, "provider_ref_0001", true)
	if !errors.Is(err, ErrPayoutAuthority) {
		t.Fatalf("operator boolean established paid authority: %v", err)
	}
	reconciliation, err := restarted.Reconcile(financeOne, winner.Subject)
	if err != nil || reconciliation.VarianceMinor != 0 || reconciliation.PaidMinor != 0 || reconciliation.PendingMinor != ledger[0].Net.AmountMinor {
		t.Fatalf("reconciliation=%#v err=%v", reconciliation, err)
	}

	field := Actor{TenantID: fulfillmentTenantOne, Country: "IN", Subject: fulfillmentField, Roles: []string{"FIELD_OFFICER"}}
	checkIn, replay, err := restarted.FieldCheckIn(field, "field-checkin-postgres-0001", fulfillmentTerritory, Point{Latitude: 13.0827, Longitude: 80.2707})
	if err != nil || replay || checkIn.DistanceM > 1 {
		t.Fatalf("check-in=%#v replay=%t err=%v", checkIn, replay, err)
	}
	attendance, err := restarted.Attendance(admin, fulfillmentField)
	if err != nil || len(attendance) != 1 {
		t.Fatalf("attendance=%#v err=%v", attendance, err)
	}
	dashboard, err := restarted.RegionalDashboard(admin, "CHENNAI")
	if err != nil || dashboard.Territories != 1 || dashboard.CompletedToday != 1 || len(dashboard.RecentFieldCheckIns) != 1 {
		t.Fatalf("dashboard=%#v err=%v", dashboard, err)
	}

	wrongTenant := Actor{TenantID: fulfillmentTenantTwo, Country: "IN", Subject: fulfillmentCustomer, Roles: []string{"CUSTOMER"}}
	if _, err := restarted.Conversation(wrongTenant, fulfillmentOrder); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant conversation error=%v", err)
	}
	var tasks, conversations, earnings, claims, replayRows int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM fulfillment.delivery_tasks),(SELECT count(*) FROM fulfillment.conversations),(SELECT count(*) FROM fulfillment.ledger_entries),(SELECT count(*) FROM fulfillment.payout_entry_claims),(SELECT count(*) FROM fulfillment.idempotency_records)`).Scan(&tasks, &conversations, &earnings, &claims, &replayRows); err != nil {
		t.Fatal(err)
	}
	if tasks != 1 || conversations != 1 || earnings != 1 || claims != 1 || replayRows < 15 {
		t.Fatalf("rows tasks=%d chats=%d earnings=%d claims=%d replays=%d", tasks, conversations, earnings, claims, replayRows)
	}

	declineTask, err := restarted.SeedTask(dispatch, postgresFulfillmentTaskSeed("80000000-0000-4000-8000-000000000011", "90000000-0000-4000-8000-000000000011"))
	if err != nil {
		t.Fatal(err)
	}
	declineTask, _, err = restarted.OfferTask(dispatch, "dispatch-decline-postgres-001", declineTask.ID, declineTask.Revision)
	if err != nil || !contains(declineTask.AllowedActions, "DECLINE") {
		t.Fatalf("decline offer=%#v err=%v", declineTask, err)
	}
	declineRequest := OfferDeclineRequest{ReasonCode: "TOO_FAR"}
	declined, replay, err := restarted.DeclineOffer(riders[0], "rider-decline-postgres-0001", declineTask.ID, declineTask.Revision, declineRequest)
	if err != nil || replay || declined.TaskID != declineTask.ID {
		t.Fatalf("declined=%#v replay=%t err=%v", declined, replay, err)
	}
	afterDeclineRestart, _ := NewPostgresService(pool, func() time.Time { return now })
	if afterDeclineRestart != nil {
		afterDeclineRestart.SetMediaValidator(domainTestMediaAuthority{})
		afterDeclineRestart.SetDispatchAuthority(domainTestDispatchAuthority{})
		afterDeclineRestart.SetBankAuthority(domainTestBankAuthority{})
	}
	declinedAgain, replay, err := afterDeclineRestart.DeclineOffer(riders[0], "rider-decline-postgres-0001", declineTask.ID, declineTask.Revision, declineRequest)
	if err != nil || !replay || declinedAgain.TaskID != declined.TaskID {
		t.Fatalf("durable decline replay=%#v replay=%t err=%v", declinedAgain, replay, err)
	}
	if offers, err := afterDeclineRestart.Offers(riders[0]); err != nil || len(offers) != 0 {
		t.Fatalf("declining rider offers=%#v err=%v", offers, err)
	}
	if offers, err := afterDeclineRestart.Offers(riders[1]); err != nil || len(offers) != 1 {
		t.Fatalf("other rider offers=%#v err=%v", offers, err)
	}
	if _, _, err := afterDeclineRestart.AcceptOffer(riders[0], "rider-accept-after-decline-pg", declineTask.ID, declineTask.Revision); !errors.Is(err, ErrConflict) {
		t.Fatalf("same rider accepted declined offer: %v", err)
	}
	acceptedByOther, _, err := afterDeclineRestart.AcceptOffer(riders[1], "rider-other-accept-postgres", declineTask.ID, declineTask.Revision)
	if err != nil || acceptedByOther.AssignedRiderID != riders[1].Subject {
		t.Fatalf("other rider acceptance=%#v err=%v", acceptedByOther, err)
	}

	if _, _, err := afterDeclineRestart.Reassign(dispatch, "reassign-revoke-chat-0001", acceptedByOther.ID, acceptedByOther.Revision, "Rider is no longer available"); err != nil {
		t.Fatal(err)
	}
	if _, err := afterDeclineRestart.Conversation(riders[1], acceptedByOther.OrderID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("reassigned rider retained chat access: %v", err)
	}

	expiredTask, _ := restarted.SeedTask(dispatch, postgresFulfillmentTaskSeed("80000000-0000-4000-8000-000000000012", "90000000-0000-4000-8000-000000000012"))
	expiredTask, _, _ = restarted.OfferTask(dispatch, "dispatch-expired-postgres-001", expiredTask.ID, expiredTask.Revision)
	expiredService, _ := NewPostgresService(pool, func() time.Time { return now.Add(301 * time.Second) })
	if expiredService != nil {
		expiredService.SetMediaValidator(domainTestMediaAuthority{})
		expiredService.SetDispatchAuthority(domainTestDispatchAuthority{})
		expiredService.SetBankAuthority(domainTestBankAuthority{})
	}
	if _, _, err := expiredService.DeclineOffer(riders[0], "rider-expired-postgres-0001", expiredTask.ID, expiredTask.Revision, OfferDeclineRequest{ReasonCode: "ENDING_DUTY"}); !errors.Is(err, ErrOfferExpired) {
		t.Fatalf("expired postgres decline error=%v", err)
	}

	raceTask, _ := restarted.SeedTask(dispatch, postgresFulfillmentTaskSeed("80000000-0000-4000-8000-000000000013", "90000000-0000-4000-8000-000000000013"))
	raceTask, _, _ = restarted.OfferTask(dispatch, "dispatch-race-postgres-0001", raceTask.ID, raceTask.Revision)
	decisionResults := make(chan error, 2)
	wait = sync.WaitGroup{}
	wait.Add(2)
	go func() {
		defer wait.Done()
		_, _, callErr := restarted.AcceptOffer(riders[0], "rider-race-accept-postgres", raceTask.ID, raceTask.Revision)
		decisionResults <- callErr
	}()
	go func() {
		defer wait.Done()
		_, _, callErr := restarted.DeclineOffer(riders[0], "rider-race-decline-postgres", raceTask.ID, raceTask.Revision, OfferDeclineRequest{ReasonCode: "VEHICLE_OR_CAPACITY"})
		decisionResults <- callErr
	}()
	wait.Wait()
	close(decisionResults)
	decisionSucceeded, decisionConflicted := 0, 0
	for callErr := range decisionResults {
		switch {
		case callErr == nil:
			decisionSucceeded++
		case errors.Is(callErr, ErrConflict):
			decisionConflicted++
		default:
			t.Fatalf("postgres decision race error=%v", callErr)
		}
	}
	if decisionSucceeded != 1 || decisionConflicted != 1 {
		t.Fatalf("postgres decision race succeeded=%d conflicted=%d", decisionSucceeded, decisionConflicted)
	}
}

func postgresFulfillmentTaskSeed(id, orderID string) TaskSeed {
	return TaskSeed{ID: id, OrderID: orderID, OrderType: "PRODUCT", RegionID: "CHENNAI", TerritoryID: fulfillmentTerritory, ZoneID: "600001", Pickup: Stop{Label: "Vendor", AddressToken: "pickup_token", Point: Point{Latitude: 13.0827, Longitude: 80.2707}}, Dropoff: Stop{Label: "Customer", AddressToken: "dropoff_token", Point: Point{Latitude: 13.083, Longitude: 80.271}}, DistanceMeters: 1200, Earning: Money{AmountMinor: 15000, Currency: "INR"}, DeliveryOTP: "123456", CustomerID: fulfillmentCustomer, CounterpartyID: fulfillmentVendor}
}

func seedPostgresFulfillment(t *testing.T, ctx context.Context, pool *pgxpool.Pool, now time.Time) {
	t.Helper()
	_, err := pool.Exec(ctx, `
		INSERT INTO fulfillment.policies (tenant_id,country,version,offer_ttl_seconds,location_ttl_seconds,chat_after_delivery_seconds,settlement_cooling_seconds,commission_basis_points,tax_basis_points,updated_at)
		VALUES ($1,'IN','fulfillment-v1',300,120,7200,0,500,500,$2)`, fulfillmentTenantOne, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO fulfillment.territories (id,tenant_id,country,region_id,franchise_identity_id,name,center_latitude,center_longitude,radius_km,postal_codes)
		VALUES ($1,$2,'IN','CHENNAI',$3,'Chennai Central',13.0827,80.2707,5,ARRAY['600001'])`, fulfillmentTerritory, fulfillmentTenantOne, fulfillmentFranchise)
	if err != nil {
		t.Fatal(err)
	}
}
