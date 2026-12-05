//go:build integration

package fulfillment_test

import (
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

func TestPostgresPrivateIdentityDocumentReferenceOwnersFenceWritesAndReplay(t *testing.T) {
	const dsnVar = "PRIVATE_MEDIA_IDENTITY_REFERENCES_DATABASE_TEST_URL"
	if dsn := os.Getenv(dsnVar); dsn != "" {
		target, err := url.Parse(dsn)
		if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") ||
			!strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("identity document references require a disposable local authority database")
		}
	}
	ctx, root := integrationfixture.Database(t, dsnVar)
	supply := integrationfixture.RuntimePool(t, ctx, root, "planext4u_supply_runtime")
	fulfillment := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_runtime")
	mediaOwner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_media_owner")
	mediaRuntime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_media_runtime")
	tenant, subject, vendor, rider := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec := func(pool *pgxpool.Pool, query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(supply, `INSERT INTO supply.vendor_applications(id,tenant_id,country,vendor_identity_id,revision,status,
		business_name,business_type,contact_name,created_at,updated_at)
		VALUES($1,$2,'IN',$3,1,'REGISTERED','Synthetic Vendor','SOLE_PROPRIETOR','Synthetic Vendor',now(),now())`, vendor, tenant, subject)
	exec(fulfillment, `INSERT INTO fulfillment.rider_profiles(id,tenant_id,country,rider_identity_id,revision,status,full_name,
		phone_masked,vehicle_type,vehicle_number,bank_reference,bank_status,zones,max_concurrent,documents,created_at,updated_at)
		VALUES($1,$2,'IN',$3,1,'REGISTERED','Synthetic Rider','****1234','BIKE','SYN1234','synthetic-bankref','VERIFIED','{}',2,'[]',now(),now())`, rider, tenant, subject)
	createAsset := func() string {
		t.Helper()
		id := uuid.NewString()
		exec(root, `INSERT INTO media.assets(id,tenant_id,country,owner_id,object_key,content_type,size_bytes,checksum_sha256,
			status,classification,created_at,updated_at,purpose,lifecycle_state,upload_expires_at,ready_at,version)
			VALUES($1,$2,'IN',$3,$4,'image/png',9,repeat('a',64),'READY','RESTRICTED',now()-interval '2 hours',
			now()-interval '1 hour','IDENTITY_DOCUMENT','READY',now()-interval '1 hour',now()-interval '90 minutes',3)`,
			id, tenant, subject, "tenants/"+tenant+"/owners/"+subject+"/media/"+id)
		return id
	}
	documents := func(ref string) []map[string]string {
		return []map[string]string{{"kind": "IDENTITY", "asset_id": ref, "ocr_status": "VERIFIED"}}
	}
	toJSON := func(value any) []byte {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	const vendorInsert = `INSERT INTO supply.vendor_documents(id,application_id,kind,private_asset_id,ocr_status,created_at)
		VALUES($1,$2,'IDENTITY',$3,'VERIFIED',now())`
	const riderUpdate = `UPDATE fulfillment.rider_profiles SET documents=$2::jsonb WHERE id=$1`
	replayInsert := func(schema string) string {
		return `INSERT INTO ` + schema + `.idempotency_records(tenant_id,country,subject_id,operation,idempotency_key,request_fingerprint,response_payload,created_at)
			VALUES($1,'NG',$2,'historical-onboarding',$3,repeat('0',64),$4::jsonb,now())`
	}
	assertState := func(err error, want string) {
		t.Helper()
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != want {
			t.Fatalf("expected PostgreSQL state %s, got %v", want, err)
		}
	}
	for _, fixture := range []struct {
		schema string
		pool   *pgxpool.Pool
		live   func(string) (string, []any)
	}{
		{"supply", supply, func(id string) (string, []any) { return vendorInsert, []any{uuid.NewString(), vendor, id} }},
		{"fulfillment", fulfillment, func(id string) (string, []any) {
			return riderUpdate, []any{rider, toJSON(documents("URN:UUID:" + strings.ToUpper(id)))}
		}},
	} {
		t.Run(fixture.schema, func(t *testing.T) {
			probe := `SELECT ` + fixture.schema + `.private_identity_document_referenced($1)`
			referenced := func(want bool, id any) {
				t.Helper()
				var got bool
				if err := mediaOwner.QueryRow(ctx, probe, id).Scan(&got); err != nil || got != want {
					t.Fatalf("owner reference=%t want %t: %v", got, want, err)
				}
			}
			unreferenced := createAsset()
			referenced(false, unreferenced)
			referenced(true, nil)
			if _, err := mediaRuntime.Exec(ctx, probe, unreferenced); err == nil {
				t.Fatal("ordinary media runtime gained access to the owner reader")
			}
			if _, err := fixture.pool.Exec(ctx, probe, unreferenced); err == nil {
				t.Fatal("ordinary source runtime gained access to the owner reader")
			}

			liveAsset, replayAsset := createAsset(), createAsset()
			query, args := fixture.live(liveAsset)
			exec(fixture.pool, query, args...)
			referenced(true, liveAsset)
			// A moderator can own a retained reply in another country scope.
			// The globally unique exact asset must still deny deletion.
			replay := toJSON(map[string]any{"documents": documents(strings.ReplaceAll(strings.ToUpper(replayAsset), "-", ""))})
			exec(fixture.pool, replayInsert(fixture.schema), uuid.NewString(), uuid.NewString(), uuid.NewString(), replay)
			referenced(true, replayAsset)
			referenced(false, unreferenced)

			writer, err := fixture.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Rollback(ctx)
			query, args = fixture.live(unreferenced)
			if _, err := writer.Exec(ctx, query, args...); err != nil {
				t.Fatal(err)
			}
			referenced(true, unreferenced)
			if err := writer.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			referenced(false, unreferenced)

			eraser, err := mediaOwner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer eraser.Rollback(ctx)
			var busy bool
			if err := eraser.QueryRow(ctx, probe, unreferenced).Scan(&busy); err != nil || busy {
				t.Fatalf("eraser could not freeze the unbound asset: %t %v", busy, err)
			}
			_, err = fixture.pool.Exec(ctx, query, args...)
			assertState(err, "40001")
			if err := eraser.Rollback(ctx); err != nil {
				t.Fatal(err)
			}

			stale, err := fixture.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
			if err != nil {
				t.Fatal(err)
			}
			defer stale.Rollback(ctx)
			// Start the source snapshot before the media owner changes state.
			if _, err := stale.Exec(ctx, `SELECT count(*) FROM `+fixture.schema+`.idempotency_records`); err != nil {
				t.Fatal(err)
			}
			// Inject a historical tombstone from before the Media19 fence.
			// Keep the privileged fixture override and write in one transaction.
			restore, err := root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer restore.Rollback(ctx)
			var fenced bool
			if err = restore.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_trigger
				WHERE tgrelid='media.assets'::regclass AND tgname='protect_ready_identity_document_asset')`).Scan(&fenced); err != nil {
				t.Fatal(err)
			}
			if fenced {
				if _, err = restore.Exec(ctx, `ALTER TABLE media.assets DISABLE TRIGGER protect_ready_identity_document_asset`); err != nil {
					t.Fatal(err)
				}
			}
			if _, err = restore.Exec(ctx, `UPDATE media.assets SET lifecycle_state='DELETED',status='DELETED',version=version+1 WHERE id=$1`, unreferenced); err != nil {
				t.Fatal(err)
			}
			if fenced {
				if _, err = restore.Exec(ctx, `ALTER TABLE media.assets ENABLE ALWAYS TRIGGER protect_ready_identity_document_asset`); err != nil {
					t.Fatal(err)
				}
			}
			if err = restore.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			_, err = stale.Exec(ctx, query, args...)
			assertState(err, "23514")
			if err := stale.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{unreferenced, uuid.NewString()} {
				restored := toJSON(map[string]any{"documents": documents("{" + id + "}")})
				_, err := fixture.pool.Exec(ctx, replayInsert(fixture.schema), tenant, subject, uuid.NewString(), restored)
				assertState(err, "23514")
			}
			referenced(false, unreferenced)
			referenced(true, replayAsset)
		})
	}

	t.Run("ordered installation and authority outage", func(t *testing.T) {
		migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
		if migrationRoot == "" {
			migrationRoot = "../../migrations"
		}
		all, err := migrations.Discover(migrationRoot)
		if err != nil {
			t.Fatal(err)
		}
		var referenceMigrations []migrations.Migration
		for _, item := range all {
			if (item.Service == "supply" && item.Version == 10) ||
				(item.Service == "fulfillment" && item.Version == 26) ||
				(item.Service == "media" && item.Version == 11) {
				referenceMigrations = append(referenceMigrations, item)
			}
		}
		if len(referenceMigrations) != 3 {
			t.Fatal("missing private identity document reference migrations")
		}
		conn, err := root.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		runner, err := migrations.NewRunner(conn.Conn())
		if err != nil {
			t.Fatal(err)
		}
		for _, schema := range []string{"supply", "fulfillment"} {
			if err := runner.Down(ctx, referenceMigrations, schema, 1); err == nil || !strings.Contains(err.Error(), "identity document reference authority is still installed") {
				t.Fatalf("source fence could be removed while Media was installed: %v", err)
			}
		}
		replay := replayInsert("supply")
		ready := createAsset()
		payload := toJSON(map[string]any{"documents": documents(ready)})
		exec(root, `REVOKE EXECUTE ON FUNCTION media.private_identity_document_reference_allowed(uuid) FROM planext4u_supply_owner`)
		_, err = supply.Exec(ctx, replay, tenant, subject, uuid.NewString(), payload)
		assertState(err, "23514")
		exec(root, `GRANT EXECUTE ON FUNCTION media.private_identity_document_reference_allowed(uuid) TO planext4u_supply_owner`)

		if err := runner.Down(ctx, referenceMigrations, "media", 1); err != nil {
			t.Fatal(err)
		}
		legacy := uuid.NewString()
		exec(supply, replay, tenant, subject, uuid.NewString(), toJSON(map[string]any{"documents": documents(legacy)}))
		for _, schema := range []string{"supply", "fulfillment"} {
			if err := runner.Down(ctx, referenceMigrations, schema, 1); err != nil {
				t.Fatal(err)
			}
			key := uuid.NewString()
			exec(root, replayInsert(schema), tenant, subject, key, []byte(`{"documents":{"unknown":"legacy encoding"}}`))
			if err := runner.Up(ctx, referenceMigrations, schema); err != nil {
				t.Fatal(err)
			}
			probe := `SELECT ` + schema + `.private_identity_document_referenced($1)`
			var blocked bool
			if err := mediaOwner.QueryRow(ctx, probe, ready).Scan(&blocked); err != nil || !blocked {
				t.Fatalf("malformed retained document history did not fail closed: %t %v", blocked, err)
			}
			exec(root, `DELETE FROM `+schema+`.idempotency_records WHERE idempotency_key=$1`, key)
			if err := mediaOwner.QueryRow(ctx, probe, ready).Scan(&blocked); err != nil || blocked {
				t.Fatalf("unrelated asset stayed blocked after malformed history removal: %t %v", blocked, err)
			}
		}
		stale, err := supply.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
		if err != nil {
			t.Fatal(err)
		}
		defer stale.Rollback(ctx)
		if _, err := stale.Exec(ctx, `SELECT count(*) FROM supply.idempotency_records`); err != nil {
			t.Fatal(err)
		}
		if err := runner.Up(ctx, referenceMigrations, "media"); err != nil {
			t.Fatal(err)
		}
		_, err = stale.Exec(ctx, replay, tenant, subject, uuid.NewString(),
			toJSON(map[string]any{"documents": documents(uuid.NewString())}))
		assertState(err, "23514")
		if err := stale.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		var retained bool
		if err := mediaOwner.QueryRow(ctx, `SELECT supply.private_identity_document_referenced($1)`, legacy).Scan(&retained); err != nil || !retained {
			t.Fatalf("legacy source reference did not survive the ordered install: %t %v", retained, err)
		}
	})
}
