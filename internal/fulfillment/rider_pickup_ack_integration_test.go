//go:build integration

package fulfillment

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

const riderPickupAckDatabase = "RIDER_PICKUP_ACK_DATABASE_TEST_URL"
const riderPickupHTTPChild = "P4U_RIDER_PICKUP_HTTP_TEST_CHILD"

func TestPostgresCanonicalRiderPickupRecoversLostHTTPAcknowledgment(t *testing.T) {
	dsn := os.Getenv(riderPickupAckDatabase)
	if dsn == "" {
		t.Skip(riderPickupAckDatabase + " is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	owner := riderCommandAuthorityDatabase(t, ctx, dsn)

	now := time.Now().UTC()
	seedPostgresFulfillment(t, ctx, owner, now)
	rider := Actor{TenantID: fulfillmentTenantOne, Country: "IN", Subject: fulfillmentRiderOne, Roles: []string{"RIDER"}}
	_, err := owner.Exec(ctx, `INSERT INTO fulfillment.rider_profiles
	    (id,tenant_id,country,rider_identity_id,revision,status,full_name,phone_masked,vehicle_type,
	     vehicle_number,bank_reference,bank_status,zones,max_concurrent,documents,created_at,updated_at)
	    VALUES ($1,$2,$3,$4,1,'APPROVED','Synthetic pickup rider','****0001','BIKE',
	        'SYNTHETIC','synthetic-pickup-bank','VERIFIED',ARRAY['600001'],2,'[]',$5,$5)`,
		fulfillmentDocumentOne, rider.TenantID, rider.Country, rider.Subject, now)
	if err != nil {
		t.Fatal(err)
	}
	runtime := riderPickupRuntime(t, ctx, dsn)
	defer runtime.Close()
	setup, err := NewPostgresService(runtime, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	setup.SetDispatchAuthority(domainTestDispatchAuthority{})
	if _, _, err := setup.StartDuty(rider, "pickup-ack-start-duty", "600001"); err != nil {
		t.Fatal(err)
	}
	dispatch := Actor{TenantID: rider.TenantID, Country: rider.Country, Subject: fulfillmentDispatch, Roles: []string{"DISPATCH"}, MFAVerified: true}
	task, err := setup.SeedTask(dispatch, postgresFulfillmentTaskSeed(fulfillmentTask, fulfillmentOrder))
	if err != nil {
		t.Fatal(err)
	}
	task, _, err = setup.OfferTask(dispatch, "pickup-ack-dispatch-offer", task.ID, task.Revision)
	if err != nil {
		t.Fatal(err)
	}
	assigned, _, err := setup.AcceptOffer(rider, "pickup-ack-accept-assignment", task.ID, task.Revision)
	if err != nil {
		t.Fatal(err)
	}

	type snapshot struct {
		status                   string
		revision                 int64
		pickedAt                 *time.Time
		taskEvents, pickupEvents int
		pickupProofs             int
		event, receipt           string
	}
	readSnapshot := func() snapshot {
		t.Helper()
		var state snapshot
		err := owner.QueryRow(ctx, `SELECT t.status,t.revision,t.picked_up_at,
	    (SELECT count(*) FROM fulfillment.delivery_sync_outbox e WHERE e.task_id=t.id),
	    (SELECT count(*) FROM fulfillment.delivery_sync_outbox e
	        WHERE e.task_id=t.id AND e.payload->>'status'='PICKED_UP'),
	    (SELECT count(*) FROM fulfillment.idempotency_records i
	        WHERE i.tenant_id=t.tenant_id AND i.country=t.country AND i.operation='task:PICKED_UP:'||t.id::text),
	    COALESCE((SELECT e.payload::text FROM fulfillment.delivery_sync_outbox e
	        WHERE e.task_id=t.id AND e.task_revision=$4),''),
	    COALESCE((SELECT i.response_payload::text FROM fulfillment.idempotency_records i
	        WHERE i.tenant_id=t.tenant_id AND i.country=t.country AND i.subject_id=t.assigned_rider_identity_id
	          AND i.operation='task:PICKED_UP:'||t.id::text),'')
	    FROM fulfillment.delivery_tasks t WHERE t.id=$1 AND t.tenant_id=$2 AND t.country=$3`,
			assigned.ID, rider.TenantID, rider.Country, assigned.Revision+1).
			Scan(&state.status, &state.revision, &state.pickedAt, &state.taskEvents, &state.pickupEvents, &state.pickupProofs, &state.event, &state.receipt)
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	before := readSnapshot()
	if before.status != "ASSIGNED" || before.revision != assigned.Revision || before.taskEvents != 1 ||
		before.pickupEvents != 0 || before.pickupProofs != 0 {
		t.Fatal("pickup fixture was not an unmodified assignment")
	}

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second}
	defer client.CloseIdleConnections()
	const key = "pickup-ack-original-key"
	post := func(address string, actor Actor, revision int64, commandKey string) (*http.Response, error) {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+address+"/v1/rider/tasks/"+assigned.ID+"/pickup", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("X-Planext4u-Tenant", actor.TenantID)
		request.Header.Set("X-Planext4u-Country", actor.Country)
		request.Header.Set("X-Planext4u-Subject", actor.Subject)
		request.Header.Set("X-Planext4u-Roles", strings.Join(actor.Roles, ","))
		request.Header.Set("X-Correlation-ID", "corr-rider-pickup-ack")
		request.Header.Set("Idempotency-Key", commandKey)
		request.Header.Set("If-Match", fmt.Sprintf(`"%d"`, revision))
		return client.Do(request)
	}
	first, stopFirst := startRiderPickupHTTPProcess(t, ctx, "lose-ack")
	response, err := post(first, rider, assigned.Revision, key)
	if response != nil {
		defer response.Body.Close()
	}
	if !errors.Is(err, io.EOF) || response != nil {
		t.Fatalf("client should lose the first response after commit: %v", err)
	}
	stopFirst()
	committed := readSnapshot()
	if committed.status != "PICKED_UP" || committed.revision != assigned.Revision+1 ||
		committed.pickedAt == nil || committed.taskEvents != before.taskEvents+1 || committed.pickupEvents != 1 || committed.pickupProofs != 1 {
		t.Fatal("lost acknowledgement did not leave exactly one committed pickup")
	}
	var event DeliveryEvent
	if err := json.Unmarshal([]byte(committed.event), &event); err != nil ||
		event.ID == "" || event.Status != "PICKED_UP" || event.TaskID != assigned.ID || event.Revision != committed.revision ||
		event.TenantID != rider.TenantID || event.Country != rider.Country || event.RiderID != rider.Subject ||
		!event.OccurredAt.Truncate(time.Microsecond).Equal(*committed.pickedAt) {
		t.Fatalf("committed outbox event did not bind the exact pickup: %v", err)
	}

	restarted, _ := startRiderPickupHTTPProcess(t, ctx, "normal")
	response, err = post(restarted, rider, assigned.Revision, key)
	if err != nil {
		t.Fatal(err)
	}
	var got, receipt DeliveryTask
	decodeErr := json.NewDecoder(response.Body).Decode(&got)
	response.Body.Close()
	receiptErr := json.Unmarshal([]byte(committed.receipt), &receipt)
	if response.StatusCode != http.StatusOK || response.Header.Get("Idempotency-Replayed") != "true" ||
		response.Header.Get("ETag") != fmt.Sprintf(`"%d"`, committed.revision) || decodeErr != nil || receiptErr != nil ||
		!reflect.DeepEqual(got, receipt) || got.ID != assigned.ID || got.Status != "PICKED_UP" || got.Revision != committed.revision {
		t.Fatalf("restart did not replay the original receipt: HTTP %d %v %v", response.StatusCode, decodeErr, receiptErr)
	}

	foreignRider, foreignCountry, foreignTenant := rider, rider, rider
	foreignRider.Subject = fulfillmentRiderTwo
	foreignCountry.Country = "NG"
	foreignTenant.TenantID = fulfillmentTenantTwo
	for _, denied := range []struct {
		actor    Actor
		revision int64
		key      string
		status   int
		code     string
	}{
		{rider, assigned.Revision + 1, key, http.StatusConflict, "FULFILLMENT_IDEMPOTENCY_CONFLICT"},
		{rider, assigned.Revision, "pickup-ack-different-key", http.StatusConflict, "FULFILLMENT_TRANSITION_INVALID"},
		{foreignRider, assigned.Revision, key, http.StatusForbidden, "FULFILLMENT_FORBIDDEN"},
		{foreignCountry, assigned.Revision, key, http.StatusNotFound, "FULFILLMENT_NOT_FOUND"},
		{foreignTenant, assigned.Revision, key, http.StatusNotFound, "FULFILLMENT_NOT_FOUND"},
	} {
		response, err := post(restarted, denied.actor, denied.revision, denied.key)
		if err != nil {
			t.Fatal(err)
		}
		var problem struct {
			Error struct{ Code string }
		}
		err = json.NewDecoder(response.Body).Decode(&problem)
		response.Body.Close()
		if err != nil || response.StatusCode != denied.status || problem.Error.Code != denied.code ||
			response.Header.Get("Idempotency-Replayed") != "" {
			t.Fatalf("changed or foreign pickup: HTTP %d code %q want %s, %v", response.StatusCode, problem.Error.Code, denied.code, err)
		}
	}
	if after := readSnapshot(); !reflect.DeepEqual(committed, after) {
		t.Fatal("recovery or a rejected command altered the committed pickup, receipt, or event")
	}
	assertRiderPickupExactTaskRead(t, ctx, owner, setup, client, restarted, rider, dispatch, assigned.ID, now)
	t.Log("lost the first HTTP response, restarted the server, and replayed one committed pickup and outbox event")
}

func assertRiderPickupExactTaskRead(t *testing.T, ctx context.Context, owner *pgxpool.Pool, service *PostgresService,
	client *http.Client, address string, rider, dispatch Actor, pickedUpID string, now time.Time) {
	t.Helper()
	const (
		routedID    = "80000000-0000-4000-8000-000000000028"
		routedOrder = "90000000-0000-4000-8000-000000000028"
		facilityID  = "f3000000-0000-4000-8000-000000000028"
		reservation = "f4000000-0000-4000-8000-000000000028"
	)
	task, err := service.SeedTask(dispatch, postgresFulfillmentTaskSeed(routedID, routedOrder))
	if err != nil {
		t.Fatal(err)
	}
	task, _, err = service.OfferTask(dispatch, "pickup-read-routed-offer", task.ID, task.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = service.AcceptOffer(rider, "pickup-read-routed-accept", task.ID, task.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err = owner.Exec(ctx, `INSERT INTO fulfillment.qcommerce_inventory_claims
		(reservation_id,tenant_id,country,order_id) VALUES($1,$2,$3,$4)`, reservation, rider.TenantID, rider.Country, routedOrder); err != nil {
		t.Fatal(err)
	}
	if _, err = owner.Exec(ctx, `INSERT INTO fulfillment.qcommerce_task_routes
		(task_id,tenant_id,country,facility_id,source_fingerprint,routing_snapshot,reservation_id,order_id,dedicated_rider_ids,created_at)
		VALUES($1,$2,$3,$4,repeat('a',64),'{}'::jsonb,$5,$6,ARRAY[$7::uuid],$8)`,
		routedID, rider.TenantID, rider.Country, facilityID, reservation, routedOrder, rider.Subject, now); err != nil {
		t.Fatal(err)
	}

	get := func(actor Actor, query string, wantStatus int) []DeliveryTask {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+"/v1/rider/tasks"+query, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("X-Planext4u-Tenant", actor.TenantID)
		request.Header.Set("X-Planext4u-Country", actor.Country)
		request.Header.Set("X-Planext4u-Subject", actor.Subject)
		request.Header.Set("X-Planext4u-Roles", strings.Join(actor.Roles, ","))
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode != wantStatus {
			t.Fatalf("exact task read returned HTTP %d, want %d", response.StatusCode, wantStatus)
		}
		if wantStatus != http.StatusOK {
			return nil
		}
		var result struct{ Items []DeliveryTask }
		if err := json.NewDecoder(response.Body).Decode(&result); err != nil || result.Items == nil {
			t.Fatalf("exact task read did not return items: %v", err)
		}
		return result.Items
	}
	if items := get(rider, "", http.StatusOK); len(items) != 2 {
		t.Fatalf("unfiltered rider list returned %d items", len(items))
	}
	if items := get(rider, "?task_id="+pickedUpID, http.StatusOK); len(items) != 1 || items[0].ID != pickedUpID || items[0].Status != "PICKED_UP" {
		t.Fatal("exact read did not return the already committed pickup")
	}
	if items := get(rider, "?task_id="+routedID, http.StatusOK); len(items) != 1 || items[0].ID != routedID || items[0].FacilityID != facilityID || items[0].Status != "ASSIGNED" {
		t.Fatal("exact QCOMMERCE read did not preserve the assigned task and facility")
	}
	foreignRider, foreignCountry, foreignTenant := rider, rider, rider
	foreignRider.Subject, foreignCountry.Country, foreignTenant.TenantID = fulfillmentRiderTwo, "NG", fulfillmentTenantTwo
	for _, actor := range []Actor{foreignRider, foreignCountry, foreignTenant} {
		if items := get(actor, "?task_id="+routedID, http.StatusOK); len(items) != 0 {
			t.Fatal("exact QCOMMERCE read escaped assignment scope")
		}
	}
	get(dispatch, "?task_id="+routedID, http.StatusForbidden)
	get(rider, "?task_id="+routedID+"&task_id="+pickedUpID, http.StatusUnprocessableEntity)
	t.Log("exact HTTP task filter preserved rider scope and QCOMMERCE facility")
}

func riderPickupDatabaseConfig(t *testing.T, dsn string) *pgxpool.Config {
	t.Helper()
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid pickup fixture database URL")
	}
	host := config.ConnConfig.Host
	if (host != "127.0.0.1" && host != "localhost") || !strings.HasPrefix(config.ConnConfig.Database, "p4u_authority_") {
		t.Fatal("pickup recovery requires a disposable local authority database")
	}
	return config
}

func riderCommandAuthorityDatabase(t *testing.T, ctx context.Context, dsn string) *pgxpool.Pool {
	t.Helper()
	owner, err := pgxpool.NewWithConfig(ctx, riderPickupDatabaseConfig(t, dsn))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(owner.Close)
	root := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if root == "" {
		root = "../../migrations"
	}
	manifest, err := migrations.Discover(root)
	if err != nil {
		t.Fatal(err)
	}
	connection, err := owner.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Release()
	runner, err := migrations.NewRunner(connection.Conn())
	if err == nil {
		err = runner.Up(ctx, manifest, "all")
	}
	if err != nil {
		t.Fatal(err)
	}
	return owner
}

func riderPickupRuntime(t *testing.T, ctx context.Context, dsn string) *pgxpool.Pool {
	t.Helper()
	config := riderPickupDatabaseConfig(t, dsn)
	switch mode := os.Getenv(riderPickupHTTPChild); mode {
	case completionWriterMode, completionReaderMode:
		config.ConnConfig.RuntimeParams["application_name"] = mode
	}
	config.AfterConnect = func(ctx context.Context, connection *pgx.Conn) error {
		_, err := connection.Exec(ctx, "SET ROLE planext4u_fulfillment_runtime")
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	return pool
}

func startRiderPickupHTTPProcess(t *testing.T, ctx context.Context, mode string) (string, func()) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(ctx, executable, "-test.run=^TestServeCanonicalRiderPickupHTTPFixture$")
	command.Env = append(os.Environ(), riderPickupHTTPChild+"="+mode)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			_ = command.Process.Kill()
			_ = command.Wait()
		}
	}
	t.Cleanup(stop)
	line, err := bufio.NewReader(stdout).ReadString('\n')
	address := strings.TrimSpace(line)
	if err != nil || !strings.HasPrefix(address, "127.0.0.1:") {
		stop()
		t.Fatalf("pickup HTTP fixture did not start: %v %s", err, stderr.String())
	}
	return address, stop
}

func TestServeCanonicalRiderPickupHTTPFixture(t *testing.T) {
	mode := os.Getenv(riderPickupHTTPChild)
	if mode == "" {
		t.Skip("pickup fixture only runs as a child process")
	}
	ctx := t.Context()
	pool := riderPickupRuntime(t, ctx, os.Getenv(riderPickupAckDatabase))
	defer pool.Close()
	service, err := NewPostgresService(pool, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if mode == completionWriterMode {
		service.SetMediaValidator(riderCompletionMediaValidator(t, ctx, os.Getenv(riderPickupAckDatabase)))
	}
	if err := service.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(service)
	if err != nil {
		t.Fatal(err)
	}
	if mode == "lose-ack" || mode == completionWriterMode {
		canonical := handler
		handler = http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			result := httptest.NewRecorder()
			canonical.ServeHTTP(result, request)
			if result.Code == http.StatusOK && (mode == "lose-ack" || request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/completion")) {
				// Commit completed inside the real handler. Abort before writing
				// any response headers or body to the client's socket.
				panic(http.ErrAbortHandler)
			}
			if mode == completionWriterMode {
				for name, values := range result.Header() {
					writer.Header()[name] = values
				}
				writer.WriteHeader(result.Code)
				_, _ = result.Body.WriteTo(writer)
				return
			}
			writer.WriteHeader(result.Code)
		})
	} else if mode != "normal" && mode != completionReaderMode {
		t.Fatal("unknown pickup fixture mode")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	fmt.Fprintln(os.Stdout, listener.Addr().String())
	server := http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		t.Fatal(err)
	}
}
