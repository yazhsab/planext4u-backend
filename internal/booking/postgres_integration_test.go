//go:build integration

package booking

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

func TestPostgresBookingCapacityReplayRestartLifecycleAndIsolation(t *testing.T) {
	databaseURL := os.Getenv("BOOKING_DATABASE_TEST_URL")
	if databaseURL == "" {
		t.Skip("BOOKING_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `DROP SCHEMA IF EXISTS booking CASCADE; DROP SCHEMA IF EXISTS commerce CASCADE`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_, _ = pool.Exec(cleanup, `DROP SCHEMA IF EXISTS booking CASCADE; DROP SCHEMA IF EXISTS commerce CASCADE`)
	})
	for _, path := range []string{
		"../../migrations/platform/000001_service_roles.up.sql",
		"../../migrations/platform/000004_booking_roles.up.sql",
		"../../migrations/commerce/000001_commerce.up.sql",
		"../../migrations/commerce/000002_checkout_pricing.up.sql",
		"../../migrations/commerce/000003_customer_address_book.up.sql",
		"../../migrations/commerce/000006_booking_destination_reader.up.sql",
		"../../migrations/booking/000001_booking.up.sql",
		"../../migrations/booking/000002_durable_runtime.up.sql",
		"../../migrations/booking/000004_scrub_replay_start_codes.up.sql",
		"../../migrations/booking/000005_service_destination.up.sql",
		"../../migrations/booking/000006_creation_intents.up.sql",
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
	seedPostgresBooking(t, ctx, pool, now)
	var addressReadable, addressWritable bool
	if err := pool.QueryRow(ctx, `SELECT has_table_privilege('planext4u_booking_runtime','commerce.customer_addresses','SELECT'),has_table_privilege('planext4u_booking_runtime','commerce.customer_addresses','UPDATE')`).Scan(&addressReadable, &addressWritable); err != nil || !addressReadable || addressWritable {
		t.Fatalf("booking destination authority grants read=%v write=%v err=%v", addressReadable, addressWritable, err)
	}
	payments := newBookingPaymentFake(now)
	wallets := &bookingWalletFake{}
	otpKey := []byte("booking-otp-test-key-32-bytes!!!")
	service, err := NewPostgresService(pool, payments, wallets, func() time.Time { return now }, otpKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	scope := Scope{TenantID: bookingTenantOne, Country: "IN", CustomerID: bookingCustomerOne}
	offerings, err := service.Offerings(scope, "600001", "")
	if err != nil || len(offerings) != 1 || offerings[0].ProviderName != "P4U Verified Services" {
		t.Fatalf("offerings=%#v err=%v", offerings, err)
	}
	slots, err := service.Slots(scope, bookingOfferingOne, now, now.Add(48*time.Hour))
	if err != nil || len(slots) != 2 || slots[0].Remaining != 1 {
		t.Fatalf("slots=%#v err=%v", slots, err)
	}

	otherScope := Scope{TenantID: bookingTenantOne, Country: "IN", CustomerID: bookingCustomerTwo}
	type holdResult struct {
		value SlotHold
		err   error
	}
	holds := make(chan holdResult, 2)
	var wait sync.WaitGroup
	for index, candidate := range []Scope{scope, otherScope} {
		wait.Add(1)
		go func(index int, candidate Scope) {
			defer wait.Done()
			value, _, callErr := service.Hold(candidate, "booking-hold-concurrent-000"+string(rune('1'+index)), bookingSlotOne, "600001")
			holds <- holdResult{value: value, err: callErr}
		}(index, candidate)
	}
	wait.Wait()
	close(holds)
	var winningScope Scope
	var hold SlotHold
	succeeded, unavailable := 0, 0
	for result := range holds {
		if result.err == nil {
			succeeded++
			hold = result.value
			if result.value.scope.CustomerID == bookingCustomerOne {
				winningScope = scope
			} else {
				winningScope = otherScope
			}
		} else if errors.Is(result.err, ErrSlotUnavailable) {
			unavailable++
		} else {
			t.Fatalf("unexpected hold error: %v", result.err)
		}
	}
	if succeeded != 1 || unavailable != 1 {
		t.Fatalf("capacity race succeeded=%d unavailable=%d", succeeded, unavailable)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO commerce.customer_addresses (id,tenant_id,country,customer_identity_id,label,line1,line2,postal_code,locality,revision,created_at,updated_at) VALUES ($1,$2,'IN',$3,'Home','42 Service Lane','','600001','Chennai',1,$4,$4)`, postgresServiceAddressID, winningScope.TenantID, winningScope.CustomerID, now); err != nil {
		t.Fatal(err)
	}
	for _, mutation := range []string{
		`UPDATE commerce.customer_addresses SET active=false`,
		`UPDATE commerce.customer_addresses SET active=true,postal_code='600002'`,
		`UPDATE commerce.customer_addresses SET postal_code='600001',customer_identity_id='a0f916dd-cf35-4c7c-b3cc-cf4cf42b031b'`,
	} {
		if _, err := pool.Exec(ctx, mutation); err != nil {
			t.Fatal(err)
		}
		if _, _, err := service.Create(ctx, winningScope, "booking-create-postgres-0001", CreateBookingRequest{AddressID: postgresServiceAddressID, HoldID: hold.ID, PaymentMethod: payment.MethodWallet}); !errors.Is(err, ErrAddressRequired) {
			t.Fatalf("invalid address authority accepted: %v", err)
		}
	}
	if payments.CreateCalls() != 0 || wallets.RedeemCalls() != 0 {
		t.Fatal("invalid address caused financial effects")
	}
	if _, err := pool.Exec(ctx, `UPDATE commerce.customer_addresses SET customer_identity_id=$1`, winningScope.CustomerID); err != nil {
		t.Fatal(err)
	}
	created, replay, err := service.Create(ctx, winningScope, "booking-create-postgres-0001", CreateBookingRequest{AddressID: postgresServiceAddressID, HoldID: hold.ID, PaymentMethod: payment.MethodWallet})
	if err != nil || replay || created.Status != StatusRequested || created.Revision != 1 || created.Payment.Status != payment.StatusCaptured {
		t.Fatalf("created=%#v replay=%t err=%v", created, replay, err)
	}
	restarted, err := NewPostgresService(pool, payments, wallets, func() time.Time { return now }, otpKey)
	if err != nil {
		t.Fatal(err)
	}
	replayed, replay, err := restarted.Create(ctx, winningScope, "booking-create-postgres-0001", CreateBookingRequest{AddressID: postgresServiceAddressID, HoldID: hold.ID, PaymentMethod: payment.MethodWallet})
	if err != nil || !replay || replayed.ID != created.ID || payments.CreateCalls() != 1 || wallets.RedeemCalls() != 1 {
		t.Fatalf("restart replay=%#v replay=%t payments=%d wallets=%d err=%v", replayed, replay, payments.CreateCalls(), wallets.RedeemCalls(), err)
	}
	provider := Actor{TenantID: bookingTenantOne, Country: "IN", Subject: bookingProviderOne, Roles: []string{"SERVICE_VENDOR"}}
	if pending, err := restarted.Get(provider, created.ID); err != nil || pending.ServiceAddress != nil {
		t.Fatalf("pending destination disclosure: %+v %v", pending, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE commerce.customer_addresses SET line1='Changed after booking',revision=revision+1`); err != nil {
		t.Fatal(err)
	}
	accepted, _, err := restarted.ProviderTransition(provider, "booking-accept-postgres-001", created.ID, 1, StatusAccepted, "Accepted by provider")
	if err != nil || accepted.StartOTP != "" || accepted.Revision != 2 {
		t.Fatalf("accepted=%#v err=%v", accepted, err)
	}
	if accepted.ServiceAddress == nil || accepted.ServiceAddress.Line1 != "42 Service Lane" {
		t.Fatalf("immutable accepted destination: %+v", accepted.ServiceAddress)
	}
	loaded, err := restarted.Get(Actor{TenantID: winningScope.TenantID, Country: winningScope.Country, Subject: winningScope.CustomerID, Roles: []string{"CUSTOMER"}}, created.ID)
	if err != nil || loaded.StartOTP == "" || len(loaded.Timeline) != 2 {
		t.Fatalf("customer loaded=%#v err=%v", loaded, err)
	}
	for _, transition := range []Status{StatusProviderEnRoute, StatusArrived, StatusStartOTPRequired} {
		accepted, _, err = restarted.ProviderTransition(provider, "booking-transition-"+stringsForKey(string(transition)), created.ID, accepted.Revision, transition, "Provider progress")
		if err != nil {
			t.Fatalf("transition %s: %v", transition, err)
		}
	}
	started, _, err := restarted.Start(provider, "booking-start-postgres-0001", created.ID, accepted.Revision, loaded.StartOTP)
	if err != nil || started.Status != StatusInProgress {
		t.Fatalf("started=%#v err=%v", started, err)
	}
	var storedStartFingerprint string
	if err := pool.QueryRow(ctx, `SELECT request_fingerprint FROM booking.idempotency_records WHERE idempotency_key='service-start:booking-start-postgres-0001'`).Scan(&storedStartFingerprint); err != nil || storedStartFingerprint == bookingFingerprint(fmt.Sprintf("%s\x00%d\x00%s", created.ID, accepted.Revision, loaded.StartOTP)) {
		t.Fatalf("start code fingerprint is not keyed: %v", err)
	}
	evidenceRequired, _, err := restarted.ProviderTransition(provider, "booking-evidence-postgres-01", created.ID, started.Revision, StatusCompletionEvidenceRequired, "Work finished")
	if err != nil {
		t.Fatal(err)
	}
	var plaintextReplays int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM booking.idempotency_records WHERE response_payload ? 'start_otp'`).Scan(&plaintextReplays); err != nil || plaintextReplays != 0 {
		t.Fatalf("start code leaked to replay: count=%d err=%v", plaintextReplays, err)
	}
	if _, _, err := restarted.Complete(provider, "booking-complete-postgres-01", created.ID, evidenceRequired.Revision, bookingAssetOne); !errors.Is(err, media.ErrDependency) {
		t.Fatalf("completion bypassed absent media authority: %v", err)
	}
	restarted.SetMediaValidator(bookingMediaAuthorityFunc(func(_ context.Context, tenant, country, owner, id string, purpose media.Purpose, resources ...string) error {
		if tenant != provider.TenantID || country != provider.Country || owner != provider.Subject || id != bookingAssetOne || purpose != media.PurposeServiceCompletion || len(resources) != 1 || resources[0] != created.ID {
			t.Error("completion evidence not bound to canonical provider, purpose and booking")
		}
		return media.ErrConflict
	}))
	if _, _, err := restarted.Complete(provider, "booking-complete-postgres-01", created.ID, evidenceRequired.Revision, bookingAssetOne); !errors.Is(err, media.ErrConflict) {
		t.Fatalf("completion accepted rejected media evidence: %v", err)
	}
	restarted.SetMediaValidator(bookingMediaAuthorityFunc(func(context.Context, string, string, string, string, media.Purpose, ...string) error { return nil }))
	completed, _, err := restarted.Complete(provider, "booking-complete-postgres-01", created.ID, evidenceRequired.Revision, bookingAssetOne)
	if err != nil || completed.CompletionEvidence == nil || completed.Status != StatusCompletedPendingConfirmation {
		t.Fatalf("completed=%#v err=%v", completed, err)
	}
	confirmed, _, err := restarted.ConfirmCompletion(winningScope, "booking-confirm-postgres-001", created.ID, completed.Revision)
	if err != nil || confirmed.Status != StatusCompleted {
		t.Fatalf("confirmed=%#v err=%v", confirmed, err)
	}
	if replayed, replay, err := restarted.ProviderTransition(provider, "booking-accept-postgres-001", created.ID, 1, StatusAccepted, "Accepted by provider"); err != nil || !replay || replayed.ServiceAddress != nil {
		t.Fatalf("terminal mutation replay disclosed destination: %+v %v", replayed, err)
	}
	wrongTenant := Actor{TenantID: bookingTenantTwo, Country: "IN", Subject: winningScope.CustomerID, Roles: []string{"CUSTOMER"}}
	if _, err := restarted.Get(wrongTenant, created.ID); !errors.Is(err, ErrBookingNotFound) {
		t.Fatalf("cross-tenant get=%v", err)
	}
	var bookingCount, timelineCount, replayCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM booking.bookings`).Scan(&bookingCount); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM booking.timeline_events WHERE booking_id=$1`, created.ID).Scan(&timelineCount); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM booking.idempotency_records`).Scan(&replayCount); err != nil {
		t.Fatal(err)
	}
	if bookingCount != 1 || timelineCount != 9 || replayCount < 10 {
		t.Fatalf("booking rows=%d timeline=%d replay=%d", bookingCount, timelineCount, replayCount)
	}
	declineHold, _, err := restarted.Hold(winningScope, "decline-postgres-hold-0001", bookingSlotTwo, "600001")
	if err != nil {
		t.Fatal(err)
	}
	toDecline, _, err := restarted.Create(ctx, winningScope, "decline-postgres-create-01", CreateBookingRequest{AddressID: postgresServiceAddressID, HoldID: declineHold.ID, PaymentMethod: payment.MethodWallet})
	if err != nil {
		t.Fatal(err)
	}
	payments.failBeforeRefundIntent = true
	declined, replay, err := restarted.ProviderTransition(provider, "decline-postgres-command1", toDecline.ID, toDecline.Revision, StatusDeclined, "Provider cannot fulfill this appointment")
	if err != nil || replay || declined.Status != StatusDeclineRequested || declined.Payment.Status != payment.StatusCaptured {
		t.Fatalf("declined booking=%+v replay=%v err=%v", declined, replay, err)
	}
	if _, _, err := restarted.ProviderTransition(provider, "accept-during-decline-request", toDecline.ID, declined.Revision, StatusAccepted, "Cannot race an accepted decline"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("accept raced decline: %v", err)
	}
	pendingSlots, err := restarted.Slots(winningScope, bookingOfferingOne, now, now.Add(48*time.Hour))
	if err != nil || len(pendingSlots) != 2 || pendingSlots[1].Remaining != 2 {
		t.Fatalf("pending compensation retained declined appointment capacity: %+v %v", pendingSlots, err)
	}
	declineRestart, _ := NewPostgresService(pool, payments, wallets, func() time.Time { return now }, otpKey)
	if count, err := declineRestart.RecoverProviderDeclines(ctx, 100); err == nil || count != 0 {
		t.Fatalf("unavailable refund authority did not retain durable intent: %d %v", count, err)
	}
	payments.failBeforeRefundIntent = false
	if count, err := declineRestart.RecoverProviderDeclines(ctx, 100); err != nil || count != 1 {
		t.Fatalf("decline recovery: %d %v", count, err)
	}
	if count, err := declineRestart.RecoverProviderDeclines(ctx, 100); err != nil || count != 0 {
		t.Fatalf("duplicate decline recovery: %d %v", count, err)
	}
	if _, replay, err := declineRestart.ProviderTransition(provider, "decline-postgres-command1", toDecline.ID, toDecline.Revision, StatusDeclined, "Provider cannot fulfill this appointment"); err != nil || !replay {
		t.Fatalf("decline replay=%v err=%v", replay, err)
	}
	if payments.RefundCalls() != 1 {
		t.Fatalf("decline repeated refund: %d", payments.RefundCalls())
	}
	declineSlots, err := declineRestart.Slots(winningScope, bookingOfferingOne, now, now.Add(48*time.Hour))
	if err != nil || len(declineSlots) != 2 || declineSlots[1].Remaining != 2 {
		t.Fatalf("decline capacity retained: %+v %v", declineSlots, err)
	}
}

