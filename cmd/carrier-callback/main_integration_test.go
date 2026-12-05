//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/carrier"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

func TestPostgresCarrierCallbackStartupRejectsExcessAuthority(t *testing.T) {
	const key = "CARRIER_CALLBACK_PROCESS_DATABASE_TEST_URL"
	raw := os.Getenv(key)
	if raw != "" {
		target, err := url.Parse(raw)
		if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") || !strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("callback process requires a disposable loopback database")
		}
	}
	ctx, root := integrationfixture.Database(t, key)
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	all, err := migrations.Discover(migrationRoot)
	if err != nil {
		t.Fatal(err)
	}
	var boundary migrations.Migration
	for _, migration := range all {
		if migration.Service == "fulfillment" && migration.Version == 37 {
			boundary = migration
			break
		}
	}
	if boundary.Name != "carrier_production_writer_boundary" {
		t.Fatal("missing writer-boundary migration")
	}
	const legacyBinding = `INSERT INTO fulfillment.carrier_product_bindings
		(id,tenant_id,country,customer_identity_id,vendor_identity_id,order_id,ordering_revision,authority_id,generation_id,
		 consignment_reference,payment_id,payment_method,captured_minor,currency,authorization_sha256,bound_at)
		VALUES(gen_random_uuid(),gen_random_uuid(),'IN',gen_random_uuid(),gen_random_uuid(),gen_random_uuid(),1,
		 'synthetic-legacy',gen_random_uuid(),'synthetic-consignment',gen_random_uuid(),'RAZORPAY',1,'INR',repeat('a',64),clock_timestamp())`
	withFixtureTransaction := func(test func(pgx.Tx)) {
		t.Helper()
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		test(tx)
	}
	mustExec := func(tx pgx.Tx, sql string) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	withFixtureTransaction(func(tx pgx.Tx) {
		// A temporary privilege regression must still hit the owner-only trigger.
		mustExec(tx, "GRANT INSERT ON fulfillment.carrier_product_bindings TO planext4u_fulfillment_runtime")
		mustExec(tx, "SET LOCAL ROLE planext4u_fulfillment_runtime")
		var denial *pgconn.PgError
		if _, err := tx.Exec(ctx, legacyBinding); !errors.As(err, &denial) || denial.Code != "42501" ||
			denial.Message != "carrier binding owner authority is required" {
			t.Fatalf("grant drift did not hit the binding owner trigger: %v", err)
		}
	})
	withFixtureTransaction(func(tx pgx.Tx) {
		// With the boundary removed, reproduce the old unauthorized claim.
		mustExec(tx, boundary.Down)
		mustExec(tx, "SET LOCAL ROLE planext4u_fulfillment_runtime")
		mustExec(tx, legacyBinding)
		mustExec(tx, "RESET ROLE")
		var refusal *pgconn.PgError
		if _, err := tx.Exec(ctx, boundary.Up); !errors.As(err, &refusal) || refusal.Code != "P0001" ||
			refusal.Message != "cannot enable carrier writer boundary with unverified custody" {
			t.Fatalf("writer boundary accepted legacy custody on upgrade: %v", err)
		}
	})
	role := "p4u_callback_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	password := uuid.NewString()
	identifier := pgx.Identifier{role}.Sanitize()
	commands := []string{
		fmt.Sprintf("CREATE ROLE %s LOGIN NOINHERIT PASSWORD '%s'", identifier, password),
		fmt.Sprintf("GRANT %s TO %s WITH INHERIT FALSE, SET TRUE", carrier.CallbackRole, identifier),
	}
	for _, command := range commands {
		if _, err := root.Exec(ctx, command); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := root.Exec(cleanup, "DROP OWNED BY "+identifier); err != nil {
			t.Error(err)
		}
		if _, err := root.Exec(cleanup, "DROP ROLE "+identifier); err != nil {
			t.Error(err)
		}
	})
	dir := t.TempDir()
	accountsPath, dbPath := filepath.Join(dir, "accounts.json"), filepath.Join(dir, "database.url")
	account := accountFile{AuthorityID: "synthetic-isolated-ingress", GenerationID: uuid.NewString(),
		TenantID: uuid.NewString(), Country: "IN", SigningKey: bytes.Repeat([]byte{2}, 32)}
	accounts, err := json.Marshal([]accountFile{account})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(accountsPath, accounts, 0600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"CARRIER_CALLBACK_ENABLED": "true", "CARRIER_CALLBACK_DATABASE_URL_FILE": dbPath, "CARRIER_CALLBACK_ACCOUNTS_FILE": accountsPath}
	lookup := func(key string) (string, bool) { value, found := env[key]; return value, found }
	target, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	target.User = url.UserPassword(role, password)
	check := func(dsn string, expected int) {
		t.Helper()
		if err := os.WriteFile(dbPath, []byte(dsn), 0600); err != nil {
			t.Fatal(err)
		}
		var out, diagnostic bytes.Buffer
		code := run(ctx, []string{"check"}, lookup, &out, &diagnostic)
		if code != expected || strings.Contains(out.String()+diagnostic.String(), password) || strings.Contains(out.String()+diagnostic.String(), dsn) {
			t.Fatalf("isolated ingress startup returned %d, want %d. %s%s", code, expected, out.String(), diagnostic.String())
		}
	}
	check(raw, 1)
	check(target.String(), 0)
	for _, privilege := range []string{
		fmt.Sprintf("GRANT SELECT ON fulfillment.carrier_product_events TO %s", identifier),
		fmt.Sprintf("GRANT SELECT (binding_id) ON fulfillment.carrier_product_events TO %s", identifier),
		fmt.Sprintf("GRANT planext4u_fulfillment_runtime TO %s WITH INHERIT FALSE, SET TRUE", identifier),
	} {
		if _, err := root.Exec(ctx, privilege); err != nil {
			t.Fatal(err)
		}
		check(target.String(), 1)
		if _, err := root.Exec(ctx, "REVOKE ALL ON fulfillment.carrier_product_events FROM "+identifier); err != nil {
			t.Fatal(err)
		}
		if _, err := root.Exec(ctx, "REVOKE SELECT (binding_id) ON fulfillment.carrier_product_events FROM "+identifier); err != nil {
			t.Fatal(err)
		}
		if _, err := root.Exec(ctx, "REVOKE planext4u_fulfillment_runtime FROM "+identifier); err != nil {
			t.Fatal(err)
		}
	}
	check(target.String(), 0)

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	env["HTTP_ADDRESS"] = probe.Addr().String()
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	service, stop := context.WithCancel(ctx)
	exited := make(chan int, 1)
	go func() { exited <- run(service, nil, lookup, io.Discard, io.Discard) }()
	t.Cleanup(func() {
		stop()
		select {
		case code := <-exited:
			if code != 0 {
				t.Errorf("isolated listener returned %d", code)
			}
		case <-time.After(6 * time.Second):
			t.Error("isolated listener did not stop")
		}
	})
	baseURL := "http://" + env["HTTP_ADDRESS"]
	client := &http.Client{Timeout: time.Second}
	waitReady := func(want int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			response, err := client.Get(baseURL + "/readyz")
			if err == nil {
				response.Body.Close()
				if response.StatusCode == want {
					return
				}
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("isolated listener did not become ready with status %d", want)
	}
	waitReady(http.StatusOK)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		baseURL+"/internal/carrier/callbacks/"+account.AuthorityID+"/"+account.GenerationID, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-P4U-Carrier-Issued-At", time.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano))
	request.Header.Set("X-P4U-Carrier-Signature", strings.Repeat("0", 64))
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("forged callback returned %d", response.StatusCode)
	}
	if _, err := root.Exec(ctx, "REVOKE EXECUTE ON FUNCTION "+carrier.CallbackProcedure+" FROM "+carrier.CallbackRole); err != nil {
		t.Fatal(err)
	}
	waitReady(http.StatusServiceUnavailable)
	if _, err := root.Exec(ctx, "GRANT EXECUTE ON FUNCTION "+carrier.CallbackProcedure+" TO "+carrier.CallbackRole); err != nil {
		t.Fatal(err)
	}
	waitReady(http.StatusOK)
}
