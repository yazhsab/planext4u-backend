//go:build integration

package fulfillment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

const (
	riderCompletionDatabase = "RIDER_COMPLETION_RECOVERY_DATABASE_TEST_URL"
	completionWriterMode    = "p4u-completion-fixture-writer"
	completionReaderMode    = "p4u-completion-fixture-reader"
)

func TestPostgresCanonicalRiderCompletionRecoversLostHTTPAcknowledgment(t *testing.T) {
	dsn := os.Getenv(riderCompletionDatabase)
	if dsn == "" {
		t.Skip(riderCompletionDatabase + " is not set")
	}
	// The existing test subprocess uses this disposable database URL.
	t.Setenv(riderPickupAckDatabase, dsn)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	owner := riderCommandAuthorityDatabase(t, ctx, dsn)
	now := time.Now().UTC().Truncate(time.Microsecond)
	seedPostgresFulfillment(t, ctx, owner, now)
	rider := Actor{TenantID: fulfillmentTenantOne, Country: "IN", Subject: fulfillmentRiderOne, Roles: []string{"RIDER"}}
	if _, err := owner.Exec(ctx, `INSERT INTO fulfillment.rider_profiles
		(id,tenant_id,country,rider_identity_id,revision,status,full_name,phone_masked,vehicle_type,
		 vehicle_number,bank_reference,bank_status,zones,max_concurrent,documents,created_at,updated_at)
		VALUES ($1,$2,$3,$4,1,'APPROVED','Synthetic completion rider','****0001','BIKE',
		 'SYNTHETIC','synthetic-completion-bank','VERIFIED',ARRAY['600001'],2,'[]',$5,$5)`,
		fulfillmentDocumentOne, rider.TenantID, rider.Country, rider.Subject, now); err != nil {
		t.Fatal(err)
	}
	runtime := riderPickupRuntime(t, ctx, dsn)
	defer runtime.Close()
	setup, err := NewPostgresService(runtime, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	setup.SetDispatchAuthority(domainTestDispatchAuthority{})
	if _, _, err := setup.StartDuty(rider, "completion-recovery-duty", "600001"); err != nil {
		t.Fatal(err)
	}
	dispatch := Actor{TenantID: rider.TenantID, Country: rider.Country, Subject: fulfillmentDispatch, Roles: []string{"DISPATCH"}, MFAVerified: true}
	seed := postgresFulfillmentTaskSeed(fulfillmentTask, fulfillmentOrder)
	task, err := setup.SeedTask(dispatch, seed)
	if err != nil {
		t.Fatal(err)
	}
	task, _, err = setup.OfferTask(dispatch, "completion-recovery-offer", task.ID, task.Revision)
	if err != nil {
		t.Fatal(err)
	}
	task, _, err = setup.AcceptOffer(rider, "completion-recovery-accept", task.ID, task.Revision)
	if err != nil {
		t.Fatal(err)
	}
	pickedUp, _, err := setup.MarkPickedUp(rider, "completion-recovery-pickup", task.ID, task.Revision)
	if err != nil {
		t.Fatal(err)
	}
	// Give the writer a real scoped processed media reference. Only the
	// independently tested media transport is bypassed by the test adapter.
	if _, err := owner.Exec(ctx, `INSERT INTO media.assets
		(id,tenant_id,country,owner_id,object_key,content_type,size_bytes,checksum_sha256,status,classification,
		 created_at,updated_at,purpose,lifecycle_state,upload_expires_at,ready_at,version,resource_id,
		 processed_at,private_processing_version,processing_source_sha256)
		VALUES($1,$2,$3,$4,$5,'image/jpeg',12,repeat('a',64),'READY','CONFIDENTIAL',
		 $6,$7,'DELIVERY_PHOTO','READY',$8,$7,3,$9,$7,$10,repeat('b',64))`,
		fulfillmentPhoto, rider.TenantID, rider.Country, rider.Subject,
		"tenants/"+rider.TenantID+"/owners/"+rider.Subject+"/media/"+fulfillmentPhoto+"/"+media.PrivateProcessingVersion+"/"+strings.Repeat("b", 64),
		now.Add(-time.Minute), now, now.Add(5*time.Minute), pickedUp.ID, media.PrivateProcessingVersion); err != nil {
		t.Fatal(err)
	}

	const key = "completion-recovery-original-key"
	readSnapshot := func() completionSnapshot {
		t.Helper()
		var state completionSnapshot
		err := owner.QueryRow(ctx, `SELECT t.status,t.revision,to_jsonb(t)::text,
			(SELECT count(*) FROM fulfillment.delivery_sync_outbox e WHERE e.task_id=t.id),
			(SELECT count(*) FROM fulfillment.delivery_sync_outbox e WHERE e.task_id=t.id AND e.payload->>'status'='DELIVERED'),
			(SELECT count(*) FROM fulfillment.idempotency_records i WHERE i.tenant_id=t.tenant_id AND i.country=t.country AND i.operation='task:DELIVERED:'||t.id::text),
			(SELECT count(*) FROM fulfillment.ledger_entries l WHERE l.tenant_id=t.tenant_id AND l.country=t.country AND l.reference_id=t.id AND l.kind='RIDER_DELIVERY_EARNING'),
			COALESCE((SELECT e.payload::text FROM fulfillment.delivery_sync_outbox e WHERE e.task_id=t.id AND e.task_revision=$2),''),
			COALESCE((SELECT i.response_payload::text FROM fulfillment.idempotency_records i WHERE i.tenant_id=t.tenant_id AND i.country=t.country
			  AND i.subject_id=t.assigned_rider_identity_id AND i.operation='task:DELIVERED:'||t.id::text AND i.idempotency_key=$3),''),
			COALESCE((SELECT to_jsonb(l)::text FROM fulfillment.ledger_entries l WHERE l.tenant_id=t.tenant_id AND l.country=t.country
			  AND l.account_identity_id=t.assigned_rider_identity_id AND l.reference_id=t.id AND l.kind='RIDER_DELIVERY_EARNING'),''),
			(SELECT to_jsonb(a)::text FROM media.assets a WHERE a.id=$4),
			COALESCE((SELECT to_jsonb(o)::text FROM fulfillment.qcommerce_task_otps o WHERE o.task_id=t.id),'')
			FROM fulfillment.delivery_tasks t WHERE t.id=$1`, pickedUp.ID, pickedUp.Revision+1, key, fulfillmentPhoto).
			Scan(&state.status, &state.revision, &state.task, &state.events, &state.completions, &state.receipts, &state.earnings,
				&state.event, &state.receipt, &state.earning, &state.photo, &state.otp)
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	before := readSnapshot()
	if before.status != "PICKED_UP" || before.revision != pickedUp.Revision || before.events != 2 ||
		before.completions != 0 || before.receipts != 0 || before.earnings != 0 {
		t.Fatal("completion fixture was not an untouched pickup")
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 20 * time.Second}
	defer client.CloseIdleConnections()
	call := func(address, method string, actor Actor, taskID string, revision int64, commandKey string) completionHTTPResult {
		var body io.Reader
		if method == http.MethodPost {
			payload, _ := json.Marshal(CompletionRequest{OTP: seed.DeliveryOTP, BlurredPhotoAssetID: fulfillmentPhoto})
			body = bytes.NewReader(payload)
		}
		request, err := http.NewRequestWithContext(ctx, method, "http://"+address+"/v1/rider/tasks/"+taskID+"/completion", body)
		if err != nil {
			return completionHTTPResult{err: err}
		}
		request.Header.Set("X-Planext4u-Tenant", actor.TenantID)
		request.Header.Set("X-Planext4u-Country", actor.Country)
		request.Header.Set("X-Planext4u-Subject", actor.Subject)
		request.Header.Set("X-Planext4u-Roles", strings.Join(actor.Roles, ","))
		request.Header.Set("If-Match", fmt.Sprintf(`"%d"`, revision))
		if method == http.MethodPost {
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Idempotency-Key", commandKey)
		} else {
			request.Header.Set("Completion-Command-Key", commandKey)
		}
		response, err := client.Do(request)
		if err != nil {
			return completionHTTPResult{err: err}
		}
		defer response.Body.Close()
		raw, err := io.ReadAll(response.Body)
		return completionHTTPResult{status: response.StatusCode, cache: response.Header.Get("Cache-Control"), body: raw, err: err}
	}
	reader, stopReader := startRiderPickupHTTPProcess(t, ctx, completionReaderMode)
	get := func(actor Actor, taskID string, revision int64, commandKey string) completionHTTPResult {
		return call(reader, http.MethodGet, actor, taskID, revision, commandKey)
	}
	open := checkCompletionRecovery(t, get(rider, pickedUp.ID, pickedUp.Revision, key), "OPEN")
	if open.Task == nil || open.Task.ID != pickedUp.ID || open.Task.Status != "PICKED_UP" || open.Task.Revision != pickedUp.Revision {
		t.Fatal("open completion did not return the exact active pickup")
	}
	if readSnapshot() != before {
		t.Fatal("open recovery changed task or financial state")
	}

	// Block only the test delivery event after the canonical transaction has
	// verified OTP and photo and acquired its exact completion command lock.
	if _, err := owner.Exec(ctx, `CREATE FUNCTION fulfillment.pause_test_completion_event() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.payload->>'status'='DELIVERED' THEN
			PERFORM pg_advisory_xact_lock(hashtextextended('p4u-rider-completion-test-pause',0));
		END IF; RETURN NEW; END $$;
		CREATE TRIGGER pause_test_completion_event BEFORE INSERT ON fulfillment.delivery_sync_outbox
		FOR EACH ROW EXECUTE FUNCTION fulfillment.pause_test_completion_event()`); err != nil {
		t.Fatal(err)
	}
	pause, err := owner.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer pause.Rollback(ctx)
	var pausePID int32
	if err := pause.QueryRow(ctx, `SELECT pg_backend_pid() FROM pg_advisory_xact_lock(hashtextextended('p4u-rider-completion-test-pause',0))`).Scan(&pausePID); err != nil {
		t.Fatal(err)
	}
	writer, stopWriter := startRiderPickupHTTPProcess(t, ctx, completionWriterMode)
	posted, inFlight := make(chan completionHTTPResult, 1), make(chan completionHTTPResult, 1)
	go func() { posted <- call(writer, http.MethodPost, rider, pickedUp.ID, pickedUp.Revision, key) }()
	var writerPID int32
	waitForCompletionLock(t, ctx, owner, completionWriterMode, pausePID, &writerPID)
	if readSnapshot() != before {
		t.Fatal("uncommitted delivery became visible while the outbox was blocked")
	}
	go func() { inFlight <- get(rider, pickedUp.ID, pickedUp.Revision, key) }()
	var readerPID int32
	waitForCompletionLock(t, ctx, owner, completionReaderMode, writerPID, &readerPID)
	if readerPID == writerPID {
		t.Fatal("recovery did not wait on a separate PostgreSQL session")
	}
	select {
	case <-inFlight:
		t.Fatal("recovery answered before the exact in-flight completion committed")
	default:
	}
	if err := pause.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	lost := <-posted
	if !errors.Is(lost.err, io.EOF) || lost.status != 0 {
		t.Fatalf("the first successful completion response did not disappear after commit: HTTP %d, %v", lost.status, lost.err)
	}
	waited := checkCompletionRecovery(t, <-inFlight, "CONFIRMED")
	stopWriter()
	stopReader()
	committed := readSnapshot()
	if committed.status != "DELIVERED" || committed.revision != pickedUp.Revision+1 || committed.events != before.events+1 ||
		committed.completions != 1 || committed.receipts != 1 || committed.earnings != 1 || committed.earning == "" ||
		committed.photo != before.photo || committed.otp != before.otp {
		t.Fatal("completion failed to commit one exact task revision, receipt, earning and outbox event")
	}
	var event DeliveryEvent
	if err := json.Unmarshal([]byte(committed.event), &event); err != nil || event.TaskID != pickedUp.ID || event.Status != "DELIVERED" ||
		event.Revision != committed.revision || event.RiderID != rider.Subject || event.TenantID != rider.TenantID || event.Country != rider.Country ||
		event.PhotoAssetID != fulfillmentPhoto || strings.Contains(committed.event, `"`+seed.DeliveryOTP+`"`) {
		t.Fatalf("completion outbox is not bound to the exact scoped evidence: %v", err)
	}
	var receipt DeliveryTask
	if err := json.Unmarshal([]byte(committed.receipt), &receipt); err != nil || receipt.ID != pickedUp.ID ||
		receipt.Revision != committed.revision || receipt.Status != "DELIVERED" || receipt.PODBlurredAssetID != fulfillmentPhoto || receipt.DeliveredAt == nil {
		t.Fatalf("stored completion receipt did not bind the original submission: %v", err)
	}
	if waited.Task == nil || waited.Task.ID != receipt.ID || waited.Task.Revision != receipt.Revision ||
		waited.Task.AssignedRiderID != receipt.AssignedRiderID || waited.Task.PODBlurredAssetID != receipt.PODBlurredAssetID ||
		waited.Task.DeliveredAt == nil || !waited.Task.DeliveredAt.Equal(receipt.DeliveredAt.Truncate(time.Microsecond)) {
		t.Fatal("recovery after lock wait did not observe the committed completion")
	}

	// The restarted service has no media validator and the caller sends no
	// OTP or POD body to the recovery handler.
	reader, _ = startRiderPickupHTTPProcess(t, ctx, completionReaderMode)
	afterRestart := checkCompletionRecovery(t, get(rider, pickedUp.ID, pickedUp.Revision, key), "CONFIRMED")
	waitedBody, _ := json.Marshal(waited)
	restartBody, _ := json.Marshal(afterRestart)
	if !bytes.Equal(waitedBody, restartBody) {
		t.Fatal("restart changed the recovery response")
	}
	foreignRider, foreignCountry, foreignTenant := rider, rider, rider
	foreignRider.Subject, foreignCountry.Country, foreignTenant.TenantID = fulfillmentRiderTwo, "NG", fulfillmentTenantTwo
	for _, foreign := range []Actor{foreignRider, foreignCountry, foreignTenant} {
		if value := checkCompletionRecovery(t, get(foreign, pickedUp.ID, pickedUp.Revision, key), "CHANGED"); value.Task != nil {
			t.Fatal("completion recovery exposed a foreign task")
		}
	}
	if changed := checkCompletionRecovery(t, get(rider, pickedUp.ID, pickedUp.Revision, "completion-recovery-unknown-key"), "CHANGED"); changed.Task != nil {
		t.Fatal("completion recovery confirmed a different command key")
	}
	for _, denied := range []struct {
		actor    Actor
		taskID   string
		revision int64
		key      string
		status   int
		code     string
	}{
		{rider, pickedUp.ID, pickedUp.Revision + 1, key, http.StatusConflict, "FULFILLMENT_IDEMPOTENCY_CONFLICT"},
		{rider, pickedUp.ID, pickedUp.Revision, "", http.StatusUnprocessableEntity, "FULFILLMENT_REQUEST_INVALID"},
		{rider, "invalid-id", pickedUp.Revision, key, http.StatusUnprocessableEntity, "FULFILLMENT_REQUEST_INVALID"},
		{dispatch, pickedUp.ID, pickedUp.Revision, key, http.StatusForbidden, "FULFILLMENT_FORBIDDEN"},
	} {
		got := get(denied.actor, denied.taskID, denied.revision, denied.key)
		var problem struct{ Error struct{ Code string } }
		if got.err != nil || got.status != denied.status || got.cache != "no-store" ||
			json.Unmarshal(got.body, &problem) != nil || problem.Error.Code != denied.code || bytes.Contains(got.body, []byte(fulfillmentPhoto)) {
			t.Fatalf("invalid recovery returned HTTP %d, code %q, err %v", got.status, problem.Error.Code, got.err)
		}
	}
	if readSnapshot() != committed {
		t.Fatal("read-only recovery changed task, evidence, receipt, earning or outbox state")
	}
	t.Log("real completion held the exact advisory lock, committed before losing HTTP, and read-only GET recovered one delivery after restart")
}

type completionSnapshot struct {
	status, task, event, receipt, earning, photo, otp string
	revision                                          int64
	events, completions, receipts, earnings           int
}

type completionHTTPResult struct {
	status int
	cache  string
	body   []byte
	err    error
}

func checkCompletionRecovery(t *testing.T, result completionHTTPResult, state string) DeliveryCompletionRecovery {
	t.Helper()
	var value DeliveryCompletionRecovery
	if result.err != nil || result.status != http.StatusOK || result.cache != "no-store" ||
		json.Unmarshal(result.body, &value) != nil || value.State != state {
		t.Fatalf("completion recovery wanted %s, got %s (HTTP %d, err %v)", state, value.State, result.status, result.err)
	}
	return value
}

func waitForCompletionLock(t *testing.T, ctx context.Context, owner *pgxpool.Pool, application string, blocker int32, pid *int32) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		err := owner.QueryRow(ctx, `SELECT pid FROM pg_stat_activity WHERE datname=current_database() AND application_name=$1
			AND wait_event_type='Lock' AND wait_event='advisory' AND $2::int=ANY(pg_blocking_pids(pid))`, application, blocker).Scan(pid)
		if err == nil {
			return
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("observe completion lock: %v", err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s never waited on its expected PostgreSQL advisory lock", application)
		case <-ticker.C:
		}
	}
}

func riderCompletionMediaValidator(t *testing.T, ctx context.Context, dsn string) media.ReferenceValidator {
	t.Helper()
	config := riderPickupDatabaseConfig(t, dsn)
	config.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, `SET ROLE planext4u_media_runtime`)
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	repository, err := media.NewPostgresRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	return domainMediaValidatorFunc(func(ctx context.Context, tenant, country, owner, id string, purpose media.Purpose, resource ...string) error {
		asset, err := repository.Get(ctx, tenant, owner, id)
		if err != nil {
			return err
		}
		if asset.ID != fulfillmentPhoto || asset.State != media.StateReady || asset.Country != country || asset.Purpose != purpose ||
			purpose != media.PurposeDeliveryPhoto || asset.ReadyAt == nil || asset.ProcessedAt == nil ||
			asset.PrivateProcessingVersion != media.PrivateProcessingVersion || len(resource) != 1 || asset.ResourceID != resource[0] {
			return media.ErrConflict
		}
		return nil
	})
}