func seedPostgresBooking(t *testing.T, ctx context.Context, pool *pgxpool.Pool, now time.Time) {
	t.Helper()
	_, err := pool.Exec(ctx, `
		INSERT INTO booking.offerings
		(id,tenant_id,country,provider_id,category_id,name,summary,duration_minutes,price_minor,advance_minor,currency,payment_mode,cancellation_policy_ref,reschedule_policy_ref,active,revision,created_at,updated_at,provider_name,verified_provider,rating_average,completed_bookings,live_engagements)
		VALUES ($1,$2,'IN',$3,$4,'Home electrical repair','Verified local electrician',60,50000,10000,'INR','FULL','cancel-v1','reschedule-v1',true,1,$5,$5,'P4U Verified Services',true,4.8,120,3)`, bookingOfferingOne, bookingTenantOne, bookingProviderOne, bookingCategoryOne, now)
	if err == nil {
		_, err = pool.Exec(ctx, `INSERT INTO booking.service_zones (offering_id,postal_code) VALUES ($1,'600001')`, bookingOfferingOne)
	}
	if err == nil {
		_, err = pool.Exec(ctx, `INSERT INTO booking.slots (id,offering_id,provider_id,starts_at,ends_at,timezone,capacity,buffer_minutes,policy_version,provider_revision) VALUES ($1,$2,$3,$4,$5,'Asia/Kolkata',1,15,'policy-v1',1),($6,$2,$3,$7,$8,'Asia/Kolkata',2,15,'policy-v1',1)`, bookingSlotOne, bookingOfferingOne, bookingProviderOne, now.Add(24*time.Hour), now.Add(25*time.Hour), bookingSlotTwo, now.Add(26*time.Hour), now.Add(27*time.Hour))
	}
	if err == nil {
		_, err = pool.Exec(ctx, `INSERT INTO booking.policies (tenant_id,country,version,hold_ttl_seconds,cancellation_cutoff_seconds,maximum_free_reschedules,start_otp_validity_seconds,completion_confirm_seconds,wallet_point_value_minor,updated_at) VALUES ($1,'IN','policy-v1',600,3600,2,86400,172800,100,$2)`, bookingTenantOne, now)
	}
	if err != nil {
		t.Fatal(err)
	}
}

