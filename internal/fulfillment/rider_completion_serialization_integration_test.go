//go:build integration

package fulfillment

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

const riderCompletionSerializationDatabase = "RIDER_COMPLETION_SERIALIZATION_DATABASE_TEST_URL"

func TestPostgresRiderCompletionRetriesOnlyConfirmedSerializationAbort(t *testing.T) {
	dsn := os.Getenv(riderCompletionSerializationDatabase)
	if dsn == "" {
		t.Skip(riderCompletionSerializationDatabase + " is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	owner := riderCommandAuthorityDatabase(t, ctx, dsn)
	now := time.Now().UTC()
	seedPostgresFulfillment(t, ctx, owner, now)
	rider := Actor{TenantID: fulfillmentTenantOne, Country: "IN", Subject: fulfillmentRiderOne, Roles: []string{"RIDER"}}
	dispatch := Actor{TenantID: rider.TenantID, Country: rider.Country, Subject: fulfillmentDispatch, Roles: []string{"DISPATCH"}, MFAVerified: true}
	_, err := owner.Exec(ctx, `INSERT INTO fulfillment.rider_profiles
		(id,tenant_id,country,rider_identity_id,revision,status,full_name,phone_masked,vehicle_type,
		 vehicle_number,bank_reference,bank_status,zones,max_concurrent,documents,created_at,updated_at)
		VALUES ($1,$2,$3,$4,1,'APPROVED','Synthetic serialization rider','****0001','BIKE',
		 'SYNTHETIC','synthetic-completion-bank','VERIFIED',ARRAY['600001'],5,'[]',$5,$5)`,
		fulfillmentDocumentOne, rider.TenantID, rider.Country, rider.Subject, now)
	if err != nil {
		t.Fatal(err)
	}
	runtime := riderPickupRuntime(t, ctx, dsn)
	defer runtime.Close()
	mediaConfig := riderPickupDatabaseConfig(t, dsn)
	mediaConfig.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE planext4u_media_runtime")
		return err
	}
	mediaPool, err := pgxpool.NewWithConfig(ctx, mediaConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer mediaPool.Close()
	mediaRepo, err := media.NewPostgresRepository(mediaPool)
	if err != nil {
		t.Fatal(err)
	}
	setup, err := NewPostgresService(runtime, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	setup.SetDispatchAuthority(domainTestDispatchAuthority{})
	if _, _, err = setup.StartDuty(rider, "completion-serialization-duty", "600001"); err != nil {
		t.Fatal(err)
	}

	// A nontransactional sequence makes the first-attempt failure deterministic
	// while the real task, receipt, event and earning must roll back together.
	_, err = owner.Exec(ctx, `CREATE SEQUENCE fulfillment.test_completion_abort_attempts;
		CREATE FUNCTION fulfillment.test_completion_abort() RETURNS trigger
		LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,fulfillment AS $$
		BEGIN
			IF nextval('fulfillment.test_completion_abort_attempts') <= TG_ARGV[0]::bigint THEN
				RAISE EXCEPTION USING ERRCODE='40001', MESSAGE='synthetic completion serialization abort';
			END IF;
			RETURN NEW;
		END $$`)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name     string
		table    string
		timing   string
		aborts   int
		attempts int
		external bool
		status   int
	}{
		{name: "outbox statement abort", table: "delivery_sync_outbox", timing: "BEFORE INSERT", aborts: 1, attempts: 2, status: 200},
		{name: "receipt statement abort", table: "idempotency_records", timing: "BEFORE INSERT", aborts: 1, attempts: 2, status: 200},
		{name: "deferred commit abort", table: "delivery_sync_outbox", timing: "AFTER INSERT", aborts: 1, attempts: 2, status: 200},
		{name: "bounded repeated abort", table: "delivery_sync_outbox", timing: "BEFORE INSERT", aborts: 10, attempts: 3, status: 503},
		{name: "external error is not a local abort", attempts: 1, external: true, status: 500},
	} {
		t.Run(test.name, func(t *testing.T) {
			seed := postgresFulfillmentTaskSeed(uuid.NewString(), uuid.NewString())
			task, err := setup.SeedTask(dispatch, seed)
			if err != nil {
				t.Fatal(err)
			}
			task, _, err = setup.OfferTask(dispatch, uuid.NewString(), task.ID, task.Revision)
			if err != nil {
				t.Fatal(err)
			}
			task, _, err = setup.AcceptOffer(rider, uuid.NewString(), task.ID, task.Revision)
			if err != nil {
				t.Fatal(err)
			}
			task, _, err = setup.MarkPickedUp(rider, uuid.NewString(), task.ID, task.Revision)
			if err != nil {
				t.Fatal(err)
			}
			photo := uuid.NewString()
			source := strings.Repeat("a", 64)
			object := "tenants/" + rider.TenantID + "/owners/" + rider.Subject + "/media/" + photo + "/" + media.PrivateProcessingVersion + "/" + source
			if _, err := owner.Exec(ctx, `INSERT INTO media.assets
				(id,tenant_id,country,owner_id,object_key,content_type,size_bytes,checksum_sha256,status,classification,
				 created_at,updated_at,purpose,lifecycle_state,upload_expires_at,ready_at,version,resource_id,
				 processed_at,private_processing_version,processing_source_sha256)
				VALUES($1,$2,$3,$4,$5,'image/png',9,repeat('b',64),'READY','CONFIDENTIAL',$6,$7,'DELIVERY_PHOTO',
				       'READY',$8,$7,3,$9,$7,$10,$11)`, photo, rider.TenantID, rider.Country, rider.Subject, object,
				now.Add(-time.Minute), now, now.Add(time.Minute), task.ID, media.PrivateProcessingVersion, source); err != nil {
				t.Fatal(err)
			}
			if !test.external {
				trigger, timing := "TRIGGER", ""
				if test.timing == "AFTER INSERT" {
					trigger, timing = "CONSTRAINT TRIGGER", "DEFERRABLE INITIALLY DEFERRED"
				}
				statement := fmt.Sprintf(`ALTER SEQUENCE fulfillment.test_completion_abort_attempts RESTART WITH 1;
					CREATE %s test_completion_abort %s ON fulfillment.%s %s
					FOR EACH ROW EXECUTE FUNCTION fulfillment.test_completion_abort('%d')`,
					trigger, test.timing, test.table, timing, test.aborts)
				if _, err := owner.Exec(ctx, statement); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if _, err := owner.Exec(ctx, "DROP TRIGGER test_completion_abort ON fulfillment."+test.table); err != nil {
						t.Error(err)
					}
				})
			}
			service, err := NewPostgresService(runtime, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			validations := 0
			service.SetMediaValidator(domainMediaValidatorFunc(func(ctx context.Context, tenant, country, subject, assetID string, purpose media.Purpose, resources ...string) error {
				validations++
				if test.external {
					return &pgconn.PgError{Code: "40001", Message: "independent authority error"}
				}
				asset, err := mediaRepo.Get(ctx, tenant, subject, assetID)
				if err != nil {
					return err
				}
				if assetID != photo || asset.Country != country || asset.Purpose != purpose || purpose != media.PurposeDeliveryPhoto ||
					asset.State != media.StateReady || asset.ProcessedAt == nil || asset.PrivateProcessingVersion != media.PrivateProcessingVersion ||
					len(resources) != 1 || asset.ResourceID != resources[0] || resources[0] != task.ID {
					return media.ErrConflict
				}
				return nil
			}))
			handler, err := NewHandler(service)
			if err != nil {
				t.Fatal(err)
			}
			key := "completion-serialization-" + uuid.NewString()
			path := "/v1/rider/tasks/" + task.ID + "/completion"
			send := func(method, command string) *httptest.ResponseRecorder {
				payload := []byte(nil)
				if method == http.MethodPost {
					payload, err = json.Marshal(CompletionRequest{OTP: seed.DeliveryOTP, BlurredPhotoAssetID: photo})
					if err != nil {
						t.Fatal(err)
					}
				}
				req := httptest.NewRequest(method, path, bytes.NewReader(payload))
				req.Header.Set("X-Planext4u-Tenant", rider.TenantID)
				req.Header.Set("X-Planext4u-Country", rider.Country)
				req.Header.Set("X-Planext4u-Subject", rider.Subject)
				req.Header.Set("X-Planext4u-Roles", "RIDER")
				req.Header.Set("If-Match", fmt.Sprintf(`"%d"`, task.Revision))
				if method == http.MethodPost {
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Idempotency-Key", command)
				} else {
					req.Header.Set("Completion-Command-Key", command)
				}
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				return rec
			}
			response := send(http.MethodPost, key)
			if response.Code != test.status || validations != test.attempts {
				t.Fatalf("completion status and private evidence checks = %d/%d, want %d/%d", response.Code, validations, test.status, test.attempts)
			}
			if !test.external {
				var attempts int
				if err := owner.QueryRow(ctx, "SELECT last_value FROM fulfillment.test_completion_abort_attempts").Scan(&attempts); err != nil || attempts != test.attempts {
					t.Fatalf("PostgreSQL attempts = %d, want %d: %v", attempts, test.attempts, err)
				}
			}
			wantStatus, wantRecovery, wantWrites := "PICKED_UP", "OPEN", 0
			if test.status == http.StatusOK {
				wantStatus, wantRecovery, wantWrites = "DELIVERED", "CONFIRMED", 1
				replay := send(http.MethodPost, key)
				if replay.Code != http.StatusOK || replay.Header().Get("Idempotency-Replayed") != "true" || replay.Body.String() != response.Body.String() || validations != test.attempts {
					t.Fatal("exact receipt replay changed response or repeated evidence checks")
				}
			} else if test.status == http.StatusServiceUnavailable {
				var problem struct {
					Error struct {
						Code      string `json:"code"`
						Retryable bool   `json:"retryable"`
					} `json:"error"`
				}
				if err := json.Unmarshal(response.Body.Bytes(), &problem); err != nil || problem.Error.Code != "DELIVERY_SOURCE_UNAVAILABLE" || !problem.Error.Retryable {
					t.Fatal("exhausted known aborts did not return a safe retryable problem")
				}
			}
			recovery := send(http.MethodGet, key)
			var result DeliveryCompletionRecovery
			if recovery.Code != http.StatusOK || json.Unmarshal(recovery.Body.Bytes(), &result) != nil ||
				result.State != wantRecovery || result.Task == nil || result.Task.ID != task.ID {
				t.Fatalf("exact owner recovery did not return %s", wantRecovery)
			}
			var status string
			var revision int64
			var events, receipts, earnings int
			err = owner.QueryRow(ctx, `SELECT t.status,t.revision,
				(SELECT count(*) FROM fulfillment.delivery_sync_outbox e WHERE e.task_id=t.id AND e.payload->>'status'='DELIVERED'),
				(SELECT count(*) FROM fulfillment.idempotency_records i WHERE i.tenant_id=t.tenant_id AND i.country=t.country
				  AND i.subject_id=t.assigned_rider_identity_id AND i.operation='task:DELIVERED:'||t.id::text AND i.idempotency_key=$2),
				(SELECT count(*) FROM fulfillment.ledger_entries l WHERE l.tenant_id=t.tenant_id AND l.country=t.country
				  AND l.reference_id=t.id AND l.account_identity_id=t.assigned_rider_identity_id AND l.kind='RIDER_DELIVERY_EARNING')
				FROM fulfillment.delivery_tasks t WHERE t.id=$1`, task.ID, key).Scan(&status, &revision, &events, &receipts, &earnings)
			if err != nil || status != wantStatus || revision != task.Revision+int64(wantWrites) ||
				events != wantWrites || receipts != wantWrites || earnings != wantWrites {
				t.Fatalf("durable effects = %s, revision %d, events/receipts/earnings %d/%d/%d: %v", status, revision, events, receipts, earnings, err)
			}
		})
	}
}
