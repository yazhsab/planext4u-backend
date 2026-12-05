//go:build integration

package payment

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

type legacyHostedCaptureProvider struct {
	ProviderInitializer
	verifier ProviderVerifier
}

func (provider legacyHostedCaptureProvider) Verify(ctx context.Context, payment Payment) (ProviderVerification, error) {
	result, err := provider.verifier.Verify(ctx, payment)
	result.hostedCaptureDigest = ""
	return result, err
}

func TestPostgresHostedCaptureEvidenceRequiresNativeAuthorityAndAcknowledgement(t *testing.T) {
	dsn := os.Getenv("HOSTED_CAPTURE_EVIDENCE_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("HOSTED_CAPTURE_EVIDENCE_DATABASE_TEST_URL is not set")
	}
	target, err := url.Parse(dsn)
	if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") ||
		!strings.HasPrefix(target.Path, "/p4u_authority_") {
		t.Fatal("hosted capture test requires a disposable local authority database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	root, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	all, err := migrations.Discover(migrationRoot)
	if err != nil {
		t.Fatal(err)
	}
	connection, err := root.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrations.NewRunner(connection.Conn())
	if err == nil {
		err = runner.Up(ctx, all, "all")
	}
	connection.Release()
	if err != nil {
		t.Fatal(err)
	}
	rolePool := func(role string) *pgxpool.Pool {
		t.Helper()
		config := root.Config()
		config.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
			_, err := c.Exec(ctx, "SET ROLE "+pgx.Identifier{role}.Sanitize())
			return err
		}
		pool, err := pgxpool.NewWithConfig(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		return pool
	}
	paymentPool := rolePool("planext4u_transaction_runtime")
	bookingOwner := rolePool("planext4u_booking_owner")
	bookingRuntime := rolePool("planext4u_booking_runtime")
	commerceOwner := rolePool("planext4u_commerce_owner")

	now := time.Now().UTC().Truncate(time.Microsecond)
	expires := now.Add(time.Hour)
	apiSecret := []byte("synthetic-hosted-capture-provider-credential")
	webhookSecret := []byte("synthetic-hosted-capture-webhook-credential")
	const amount int64 = 63000
	var providerReversed atomic.Bool
	var paystackLookupID atomic.Int64
	paystackLookupID.Store(987654)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, "/v1/") {
			user, secret, ok := req.BasicAuth()
			if !ok || user != "rzp_test_hosted_capture" || secret != string(apiSecret) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		} else if req.Header.Get("Authorization") != "Bearer "+string(apiSecret) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case req.Method == http.MethodPost && req.URL.Path == "/v1/orders":
			var order struct{ Receipt string }
			if err := json.NewDecoder(req.Body).Decode(&order); err != nil || !safeID(order.Receipt) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			fmt.Fprintf(w, `{"id":"order_%s","entity":"order","amount":%d,"currency":"INR","status":"created"}`, order.Receipt, amount)
		case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/v1/payments/pay_"):
			key := strings.TrimPrefix(req.URL.Path, "/v1/payments/pay_")
			refunded := 0
			if providerReversed.Load() {
				refunded = 100
			}
			fmt.Fprintf(w, `{"id":"pay_%s","order_id":"order_%s","status":"captured","captured":true,"amount_refunded":%d,"amount":%d,"currency":"INR"}`, key, key, refunded, amount)
		case req.Method == http.MethodPost && req.URL.Path == "/transaction/initialize":
			var order struct{ Reference string }
			if err := json.NewDecoder(req.Body).Decode(&order); err != nil || !safeID(order.Reference) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			fmt.Fprintf(w, `{"status":true,"data":{"reference":"%s","access_code":"synthetic_hosted_access","authorization_url":"https://checkout.paystack.com/synthetic_hosted_access"}}`, order.Reference)
		case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/transaction/verify/"):
			key := strings.TrimPrefix(req.URL.Path, "/transaction/verify/")
			status := "success"
			if providerReversed.Load() {
				status = "reversed"
			}
			fmt.Fprintf(w, `{"status":true,"data":{"id":%d,"reference":"%s","status":"%s","amount":%d,"currency":"NGN"}}`, paystackLookupID.Load(), key, status, amount)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer provider.Close()
	base, err := url.Parse(provider.URL)
	if err != nil {
		t.Fatal(err)
	}
	razorpay, err := NewRazorpayProvider(HTTPProviderConfig{BaseURL: base, PublicKey: "rzp_test_hosted_capture", Secret: apiSecret, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	paystack, err := NewPaystackProvider(HTTPProviderConfig{BaseURL: base, PublicKey: "pk_test_hosted_capture", Secret: apiSecret, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewPostgresService(paymentPool, func() time.Time { return now },
		map[Method][]byte{MethodRazorpay: webhookSecret, MethodPaystack: webhookSecret},
		map[Method]ProviderInitializer{MethodRazorpay: razorpay, MethodPaystack: paystack})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	legacyService, err := NewPostgresService(paymentPool, func() time.Time { return now },
		map[Method][]byte{MethodRazorpay: webhookSecret, MethodPaystack: webhookSecret},
		map[Method]ProviderInitializer{
			MethodRazorpay: legacyHostedCaptureProvider{razorpay, razorpay},
			MethodPaystack: legacyHostedCaptureProvider{paystack, paystack},
		})
	if err != nil {
		t.Fatal(err)
	}
	const proofSQL = `SELECT payment.saved_address_booking_hosted_capture_closed($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`
	for _, fixture := range []struct {
		country, currency, kind string
		method                  Method
	}{
		{"IN", "INR", "DEPOSIT", MethodRazorpay}, {"NG", "NGN", "DEPOSIT", MethodPaystack},
		{"IN", "INR", "BALANCE", MethodRazorpay}, {"NG", "NGN", "BALANCE", MethodPaystack},
	} {
		t.Run(fixture.country+"/"+fixture.kind, func(t *testing.T) {
			scope := Scope{TenantID: uuid.NewString(), Country: fixture.country, CustomerID: uuid.NewString()}
			source := uuid.NewString()
			order, command := source, "booking-create-"+source+"-payment"
			if fixture.kind == "BALANCE" {
				order = "booking-balance-" + source
				command = order
			}
			money := Money{AmountMinor: amount, Currency: fixture.currency}
			created, _, err := CreateHostedBefore(ctx, service, scope, command, order, fixture.method, money, Payer{Email: "test@example.com"}, expires)
			if err != nil || created.Status != StatusProviderOrderCreated {
				t.Fatalf("initialize exact hosted payment: %v, %s", err, created.Status)
			}
			args := []any{scope.TenantID, scope.Country, scope.CustomerID, created.ID, source, fixture.kind,
				fixture.method, amount, fixture.currency, expires}
			proof := func(want bool, input ...any) {
				t.Helper()
				var got bool
				if err := bookingOwner.QueryRow(ctx, proofSQL, input...).Scan(&got); err != nil || got != want {
					t.Fatalf("closed capture proof=%t want %t: %v", got, want, err)
				}
			}
			ack := func(want int) {
				t.Helper()
				count, err := service.ProcessOutcomes(ctx, 10, func(_ context.Context, _ string, p Payment) error {
					if p.ID != created.ID || p.Amount != money {
						return ErrReconciliation
					}
					return nil
				})
				if err != nil || count != want {
					t.Fatalf("outcome acknowledgement count=%d want %d: %v", count, want, err)
				}
			}
			transaction := "pay_" + order
			if fixture.method == MethodPaystack {
				transaction = "paystack-987654"
				if fixture.kind == "DEPOSIT" {
					transaction = "paystack-987653"
				}
			}
			proof(false, args...)
			wantSource := "SIGNED_WEBHOOK"
			if fixture.kind == "DEPOSIT" {
				eventID := "capture-" + created.ID
				var body []byte
				var signature string
				if fixture.method == MethodRazorpay {
					body = razorpayPaymentEvent(t, "payment.captured", created.ID, created.ProviderReference, transaction, amount)
					signature = Sign(webhookSecret, body)
				} else {
					body = []byte(fmt.Sprintf(`{"event":"charge.success","data":{"id":987653,"reference":"%s","status":"success","amount":%d,"currency":"NGN","metadata":{"planext4u_payment_id":"%s"}}}`, created.ProviderReference, amount, created.ID))
					mac := hmac.New(sha512.New, webhookSecret)
					_, _ = mac.Write(body)
					signature = hex.EncodeToString(mac.Sum(nil))
				}
				if _, _, err := service.HandleProviderWebhook(fixture.method, "bad-signature", eventID, body); err != ErrSignatureInvalid {
					t.Fatalf("unsigned event accepted: %v", err)
				}
				if fixture.method == MethodRazorpay {
					if _, err := root.Exec(ctx, `CREATE FUNCTION payment.hosted_capture_outcome_fault() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN RAISE EXCEPTION 'synthetic outcome failure'; END $$;
						CREATE TRIGGER hosted_capture_outcome_fault BEFORE INSERT ON payment.outcome_deliveries
						FOR EACH ROW EXECUTE FUNCTION payment.hosted_capture_outcome_fault();`); err != nil {
						t.Fatal(err)
					}
					if _, _, err := service.HandleProviderWebhook(fixture.method, signature, eventID, body); err == nil {
						t.Fatal("capture unexpectedly committed when outcome enqueue failed")
					}
					var noFact bool
					if err := root.QueryRow(ctx, `SELECT NOT EXISTS(SELECT 1 FROM payment.hosted_capture_evidence WHERE payment_id=$1)
						AND NOT EXISTS(SELECT 1 FROM payment.provider_events WHERE payment_id=$1)
						AND NOT EXISTS(SELECT 1 FROM payment.outcome_deliveries WHERE payment_id=$1)
						AND EXISTS(SELECT 1 FROM payment.payments WHERE id=$1 AND status='PROVIDER_ORDER_CREATED')`, created.ID).Scan(&noFact); err != nil || !noFact {
						t.Fatalf("capture, typed evidence and outcome did not roll back together: %v", err)
					}
					if _, err := root.Exec(ctx, `DROP TRIGGER hosted_capture_outcome_fault ON payment.outcome_deliveries;
						DROP FUNCTION payment.hosted_capture_outcome_fault();`); err != nil {
						t.Fatal(err)
					}
				}
				for _, wantReplay := range []bool{false, true} {
					captured, replay, err := service.HandleProviderWebhook(fixture.method, signature, eventID, body)
					if err != nil || replay != wantReplay || captured.ProviderTransactionReference != transaction {
						t.Fatalf("capture/replay=%t want %t: %v", replay, wantReplay, err)
					}
				}
			} else {
				wantSource = "VERIFIED_LOOKUP"
				legacy := mustJSON(t, ProviderEvent{EventID: "legacy-" + created.ID, PaymentID: created.ID,
					ProviderReference: created.ProviderReference, ProviderTransactionReference: transaction,
					Status: StatusCaptured, AmountMinor: amount, Currency: fixture.currency})
				for _, wantReplay := range []bool{false, true} {
					if _, replay, err := service.HandleWebhook(fixture.method, Sign(webhookSecret, legacy), legacy); err != nil || replay != wantReplay {
						t.Fatalf("legacy callback replay=%t want %t: %v", replay, wantReplay, err)
					}
				}
				ack(1)
				proof(false, args...)
				if actual, err := legacyService.ReconcileWithProvider(ctx, scope, created.ID); err != nil || actual.Status != StatusReconciled {
					t.Fatalf("legacy reconciliation: %v, %s", err, actual.Status)
				}
				ack(1)
				proof(false, args...)
				for range 2 {
					if actual, err := service.ReconcileWithProvider(ctx, scope, created.ID); err != nil || actual.Status != StatusReconciled {
						t.Fatalf("fresh authenticated reconciliation: %v, %s", err, actual.Status)
					}
				}
			}
			proof(false, args...)
			ack(1)
			ack(0)
			proof(true, args...)
			var storedSource string
			var generation int64
			if err := root.QueryRow(ctx, `SELECT source,prior_outcome_generation FROM payment.hosted_capture_evidence WHERE payment_id=$1`, created.ID).Scan(&storedSource, &generation); err != nil ||
				storedSource != wantSource || (generation == 0) != (wantSource == "SIGNED_WEBHOOK") {
				t.Fatalf("typed evidence source=%q generation=%d: %v", storedSource, generation, err)
			}
			wrong := append([]any{}, args...)
			wrong[9] = expires.Add(time.Second)
			proof(false, wrong...)
			wrong[9], wrong[5] = expires, "CHECKOUT"
			proof(false, wrong...)
			if _, err := bookingRuntime.Exec(ctx, proofSQL, args...); err == nil {
				t.Fatal("booking runtime gained owner proof access")
			}
			if _, err := root.Exec(ctx, `UPDATE payment.hosted_capture_evidence SET amount_minor=amount_minor+1 WHERE payment_id=$1`, created.ID); err == nil {
				t.Fatal("typed receipt was mutable")
			}
			if fixture.kind == "BALANCE" {
				providerReversed.Store(true)
				defer providerReversed.Store(false)
				if _, err := service.ReconcileWithProvider(ctx, scope, created.ID); err != ErrReconciliation {
					t.Fatalf("known provider refund or reversal was accepted: %v", err)
				}
				if actual, err := service.Get(scope, created.ID); err != nil || actual.Status != StatusReconciled {
					t.Fatalf("provider exception changed money state: %v, %s", err, actual.Status)
				}
				proof(false, args...)
			}
		})
	}
	t.Run("exact product checkout", func(t *testing.T) {
		paystackLookupID.Store(987655)
		const checkoutProof = `SELECT payment.saved_address_checkout_hosted_capture_fingerprint($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`
		for _, fixture := range []struct {
			country, currency string
			method            Method
		}{{"IN", "INR", MethodRazorpay}, {"NG", "NGN", MethodPaystack}} {
			t.Run(fixture.country, func(t *testing.T) {
				scope := Scope{TenantID: uuid.NewString(), Country: fixture.country, CustomerID: uuid.NewString()}
				clientKey := "synthetic-checkout-" + uuid.NewString()
				scopeKey := strings.Join([]string{scope.TenantID, scope.Country, scope.CustomerID}, "\x00")
				intent := uuid.NewSHA1(uuid.NameSpaceOID, []byte("checkout-place-intent\x00"+scopeKey+"\x00"+clientKey)).String()
				referenceDigest := sha256.Sum256([]byte(scopeKey + "\x00" + clientKey))
				commandDigest := sha256.Sum256([]byte(intent))
				reference := "checkout-" + hex.EncodeToString(referenceDigest[:8])
				command := "place-payment-" + hex.EncodeToString(commandDigest[:8])
				money := Money{AmountMinor: amount, Currency: fixture.currency}
				created, _, err := CreateHostedBefore(ctx, service, scope, command, reference, fixture.method, money, Payer{Email: "test@example.com"}, expires)
				if err != nil || created.Status != StatusProviderOrderCreated {
					t.Fatalf("initialize exact checkout payment: %v, %s", err, created.Status)
				}
				var cutoff time.Time
				if err := root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&cutoff); err != nil {
					t.Fatal(err)
				}
				args := []any{scope.TenantID, scope.Country, scope.CustomerID, intent, clientKey, created.ID, fixture.method, amount, fixture.currency, expires, cutoff}
				probe := func(input []any) string {
					t.Helper()
					var digest *string
					if err := commerceOwner.QueryRow(ctx, checkoutProof, input...).Scan(&digest); err != nil {
						t.Fatal(err)
					}
					if digest == nil {
						return ""
					}
					return *digest
				}
				if probe(args) != "" {
					t.Fatal("initialized payment supplied checkout proof")
				}
				if fixture.method == MethodRazorpay {
					body := razorpayPaymentEvent(t, "payment.captured", created.ID, created.ProviderReference, "pay_"+reference, amount)
					if _, _, err := service.HandleProviderWebhook(fixture.method, Sign(webhookSecret, body), "capture-"+created.ID, body); err != nil {
						t.Fatal(err)
					}
				} else if _, err := service.ReconcileWithProvider(ctx, scope, created.ID); err != nil {
					t.Fatal(err)
				}
				if probe(args) != "" {
					t.Fatal("unacknowledged payment supplied checkout proof")
				}
				if count, err := service.ProcessOutcomes(ctx, 10, func(_ context.Context, _ string, actual Payment) error {
					if actual.ID != created.ID || actual.Amount != money {
						return ErrReconciliation
					}
					return nil
				}); err != nil || count != 1 {
					t.Fatalf("acknowledge checkout outcome: count=%d err=%v", count, err)
				}
				got := probe(args)
				if len(got) != sha256.Size*2 || probe(args) != got {
					t.Fatal("exact checkout proof was missing or unstable")
				}
				for index, wrong := range map[int]any{0: uuid.NewString(), 2: uuid.NewString(), 3: uuid.NewString(), 4: clientKey + "-wrong",
					5: uuid.NewString(), 6: MethodWallet, 7: amount + 1, 8: "USD", 9: expires.Add(time.Second), 10: now.Add(-time.Second)} {
					input := append([]any{}, args...)
					input[index] = wrong
					if probe(input) != "" {
						t.Fatalf("mismatched or retained argument %d supplied a proof", index)
					}
				}
				if _, err := bookingOwner.Exec(ctx, checkoutProof, args...); err == nil {
					t.Fatal("unrelated owner gained checkout proof access")
				}
				if _, err := commerceOwner.Exec(ctx, `SELECT * FROM payment.hosted_capture_evidence`); err == nil {
					t.Fatal("Commerce owner gained raw evidence access")
				}
				providerReversed.Store(true)
				defer providerReversed.Store(false)
				if _, err := service.ReconcileWithProvider(ctx, scope, created.ID); err != ErrReconciliation || probe(args) != "" {
					t.Fatalf("recorded provider reversal or refund did not block proof: %v", err)
				}
			})
		}
	})
	if _, err := paymentPool.Exec(ctx, `SELECT * FROM payment.hosted_capture_evidence`); err == nil {
		t.Fatal("transaction runtime gained raw evidence access")
	}
	down, err := os.ReadFile(migrationRoot + "/payment/000016_hosted_capture_evidence.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, string(down)); err == nil || !strings.Contains(err.Error(), "hosted capture evidence must be retained") {
		t.Fatalf("rollback could remove captured evidence: %v", err)
	}
}