type bookingPaymentFake struct {
	mu                     sync.Mutex
	clock                  func() time.Time
	values                 map[string]payment.Payment
	creates                int
	refunds                int
	failBeforeRefundIntent bool
}

func newBookingPaymentFake(now time.Time) *bookingPaymentFake {
	return &bookingPaymentFake{clock: func() time.Time { return now }, values: map[string]payment.Payment{}}
}

func (fake *bookingPaymentFake) Create(scope payment.Scope, key, reference string, method payment.Method, amount payment.Money) (payment.Payment, bool, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte(key)).String()
	if value, exists := fake.values[id]; exists {
		return value, true, nil
	}
	fake.creates++
	value := payment.Payment{ID: id, OrderReference: reference, Method: method, Status: payment.StatusCaptured, Amount: amount, CreatedAt: fake.clock(), UpdatedAt: fake.clock()}
	fake.values[id] = value
	return value, false, nil
}

func (fake *bookingPaymentFake) FindPaymentByCommand(ctx context.Context, scope payment.Scope, key string) (payment.Payment, bool, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte(key)).String()
	value, found := fake.values[id]
	return value, found, nil
}

func (fake *bookingPaymentFake) Get(_ payment.Scope, id string) (payment.Payment, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	value, exists := fake.values[id]
	if !exists {
		return payment.Payment{}, payment.ErrPaymentNotFound
	}
	return value, nil
}

