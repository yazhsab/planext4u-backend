//go:build integration

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/carrier"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/order"
)

func TestPostgresStandaloneConsignmentVerifierIngressUsesDedicatedLogin(t *testing.T) {
	const env = "CARRIER_CONSIGNMENT_VERIFIER_PROCESS_DATABASE_TEST_URL"
	raw := os.Getenv(env)
	target, err := url.Parse(raw)
	if raw != "" && (err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") || !strings.HasPrefix(target.Path, "/p4u_authority_")) {
		t.Fatal("standalone verifier fixture requires disposable loopback PostgreSQL")
	}
	ctx, root := integrationfixture.Database(t, env)
	role := "p4u_consignment_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	ident := pgx.Identifier{role}.Sanitize()
	password := uuid.NewString()
	adminSQL := func(query string) {
		t.Helper()
		if _, err := root.Exec(ctx, query); err != nil {
			t.Fatalf("fixture authority SQL failed: %v", err)
		}
	}
	adminSQL(fmt.Sprintf("CREATE ROLE %s LOGIN NOINHERIT PASSWORD '%s'", ident, password))
	adminSQL("GRANT " + carrier.ConsignmentVerifierRole + " TO " + ident + " WITH INHERIT FALSE, SET TRUE")
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := root.Exec(cleanup, "DROP OWNED BY "+ident); err != nil {
			t.Error(err)
		}
		if _, err := root.Exec(cleanup, "DROP ROLE "+ident); err != nil {
			t.Error(err)
		}
	})
	login := *target
	login.User = url.UserPassword(role, password)
	dbFile, keyPath := filepath.Join(t.TempDir(), "database"), filepath.Join(t.TempDir(), "keys")
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tenant, buyer, vendor, generation := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	const authority = "fixture-ed25519-consignment"
	keyBody, err := json.Marshal([]keyFile{{AuthorityID: authority, GenerationID: generation, TenantID: tenant, Country: "IN", VendorID: vendor, PublicKey: pub}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyBody, 0600); err != nil {
		t.Fatal(err)
	}
	values := map[string]string{
		"CARRIER_CONSIGNMENT_VERIFIER_ENABLED":           "true",
		"CARRIER_CONSIGNMENT_VERIFIER_DATABASE_URL_FILE": dbFile,
		"CARRIER_CONSIGNMENT_VERIFIER_KEYS_FILE":         keyPath,
	}
	lookup := func(key string) (string, bool) { v, ok := values[key]; return v, ok }
	check := func(dsn string, want int) {
		t.Helper()
		if err := os.WriteFile(dbFile, []byte(dsn), 0600); err != nil {
			t.Fatal(err)
		}
		var output, diagnostic bytes.Buffer
		code := run(ctx, []string{"check"}, lookup, &output, &diagnostic)
		if code != want || strings.Contains(output.String()+diagnostic.String(), password) || strings.Contains(output.String()+diagnostic.String(), dsn) {
			t.Fatalf("standalone verifier startup returned %d, expected %d", code, want)
		}
	}
	check(raw, 1)
	check(login.String(), 0)
	adminSQL("GRANT planext4u_admin_runtime TO " + ident + " WITH INHERIT FALSE, SET TRUE")
	check(login.String(), 1)
	adminSQL("REVOKE planext4u_admin_runtime FROM " + ident)
	adminSQL("GRANT USAGE ON SCHEMA admin TO " + ident)
	adminSQL("GRANT SELECT(id) ON admin.changes TO " + ident)
	check(login.String(), 1)
	adminSQL("REVOKE SELECT(id) ON admin.changes FROM " + ident)
	adminSQL("REVOKE USAGE ON SCHEMA admin FROM " + ident)
	check(login.String(), 0)

	connection, err := pgx.Connect(ctx, login.String())
	if err != nil {
		t.Fatal("could not connect exact test LOGIN")
	}
	defer connection.Close(ctx)
	assertNoRawAccess := func() {
		t.Helper()
		for _, query := range []string{
			"SELECT id FROM admin.changes LIMIT 1",
			"SELECT id FROM ordering.orders LIMIT 1",
			"SELECT id FROM ordering.carrier_consignment_verified_observations LIMIT 1",
			"SELECT id FROM payment.payments LIMIT 1",
		} {
			_, err := connection.Exec(ctx, query)
			var denied *pgconn.PgError
			if !errors.As(err, &denied) || denied.Code != "42501" {
				t.Fatalf("verifier LOGIN or its selected role can read a raw table: %v", err)
			}
		}
	}
	assertNoRawAccess()
	if _, err := connection.Exec(ctx, "SET ROLE "+carrier.ConsignmentVerifierRole); err != nil {
		t.Fatal("dedicated LOGIN could not select its verifier role")
	}
	assertNoRawAccess()

	orders, err := order.NewPostgresService(integrationfixture.RuntimePool(t, ctx, root, "planext4u_transaction_runtime"), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	zero, total := order.Money{Currency: "INR"}, order.Money{Currency: "INR", AmountMinor: 1200}
	owned, _, err := orders.Create(order.Scope{TenantID: tenant, Country: "IN", CustomerID: buyer}, "standalone-verifier-"+uuid.NewString(), order.CheckoutSnapshot{
		CheckoutReference: "checkout-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16],
		Lines: []order.LineSnapshot{{VariantID: uuid.NewString(), ItemID: uuid.NewString(), ItemName: "Synthetic product", VariantName: "Standard",
			Quantity: 1, VendorID: vendor, UnitPrice: total, LineTotal: total, VendorTier: "STANDARD", CommercialRuleSource: "PLAN_DEFAULT"}},
		Address:  order.AddressSnapshot{AddressID: uuid.NewString()},
		Delivery: order.DeliverySnapshot{SlotID: uuid.NewString(), WindowStart: time.Now(), WindowEnd: time.Now().Add(time.Hour), Fee: zero},
		Subtotal: total, Discount: zero, Tax: zero, Fees: zero, ProductTax: zero, ProductTaxTreatment: "INCLUSIVE", PlatformFee: zero, PlatformFeeTax: zero,
		DeliveryFee: zero, MarketplaceCommission: zero, WalletRedemptionLimit: zero, WalletApplied: zero, Total: total,
		PricingPolicyVersion: "synthetic-pricing", CommercialPolicyVersion: "synthetic-terms", ReservationID: uuid.NewString(), PaymentID: uuid.NewString(), PaymentMethod: "RAZORPAY",
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := root.Exec(ctx, `INSERT INTO fulfillment.carrier_product_authority_generations
		(tenant_id,country,authority_id,generation_id,activated_at,expires_at)
		VALUES($1,'IN',$2,$3,clock_timestamp()-interval '1 second',clock_timestamp()+interval '1 hour')`,
		tenant, authority, generation); err != nil {
		t.Fatal(err)
	}

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := probe.Addr().String()
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	values["HTTP_ADDRESS"] = address
	listenContext, cancel := context.WithCancel(ctx)
	done := make(chan int, 1)
	var output, diagnostic bytes.Buffer
	var process *os.Process
	if binary := os.Getenv("CARRIER_CONSIGNMENT_VERIFIER_TEST_BINARY"); binary != "" {
		cmd := exec.Command(binary)
		cmd.Env = []string{"APP_ENV=development"}
		for key, value := range values {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
		cmd.Stdout, cmd.Stderr = &output, &diagnostic
		if err := cmd.Start(); err != nil {
			cancel()
			t.Fatal("could not start exact standalone verifier binary")
		}
		process = cmd.Process
		go func() {
			_ = cmd.Wait()
			done <- cmd.ProcessState.ExitCode()
		}()
	} else {
		go func() { done <- run(listenContext, nil, lookup, &output, &diagnostic) }()
	}
	t.Cleanup(func() {
		cancel()
		if process != nil {
			_ = process.Signal(os.Interrupt)
		}
		select {
		case code := <-done:
			if code != 0 || strings.Contains(output.String()+diagnostic.String(), password) || strings.Contains(output.String()+diagnostic.String(), login.String()) {
				t.Errorf("loopback verifier stopped unexpectedly with code %d", code)
			}
		case <-time.After(10 * time.Second):
			if process != nil {
				_ = process.Kill()
			}
			t.Error("loopback verifier did not stop")
		}
	})
	client := &http.Client{Timeout: 2 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	send := func(method, route string, body []byte, signature string) (*http.Response, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, method, "http://"+address+route, bytes.NewReader(body))
		if err != nil {
			return nil, nil, err
		}
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-P4U-Carrier-Signature", signature)
		}
		response, err := client.Do(req)
		if err != nil {
			return nil, nil, err
		}
		defer response.Body.Close()
		payload, err := io.ReadAll(io.LimitReader(response.Body, 8192))
		return response, payload, err
	}
	waitReady := func(want int) {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			res, _, err := send(http.MethodGet, "/readyz", nil, "")
			if err == nil && res.StatusCode == want {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("loopback readiness did not reach HTTP %d", want)
	}
	waitReady(http.StatusOK)
	route := "/internal/carrier/consignment-observations/" + authority + "/" + generation
	evidence := func(issuedAt, expiry time.Time) ([]byte, string) {
		t.Helper()
		body, err := json.Marshal(carrier.ConsignmentEvidencePayload{
			Kind: carrier.VerifiedProductConsignment, TenantID: tenant, Country: "IN", CustomerID: buyer, VendorID: vendor,
			OrderID: owned.ID, ShipmentID: "", OrderingRevision: owned.Revision, AuthorityID: authority, GenerationID: generation,
			ConsignmentReference: "synthetic-consignment", EvidenceReference: "synthetic-proof", ProviderRecordSHA256: strings.Repeat("a", 64),
			IssuedAt: issuedAt.UTC().Format(time.RFC3339Nano), ExpiresAt: expiry.UTC().Format(time.RFC3339Nano),
		})
		if err != nil {
			t.Fatal(err)
		}
		return body, hex.EncodeToString(ed25519.Sign(priv, carrier.ConsignmentEvidenceSigningBytes(authority, generation, body)))
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	valid, signature := evidence(now.Add(-time.Second), now.Add(time.Minute))
	expired, expiredSignature := evidence(now.Add(-3*time.Minute), now.Add(-2*time.Minute))
	post := func(body []byte, signature string, want int) (*http.Response, []byte) {
		t.Helper()
		res, payload, err := send(http.MethodPost, route, body, signature)
		if err != nil || res.StatusCode != want || res.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("consignment ingress expected HTTP %d, response=%v err=%v", want, res, err)
		}
		if bytes.Contains(payload, []byte(tenant)) || bytes.Contains(payload, []byte(vendor)) || bytes.Contains(payload, []byte(password)) {
			t.Fatal("consignment ingress returned source identity or credentials")
		}
		return res, payload
	}
	post(valid, strings.Repeat("0", ed25519.SignatureSize*2), http.StatusUnauthorized)
	post(expired, expiredSignature, http.StatusUnauthorized)
	post(bytes.Repeat([]byte("x"), 4097), signature, http.StatusRequestEntityTooLarge)
	first, body := post(valid, signature, http.StatusOK)
	var response map[string]string
	if json.Unmarshal(body, &response) != nil || len(response) != 1 || uuid.Validate(response["observation_id"]) != nil ||
		first.Header.Get("Idempotency-Replayed") != "" {
		t.Fatal("successful verification returned unexpected receipt shape")
	}
	again, replay := post(valid, signature, http.StatusOK)
	if !bytes.Equal(body, replay) || again.Header.Get("Idempotency-Replayed") != "true" {
		t.Fatal("exact replay changed the original observation")
	}

	const routine = " ON FUNCTION " + carrier.ConsignmentObservationProcedure
	adminSQL("REVOKE EXECUTE" + routine + " FROM " + carrier.ConsignmentVerifierRole)
	waitReady(http.StatusServiceUnavailable)
	post(valid, signature, http.StatusServiceUnavailable)
	adminSQL("GRANT EXECUTE" + routine + " TO " + carrier.ConsignmentVerifierRole)
	waitReady(http.StatusOK)
	_, replay = post(valid, signature, http.StatusOK)
	if !bytes.Equal(body, replay) {
		t.Fatal("restored authority changed the durable observation")
	}
	var records, reservations, approvals int
	if err := root.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM ordering.carrier_consignment_verified_observations WHERE tenant_id=$1),
		(SELECT count(*) FROM ordering.carrier_consignment_evidence_reservations WHERE tenant_id=$1),
		(SELECT count(*) FROM ordering.carrier_product_custody_authorizations WHERE tenant_id=$1)`, tenant).
		Scan(&records, &reservations, &approvals); err != nil || records != 1 || reservations != 0 || approvals != 0 {
		t.Fatalf("unexpected authority effects: observations=%d reservations=%d approvals=%d err=%v", records, reservations, approvals, err)
	}
}
