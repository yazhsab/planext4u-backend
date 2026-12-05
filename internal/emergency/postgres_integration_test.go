//go:build integration

package emergency

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	emergencyTenantOne    = "11000000-0000-4000-8000-000000000001"
	emergencyTenantTwo    = "11000000-0000-4000-8000-000000000002"
	emergencyCustomer     = "21000000-0000-4000-8000-000000000001"
	emergencyResponderOne = "31000000-0000-4000-8000-000000000001"
	emergencyResponderTwo = "31000000-0000-4000-8000-000000000002"
	emergencyAdmin        = "41000000-0000-4000-8000-000000000001"
	emergencyRider        = "51000000-0000-4000-8000-000000000001"
)

func emergencyFixture(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	databaseURL := os.Getenv("EMERGENCY_RETRY_PRIVACY_DATABASE_TEST_URL")
	if databaseURL == "" {
		databaseURL = os.Getenv("EMERGENCY_DATABASE_TEST_URL")
	}
	if databaseURL == "" {
		t.Skip("a disposable emergency test database is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	// Exclusively claim an empty fixture. Refuse to touch any existing schema.
	if _, err := pool.Exec(ctx, `CREATE SCHEMA emergency`); err != nil {
		t.Fatalf("emergency integration requires an empty disposable database: %v", err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := pool.Exec(cleanup, `DROP SCHEMA emergency CASCADE`); err != nil {
			t.Errorf("drop owned emergency fixture: %v", err)
		}
	})
	for _, path := range []string{
		"platform/000006_phase5_roles.up.sql",
		"emergency/000001_emergency.up.sql",
		"emergency/000002_durable_emergency_runtime.up.sql",
	} {
		if err := applyEmergencyFixtureMigration(ctx, pool, path); err != nil {
			t.Fatalf("apply %s: %v", path, err)
		}
	}
	return ctx, pool
}

func applyEmergencyFixtureMigration(ctx context.Context, pool *pgxpool.Pool, path string) error {
	migration, err := os.ReadFile("../../migrations/" + path)
	if err != nil {
		return err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, string(migration)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

const emergencyRetryUpgrade = "emergency/000004_private_retry_references.up.sql"
const emergencyRetryDowngrade = "emergency/000004_private_retry_references.down.sql"

func TestPostgresEmergencyEncryptionAssignmentRestartLifecycleAndIsolation(t *testing.T) {
	ctx, pool := emergencyFixture(t)
	if err := applyEmergencyFixtureMigration(ctx, pool, emergencyRetryUpgrade); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	_, err := pool.Exec(ctx, `INSERT INTO emergency.policies (tenant_id,country,version,assignment_sla_seconds,location_max_age_seconds,updated_at) VALUES ($1,'IN','emergency-v1',300,120,$2)`, emergencyTenantOne, now)
	if err != nil {
		t.Fatal(err)
	}
	key := []byte("emergency-encryption-key-32-byte")
	service, err := NewPostgresService(pool, func() time.Time { return now }, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	customer := Actor{TenantID: emergencyTenantOne, Country: "IN", Subject: emergencyCustomer, Roles: []string{"CUSTOMER"}}
	input := CreateRequest{Category: "MEDICAL", Description: "Urgent medical assistance required", Priority: "CRITICAL", LocationConsent: true, Location: Location{Latitude: 13.0827, Longitude: 80.2707, AccuracyM: 5}}
	const createKey = "emergency-create-postgres-0001"
	type createResult struct {
		value  Request
		replay bool
		err    error
	}
	creates := make(chan createResult, 2)
	for range 2 {
		go func() {
			value, replay, err := service.Create(customer, createKey, input)
			creates <- createResult{value, replay, err}
		}()
	}
	first, second := <-creates, <-creates
	if first.err != nil || second.err != nil || first.replay == second.replay ||
		first.value.ID != second.value.ID || first.value.CurrentLocation == nil || second.value.CurrentLocation == nil {
		t.Fatalf("concurrent create results = %+v and %+v", first, second)
	}
	created := first.value
	var ciphertext []byte
	if err := pool.QueryRow(ctx, `SELECT encrypted_location FROM emergency.requests WHERE id=$1`, created.ID).Scan(&ciphertext); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(ciphertext, []byte("13.0827")) {
		t.Fatal("location was stored as plaintext")
	}

	responders := []Actor{
		{TenantID: emergencyTenantOne, Country: "IN", Subject: emergencyResponderOne, Roles: []string{"EMERGENCY_RESPONDER"}, MFAVerified: true},
		{TenantID: emergencyTenantOne, Country: "IN", Subject: emergencyResponderTwo, Roles: []string{"EMERGENCY_RESPONDER"}, MFAVerified: true},
	}
	type acceptResult struct {
		actor Actor
		value Request
		err   error
	}
	results := make(chan acceptResult, 2)
	var wait sync.WaitGroup
	for index, actor := range responders {
		wait.Add(1)
		go func(index int, actor Actor) {
			defer wait.Done()
			value, _, callErr := service.Accept(actor, "emergency-accept-postgres-000"+string(rune('1'+index)), created.ID)
			results <- acceptResult{actor: actor, value: value, err: callErr}
		}(index, actor)
	}
	wait.Wait()
	close(results)
	var winner Actor
	var assigned Request
	succeeded, conflicted := 0, 0
	for result := range results {
		if result.err == nil {
			succeeded++
			winner, assigned = result.actor, result.value
		} else if errors.Is(result.err, ErrConflict) {
			conflicted++
		} else {
			t.Fatalf("accept error=%v", result.err)
		}
	}
	if succeeded != 1 || conflicted != 1 || assigned.AssignedResponder != winner.Subject {
		t.Fatalf("assignment race success=%d conflict=%d value=%#v", succeeded, conflicted, assigned)
	}

	restarted, err := NewPostgresService(pool, func() time.Time { return now }, key)
	if err != nil {
		t.Fatal(err)
	}
	winnerIndex := 0
	if winner.Subject == emergencyResponderTwo {
		winnerIndex = 1
	}
	replayed, replay, err := restarted.Accept(winner, "emergency-accept-postgres-000"+string(rune('1'+winnerIndex)), created.ID)
	if err != nil || !replay || replayed.AssignedResponder != winner.Subject {
		t.Fatalf("restart replay=%#v replay=%t err=%v", replayed, replay, err)
	}
	message, replay, err := restarted.SendMessage(customer, "emergency-message-postgres-001", created.ID, MessageRequest{Body: "Please reach the south entrance"})
	if err != nil || replay || message.Status != "DELIVERED" {
		t.Fatalf("message=%#v replay=%t err=%v", message, replay, err)
	}
	var bodyCiphertext []byte
	if err := pool.QueryRow(ctx, `SELECT body_ciphertext FROM emergency.communications WHERE id=$1`, message.ID).Scan(&bodyCiphertext); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(bodyCiphertext, []byte("south entrance")) {
		t.Fatal("communication was stored as plaintext")
	}
	messages, err := restarted.Messages(winner, created.ID)
	if err != nil || len(messages) != 1 || messages[0].Body != "Please reach the south entrance" {
		t.Fatalf("messages=%#v err=%v", messages, err)
	}
	unassigned := Actor{TenantID: emergencyTenantOne, Country: "IN", Subject: emergencyResponderTwo, Roles: []string{"EMERGENCY_RESPONDER"}, MFAVerified: true}
	if winner.Subject == unassigned.Subject {
		unassigned.Subject = emergencyResponderOne
	}
	if _, err := restarted.Messages(unassigned, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unassigned responder read private messages: %v", err)
	}
	if _, _, err := restarted.SendMessage(unassigned, "emergency-unassigned-message01", created.ID, MessageRequest{Body: "Unassigned"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unassigned responder wrote private messages: %v", err)
	}

	acceptKey := "emergency-accept-postgres-000" + string(rune('1'+winnerIndex))
	withoutMFA := winner
	withoutMFA.MFAVerified = false
	if _, _, err := restarted.Accept(withoutMFA, acceptKey, created.ID); !errors.Is(err, ErrMFARequired) {
		t.Fatalf("accept replay ignored current MFA: %v", err)
	}

	const responderMessageKey = "emergency-responder-message-01"
	responderPost := MessageRequest{Body: "Synthetic acknowledgement"}
	if _, replay, err := restarted.SendMessage(winner, responderMessageKey, created.ID, responderPost); err != nil || replay {
		t.Fatalf("send as the active responder: %t, %v", replay, err)
	}
	for _, actor := range []Actor{
		withoutMFA,
		{TenantID: winner.TenantID, Country: winner.Country, Subject: winner.Subject, Roles: []string{"CUSTOMER"}, MFAVerified: true},
	} {
		if _, _, err := restarted.SendMessage(actor, responderMessageKey, created.ID, responderPost); !errors.Is(err, ErrForbidden) {
			t.Fatalf("message replay ignored lost responder authority: %v", err)
		}
		if _, err := restarted.Messages(actor, created.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("history ignored lost responder authority: %v", err)
		}
		if _, err := restarted.Get(actor, created.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("request ignored lost responder authority: %v", err)
		}
	}
	now = now.Add(121 * time.Second)
	for _, retry := range []func() (Request, bool, error){
		func() (Request, bool, error) { return restarted.Create(customer, createKey, input) },
		func() (Request, bool, error) { return restarted.Accept(winner, acceptKey, created.ID) },
	} {
		value, replay, err := retry()
		if err != nil || !replay || value.CurrentLocation != nil || value.ID != created.ID {
			t.Fatalf("expired location on replay: %+v, %t, %v", value, replay, err)
		}
	}
	captured := input.Location
	captured.CapturedAt = now.Add(time.Minute)
	if _, err := restarted.UpdateLocation(customer, created.ID, LocationRequest{Consent: true, Location: captured}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("future capture: %v", err)
	}
	captured.CapturedAt = now.Add(-121 * time.Second)
	if _, err := restarted.UpdateLocation(customer, created.ID, LocationRequest{Consent: true, Location: captured}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("stale capture: %v", err)
	}

	current, err := restarted.UpdateLocation(customer, created.ID, LocationRequest{Consent: false})
	if err != nil || current.LocationConsent || current.CurrentLocation != nil {
		t.Fatalf("revoke: %+v, %v", current, err)
	}
	if _, err := restarted.UpdateLocation(winner, created.ID, LocationRequest{Consent: true, Location: input.Location}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("responder re-enabled revoked location: %v", err)
	}
	if value, replay, err := restarted.Accept(winner, acceptKey, created.ID); err != nil || !replay || value.LocationConsent || value.CurrentLocation != nil {
		t.Fatalf("consent lost on replay: %+v, %t, %v", value, replay, err)
	}
	captured.CapturedAt = now.Add(-10 * time.Second)
	current, err = restarted.UpdateLocation(customer, created.ID, LocationRequest{Consent: true, Location: captured})
	if err != nil || current.CurrentLocation == nil || !current.CurrentLocation.CapturedAt.Equal(captured.CapturedAt) {
		t.Fatalf("owner allowed fresh location at the capture time: %+v, %v", current, err)
	}
	for index, status := range []string{"EN_ROUTE", "ON_SCENE", "RESOLVED"} {
		current, replay, err = restarted.Transition(winner, "emergency-transition-postgres-"+string(rune('1'+index))+"001", created.ID, current.Revision, TransitionRequest{Status: status, Note: "Responder lifecycle update"})
		if err != nil || replay || current.Status != status {
			t.Fatalf("transition %s value=%#v replay=%t err=%v", status, current, replay, err)
		}
	}
	if current.CurrentLocation != nil {
		t.Fatal("resolved request retained precise location")
	}
	if value, replay, err := restarted.Transition(winner, "emergency-transition-postgres-1001", created.ID, assigned.Revision, TransitionRequest{Status: "EN_ROUTE", Note: "Responder lifecycle update"}); err != nil || !replay || value.Status != "RESOLVED" || value.CurrentLocation != nil || !slices.Equal(value.AllowedActions, []string{"VIEW"}) {
		t.Fatalf("transition replay did not present the resolved request: %+v, %t, %v", value, replay, err)
	}
	if _, err := restarted.UpdateLocation(customer, created.ID, LocationRequest{Consent: true, Location: input.Location}); !errors.Is(err, ErrConflict) {
		t.Fatalf("resolved location could be re-enabled: %v", err)
	}
	var storedLocation []byte
	if err := pool.QueryRow(ctx, `SELECT encrypted_location FROM emergency.requests WHERE id=$1`, created.ID).Scan(&storedLocation); err != nil {
		t.Fatal(err)
	}
	if storedLocation != nil {
		t.Fatal("resolved location ciphertext was not erased")
	}
	admin := Actor{TenantID: emergencyTenantOne, Country: "IN", Subject: emergencyAdmin, Roles: []string{"EMERGENCY_ADMIN"}, MFAVerified: true}
	report, err := restarted.SLA(admin)
	if err != nil || report.Resolved != 1 || report.AverageAcceptSecs != 0 || report.LocationPrecision != "aggregate_only" {
		t.Fatalf("sla=%#v err=%v", report, err)
	}
	wrongTenant := Actor{TenantID: emergencyTenantTwo, Country: "IN", Subject: emergencyCustomer, Roles: []string{"CUSTOMER"}}
	if _, err := restarted.Get(wrongTenant, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant get error=%v", err)
	}
	riderHandler, err := NewRiderHandler(restarted, RiderDutyVerifierFunc(func(actor Actor) (bool, error) {
		return actor.Subject == emergencyRider, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	riderRequest := httptest.NewRequest(http.MethodPost, "/v1/rider/emergency-incidents", strings.NewReader(`{"category":"ACCIDENT","description":"Rider requires urgent assistance after an accident","priority":"CRITICAL","location_consent":true,"location":{"latitude":13.08,"longitude":80.27,"accuracy_m":9}}`))
	riderRequest.Header.Set("X-Planext4u-Tenant", emergencyTenantOne)
	riderRequest.Header.Set("X-Planext4u-Country", "IN")
	riderRequest.Header.Set("X-Planext4u-Subject", emergencyRider)
	riderRequest.Header.Set("X-Planext4u-Roles", "RIDER")
	riderRequest.Header.Set("Idempotency-Key", "rider-emergency-postgres-0001")
	riderResponse := httptest.NewRecorder()
	riderHandler.ServeHTTP(riderResponse, riderRequest)
	if riderResponse.Code != http.StatusCreated || !strings.Contains(riderResponse.Body.String(), `"status":"OPEN"`) {
		t.Fatalf("rider emergency status=%d body=%s", riderResponse.Code, riderResponse.Body.String())
	}
	var requests, timeline, communications, replays int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM emergency.requests),(SELECT count(*) FROM emergency.timeline),(SELECT count(*) FROM emergency.communications),(SELECT count(*) FROM emergency.idempotency_records)`).Scan(&requests, &timeline, &communications, &replays); err != nil {
		t.Fatal(err)
	}
	if requests != 2 || timeline != 10 || communications != 2 || replays != 8 {
		t.Fatalf("rows requests=%d timeline=%d messages=%d replays=%d", requests, timeline, communications, replays)
	}
}

func TestPostgresEmergencyRetryReferenceMigration(t *testing.T) {
	ctx, pool := emergencyFixture(t)
	now := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	const requestID = "61000000-0000-4000-8000-000000000001"
	const messageID = "71000000-0000-4000-8000-000000000001"
	const createKey = "emergency-legacy-create-0001"
	const messageKey = "emergency-legacy-message-001"
	service, err := NewPostgresService(pool, func() time.Time { return now }, []byte("emergency-encryption-key-32-byte"))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Ready(ctx); err == nil {
		t.Fatal("candidate became ready against the old response snapshot schema")
	}
	customer := Actor{TenantID: emergencyTenantOne, Country: "IN", Subject: emergencyCustomer, Roles: []string{"CUSTOMER"}}
	input := CreateRequest{Category: "MEDICAL", Description: "Synthetic request for migration validation", Priority: "HIGH", LocationConsent: true, Location: Location{Latitude: 13.08, Longitude: 80.27, AccuracyM: 5, CapturedAt: now}}
	post := MessageRequest{Body: "Synthetic private message for migration validation"}
	location, err := json.Marshal(input.Location)
	if err != nil {
		t.Fatal(err)
	}
	locationCiphertext, err := service.encrypt(location, requestID+":location")
	if err != nil {
		t.Fatal(err)
	}
	messageCiphertext, err := service.encrypt([]byte(post.Body), requestID+":message:"+messageID)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO emergency.policies VALUES ($1,'IN','emergency-v1',300,120,$2)`, emergencyTenantOne, now)
	exec(`INSERT INTO emergency.requests
		(id,tenant_id,country,requester_identity_id,revision,category,description,priority,status,location_consent,encrypted_location,location_captured_at,sla_deadline,resolved_at,created_at,updated_at)
		VALUES ($1,$2,'IN',$3,5,'MEDICAL',$4,'HIGH','RESOLVED',true,$5,$6,$6,$6,$6,$6)`,
		requestID, emergencyTenantOne, emergencyCustomer, input.Description, locationCiphertext, now)
	exec(`INSERT INTO emergency.communications VALUES ($1,$2,'IN',$3,$4,$5,'DELIVERED',$6)`,
		messageID, emergencyTenantOne, requestID, emergencyCustomer, messageCiphertext, now)
	exec(`INSERT INTO emergency.idempotency_records VALUES
		($1,'IN',$2,'create',$3,$4,jsonb_build_object('id',$5::text,'current_location',$6::jsonb),$7),
		($1,'IN',$2,$8,$9,$10,jsonb_build_object('id',$11::text,'body',$12::text),$7),
		($1,'IN',$2,'create','bad-legacy-key-001',$4,'{}',$7)`,
		emergencyTenantOne, emergencyCustomer, createKey, digest(input), requestID, string(location), now,
		"message:"+requestID, messageKey, digest(post), messageID, post.Body)

	if err := applyEmergencyFixtureMigration(ctx, pool, emergencyRetryUpgrade); err == nil {
		t.Fatal("an invalid legacy row silently lost duplicate-command protection")
	}
	var records int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM emergency.idempotency_records WHERE response_payload IS NOT NULL`).Scan(&records); err != nil || records != 3 {
		t.Fatalf("failed migration altered the original retry ledger: %d, %v", records, err)
	}
	exec(`DELETE FROM emergency.idempotency_records WHERE idempotency_key='bad-legacy-key-001'`)
	if err := applyEmergencyFixtureMigration(ctx, pool, emergencyRetryUpgrade); err != nil {
		t.Fatal(err)
	}
	if err := service.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM emergency.idempotency_records WHERE response_payload='{}'::jsonb`).Scan(&records); err != nil || records != 2 {
		t.Fatalf("legacy plaintext retry snapshots survived: %d scrubbed, %v", records, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE emergency.idempotency_records SET response_payload='{"body":"synthetic snapshot"}'::jsonb`); err == nil {
		t.Fatal("database accepted a new response snapshot")
	}
	var stillRetained bool
	if err := pool.QueryRow(ctx, `SELECT location_consent OR encrypted_location IS NOT NULL OR location_captured_at IS NOT NULL
		FROM emergency.requests WHERE id=$1`, requestID).Scan(&stillRetained); err != nil || stillRetained {
		t.Fatalf("legacy resolved location survived: %t, %v", stillRetained, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE emergency.requests SET location_consent=true WHERE id=$1`, requestID); err == nil {
		t.Fatal("database allowed resolved consent to be reopened")
	}
	if current, replay, err := service.Create(customer, createKey, input); err != nil || !replay || current.ID != requestID || current.Revision != 5 || current.Status != "RESOLVED" || current.CurrentLocation != nil {
		t.Fatalf("legacy create replay: %+v, %t, %v", current, replay, err)
	}
	if current, replay, err := service.SendMessage(customer, messageKey, requestID, post); err != nil || !replay || current.ID != messageID || current.Body != post.Body {
		t.Fatalf("legacy message replay: %+v, %t, %v", current, replay, err)
	}

	altered := input
	altered.Description += " changed"
	if _, _, err := service.Create(customer, createKey, altered); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("changed payload was allowed: %v", err)
	}
	if _, _, err := service.SendMessage(customer, "uncommitted-message-0001", requestID, post); !errors.Is(err, ErrForbidden) {
		t.Fatalf("new message on a resolved incident: %v", err)
	}
	if err := applyEmergencyFixtureMigration(ctx, pool, emergencyRetryDowngrade); err == nil {
		t.Fatal("downgrade discarded durable retry history")
	}
	exec(`UPDATE emergency.requests SET requester_identity_id=$1 WHERE id=$2`, emergencyResponderOne, requestID)
	if _, _, err := service.Create(customer, createKey, input); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a previous request owner could still replay: %v", err)
	}
	exec(`UPDATE emergency.requests SET requester_identity_id=$1 WHERE id=$2`, emergencyCustomer, requestID)
	exec(`UPDATE emergency.communications SET sender_identity_id=$1 WHERE id=$2`, emergencyResponderOne, messageID)
	if _, _, err := service.SendMessage(customer, messageKey, requestID, post); !errors.Is(err, ErrNotFound) {
		t.Fatalf("retry returned another sender's message: %v", err)
	}
	exec(`DELETE FROM emergency.communications WHERE id=$1`, messageID)
	if _, _, err := service.SendMessage(customer, messageKey, requestID, post); !errors.Is(err, ErrNotFound) {
		t.Fatalf("retry recreated an erased message: %v", err)
	}
	exec(`DELETE FROM emergency.requests WHERE id=$1`, requestID)
	if _, _, err := service.Create(customer, createKey, input); !errors.Is(err, ErrNotFound) {
		t.Fatalf("retry recreated an erased request: %v", err)
	}

	var requests, messages int
	if err := pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM emergency.requests),
		(SELECT count(*) FROM emergency.communications),
		(SELECT count(*) FROM emergency.idempotency_records
		WHERE (operation='create' AND resource_id=$1 AND request_fingerprint=$2 AND idempotency_key=$3)
		   OR (operation=$4 AND resource_id=$5 AND request_fingerprint=$6 AND idempotency_key=$7))`,
		requestID, digest(input), createKey, "message:"+requestID, messageID, digest(post), messageKey).Scan(&requests, &messages, &records); err != nil || requests != 0 || messages != 0 || records != 2 {
		t.Fatalf("retry cardinality or fingerprint changed: req=%d messages=%d retry=%d, %v", requests, messages, records, err)
	}
}