func (fake *bookingPaymentFake) RequestRefund(_ payment.Scope, id string, amount payment.Money) (payment.Payment, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	value := fake.values[id]
	if value.Status == payment.StatusRefundSubmitted {
		return value, nil
	}
	fake.refunds++
	value.Status = payment.StatusRefundSubmitted
	value.RefundAmount = &amount
	fake.values[id] = value
	return value, nil
}

func (fake *bookingPaymentFake) RequestRefundOnce(_ context.Context, scope payment.Scope, id string, amount payment.Money, _ string) (payment.Payment, error) {
	if fake.failBeforeRefundIntent {
		return payment.Payment{}, payment.ErrProviderUnavailable
	}
	return fake.RequestRefund(scope, id, amount)
}

func (fake *bookingPaymentFake) RefundCalls() int {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	return fake.refunds
}

func (fake *bookingPaymentFake) CancelUncaptured(_ payment.Scope, id string) (payment.Payment, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	value := fake.values[id]
	value.Status = payment.StatusCancelled
	fake.values[id] = value
	return value, nil
}

func (fake *bookingPaymentFake) CreateCalls() int {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	return fake.creates
}

type bookingWalletFake struct {
	mu      sync.Mutex
	redeems int
	entries map[string]wallet.LedgerEntry
}

func (fake *bookingWalletFake) Redeem(_ wallet.Scope, key, reference string, points int64) (wallet.LedgerEntry, bool, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if entry, found := fake.entries[key]; found {
		return entry, true, nil
	}
	fake.redeems++
	entry := wallet.LedgerEntry{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte(key)).String(), SourceReference: reference, DeltaPoints: -points}
	if fake.entries == nil {
		fake.entries = map[string]wallet.LedgerEntry{}
	}
	fake.entries[key] = entry
	return entry, false, nil
}

func (fake *bookingWalletFake) FindDebitByCommand(ctx context.Context, scope wallet.Scope, key string) (wallet.LedgerEntry, bool, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	value, found := fake.entries[key]
	return value, found, nil
}

func (fake *bookingWalletFake) ReverseDebit(_ wallet.Scope, key, _, _ string) (wallet.LedgerEntry, bool, error) {
	return wallet.LedgerEntry{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte(key)).String()}, false, nil
}

func (fake *bookingWalletFake) RedeemCalls() int {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	return fake.redeems
}

func stringsForKey(value string) string {
	value = string([]byte(value))
	return "postgres-" + value + "-0001"
}

const (
	postgresServiceAddressID = "49b31c56-d64e-4bf4-8e3a-e866b803714d"
	bookingTenantOne         = "e2cda421-4a34-445f-85be-74e93501d184"
	bookingTenantTwo         = "5be35137-d605-4369-adbd-5cdb4a0f3401"
	bookingCustomerOne       = "0d45422b-c657-40d5-9f88-32be2b88c9ca"
	bookingCustomerTwo       = "2c86bef8-f0b7-4b9a-89cb-b012895a47e7"
	bookingProviderOne       = "ece509ab-a3fe-4ffd-a3bf-06d81b8ead38"
	bookingCategoryOne       = "bd83b1cb-dce0-4e75-8658-216f5bb0a0e6"
	bookingOfferingOne       = "4cd36ca5-ceb0-44d4-8b82-a6a70b33e8d6"
	bookingSlotOne           = "e171556b-b9bc-45f4-8984-38c904ea249e"
	bookingSlotTwo           = "12276a34-a8a9-4f24-81df-380eaf8a7bb6"
	bookingAssetOne          = "05564844-c270-4389-a404-c3684f578d2a"
)
