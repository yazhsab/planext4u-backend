//go:build integration

package checkout

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/inventory"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

func TestPostgresCheckoutPaymentRestoreRehearsal(t *testing.T) {
	raw := os.Getenv("P4U_RESTORE_REHEARSAL_DATABASE_URL")
	if raw == "" {
		t.Skip("P4U_RESTORE_REHEARSAL_DATABASE_URL is not set")
	}
	maintenanceURL, err := localRestoreURL(raw)
	if err != nil {
		t.Fatal(err)
	}
	runCheckoutPaymentRestoreRehearsal(t, maintenanceURL, nil, nil)
}

func runCheckoutPaymentRestoreRehearsal(t *testing.T, maintenanceURL *url.URL, pitr *paymentPITR, failover *paymentStreamingFailover) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	maintenance, err := pgxpool.New(ctx, maintenanceURL.String())
	if err != nil {
		t.Fatal("cannot configure restore rehearsal maintenance connection")
	}
	t.Cleanup(maintenance.Close)
	var dedicated bool
	if err := maintenance.QueryRow(ctx, `SELECT NOT EXISTS (SELECT 1 FROM pg_database
		WHERE datname NOT IN ('postgres','template0','template1','planext4u_test'))`).Scan(&dedicated); err != nil || !dedicated {
		t.Fatalf("restore rehearsal requires a dedicated test cluster with no other application databases: %v", err)
	}
	run := strings.ReplaceAll(uuid.NewString(), "-", "")
	create := func(name string) url.URL {
		t.Helper()
		identifier := pgx.Identifier{name}.Sanitize()
		if _, err := maintenance.Exec(ctx, "CREATE DATABASE "+identifier+" TEMPLATE template0"); err != nil {
			t.Fatal("could not create disposable restore rehearsal database", err)
		}
		t.Cleanup(func() {
			if failover != nil && failover.primaryFenced {
				// The fenced cluster and its database are removed with the test directory.
				return
			}
			cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if _, err := maintenance.Exec(cleanup, "DROP DATABASE "+identifier+" WITH (FORCE)"); err != nil {
				t.Errorf("could not remove generated database %s: %v", name, err)
				return
			}
			t.Logf("removed generated database %s", name)
		})
		result := *maintenanceURL
		result.Path = "/" + name
		return result
	}
	sourceURL := create("p4u_restore_source_" + run)
	var targetURL url.URL
	if pitr == nil && failover == nil {
		targetURL = create("p4u_restore_target_" + run)
	}
	const sourceKey = "P4U_GENERATED_RESTORE_SOURCE_DATABASE_URL"
	t.Setenv(sourceKey, sourceURL.String())
	_, source := integrationfixture.Database(t, sourceKey)
	f := newPGPlaceFixture(t, source)
	offer := wallet.RefillOffer{ID: "restore-rehearsal-refill", Country: "IN", Points: 100, BonusPoints: 5,
		Price: wallet.Money{AmountMinor: 5000, Currency: "INR"}, PaymentMethods: []string{"RAZORPAY"}, ExpiresAfter: 10 * 24 * time.Hour}
	openServices := func(database *pgxpool.Pool, seed bool) (*Service, *payment.PostgresService, *wallet.PostgresService) {
		t.Helper()
		var program wallet.Program
		var secrets map[payment.Method][]byte
		var providers map[payment.Method]payment.ProviderInitializer
		if seed {
			program.RefillOffers = []wallet.RefillOffer{offer}
			secrets = map[payment.Method][]byte{payment.MethodRazorpay: f.secret}
			providers = map[payment.Method]payment.ProviderInitializer{payment.MethodRazorpay: f.provider}
		}
		payRuntime := integrationfixture.RuntimePool(t, ctx, database, "planext4u_payment_runtime")
		pointsRuntime := integrationfixture.RuntimePool(t, ctx, database, "planext4u_wallet_runtime")
		commerceRuntime := integrationfixture.RuntimePool(t, ctx, database, "planext4u_commerce_runtime")
		var denied *pgconn.PgError
		if err := payRuntime.QueryRow(ctx, `SELECT count(*) FROM wallet.ledger_entries`).Scan(new(int)); !errors.As(err, &denied) || denied.Code != "42501" {
			t.Fatalf("payment runtime can inspect foreign wallet ledger: %v", err)
		}
		payments, err := payment.NewPostgresService(payRuntime, f.clock, secrets, providers)
		if err != nil {
			t.Fatal(err)
		}
		points, err := wallet.NewPostgresService(pointsRuntime, f.clock, wallet.RewardPolicy{}, program)
		if err != nil {
			t.Fatal(err)
		}
		store, err := NewPostgresStore(commerceRuntime, f.clock)
		if err != nil {
			t.Fatal(err)
		}
		stock, err := inventory.NewPostgresService(integrationfixture.RuntimePool(t, ctx, database, "planext4u_inventory_runtime"), f.clock)
		if err != nil {
			t.Fatal(err)
		}
		orders, err := order.NewPostgresService(integrationfixture.RuntimePool(t, ctx, database, "planext4u_ordering_runtime"), f.clock)
		if err != nil {
			t.Fatal(err)
		}
		deps := f.service.deps
		deps.Inventory, deps.Orders, deps.Payment, deps.Wallet = stock, orders, payments, points
		checkout, err := NewPersistentService(deps, f.service.config, store, f.clock)
		if err != nil {
			t.Fatal(err)
		}
		for _, check := range []func(context.Context) error{payments.Ready, points.Ready, store.Ready} {
			if err := check(ctx); err != nil {
				t.Fatal(err)
			}
		}
		return checkout, payments, points
	}
	sourceCheckout, sourcePayments, sourcePoints := openServices(source, true)
	f.payments = sourcePayments
	initial, err := sourcePoints.Account(walletScope(f.scope))
	if err != nil || !wallet.Verify(initial) {
		t.Fatal("source fixture wallet cannot be verified", err)
	}
	if pitr != nil {
		pitr.backup(t, ctx, sourceURL)
	}
	if failover != nil {
		failover.startStandby(t, ctx, sourceURL, source)
	}
	capture := func(key string) payment.Payment {
		t.Helper()
		refill, replay, err := sourceCheckout.CreateWalletRefill(ctx, f.scope, key, offer.ID, payment.MethodRazorpay)
		if err != nil || replay {
			t.Fatalf("cannot create synthetic refill: replay=%t %v", replay, err)
		}
		f.capture(t, refill.Payment)
		return refill.Payment
	}
	credited := capture("restore-credit-before-ack")
	crashed, stopWorker := context.WithCancel(ctx)
	defer stopWorker()
	if n, err := sourcePayments.ProcessOutcomes(crashed, 1, func(attempt context.Context, key string, value payment.Payment) error {
		if value.ID != credited.ID || value.Status != payment.StatusCaptured {
			return errors.New("unexpected fixture payment outcome")
		}
		if err := sourceCheckout.ApplyProviderOutcome(attempt, key, value); err != nil {
			return err
		}
		// Commit the actual wallet effect, then stop before the outcome ACK can write.
		stopWorker()
		return nil
	}); n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("failed to reproduce committed credit with missing ACK: %d %v", n, err)
	}
	pending := capture("restore-capture-before-credit")
	creditKey := func(id string) string { return "wallet-refill-credit-" + id }
	original, found, err := sourcePoints.FindCreditByCommand(ctx, walletScope(f.scope), creditKey(credited.ID))
	if err != nil || !found || original.DeltaPoints != 105 || original.OriginalExpiryAt == nil || original.OriginalExpiryAt.Sub(original.CreatedAt) != offer.ExpiresAfter {
		t.Fatalf("source credit missing before backup: %t %v", found, err)
	}
	if _, found, err = sourcePoints.FindCreditByCommand(ctx, walletScope(f.scope), creditKey(pending.ID)); err != nil || found {
		t.Fatalf("source pending credit already exists: %t %v", found, err)
	}
	assertOutcome := func(pool *pgxpool.Pool, id string, ack, attempts int, leased bool) {
		t.Helper()
		var gen, gotAck, gotAttempts int
		var gotLease, scheduled bool
		if err := pool.QueryRow(ctx, `SELECT generation,acknowledged_generation,attempts,lease_token IS NOT NULL,next_attempt_at IS NOT NULL
			FROM payment.outcome_deliveries WHERE payment_id=$1`, id).Scan(&gen, &gotAck, &gotAttempts, &gotLease, &scheduled); err != nil ||
			gen != 1 || gotAck != ack || gotAttempts != attempts || gotLease != leased || scheduled != (ack == 0) {
			t.Fatalf("outcome generation=%d ack=%d attempts=%d leased=%t scheduled=%t: %v", gen, gotAck, gotAttempts, gotLease, scheduled, err)
		}
	}
	assertOutcome(source, credited.ID, 0, 1, true)
	assertOutcome(source, pending.ID, 0, 0, false)
	before := restoreSnapshot(t, ctx, source, f.scope.TenantID)
	sourceExpected, paymentCount := before, int64(2)
	var archivePath, excludedPayment string
	var dumpElapsed time.Duration
	if pitr == nil && failover == nil {
		archive, err := os.CreateTemp(t.TempDir(), "payments-*.dump")
		if err != nil {
			t.Fatal(err)
		}
		archivePath = archive.Name()
		if err = archive.Close(); err != nil {
			t.Fatal(err)
		}
		dumpStarted := time.Now()
		runRestoreTool(t, ctx, sourceURL, true, "pg_dump", "--format=custom", "--file="+archivePath, "--no-password")
		dumpElapsed = time.Since(dumpStarted)
	} else if pitr != nil {
		pitr.createBoundary(t, ctx, source)
		later := capture("restore-capture-after-boundary")
		excludedPayment, paymentCount = later.ID, 3
		assertOutcome(source, later.ID, 0, 0, false)
		sourceExpected = restoreSnapshot(t, ctx, source, f.scope.TenantID)
		pitr.archiveThroughLaterCommit(t, ctx, source)
	}
	restoreStarted := time.Now()
	switch {
	case pitr != nil:
		targetURL = pitr.recover(t, ctx, sourceURL)
	case failover != nil:
		targetURL = failover.promote(t, ctx, sourceURL, source)
	default:
		runRestoreTool(t, ctx, targetURL, false, "pg_restore", "--exit-on-error", "--single-transaction", "--dbname="+strings.TrimPrefix(targetURL.Path, "/"), "--no-password", archivePath)
	}
	restoreElapsed := time.Since(restoreStarted)
	target, err := pgxpool.New(ctx, targetURL.String())
	if err != nil {
		t.Fatal("cannot configure generated restore target")
	}
	t.Cleanup(target.Close)
	if pitr != nil {
		pitr.verifyBoundary(t, ctx, target)
	}
	if !bytes.Equal(restoreSnapshot(t, ctx, target, f.scope.TenantID), before) {
		t.Fatal("restored migration, captured payment, checkout, outbox or wallet state differs from the archive source")
	}
	resumedCheckout, resumedPayments, resumedPoints := openServices(target, false)
	if excludedPayment != "" {
		if _, err := resumedPayments.Get(paymentScope(f.scope), excludedPayment); !errors.Is(err, payment.ErrPaymentNotFound) {
			t.Fatalf("post-boundary capture unexpectedly exists after PITR: %v", err)
		}
	}
	drain := func(want payment.Payment) {
		t.Helper()
		if n, err := resumedPayments.ProcessOutcomes(ctx, 1, func(attempt context.Context, key string, value payment.Payment) error {
			if key != "payment-outcome-"+want.ID+"-1" || value.ID != want.ID || value.Status != payment.StatusCaptured || value.Amount != want.Amount {
				return errors.New("restored outcome identity or captured amount changed")
			}
			return resumedCheckout.ApplyProviderOutcome(attempt, key, value)
		}); n != 1 || err != nil {
			t.Fatalf("restored worker did not acknowledge one expected outcome: %d %v", n, err)
		}
	}
	// The unexpired restored lease must be respected while independent work proceeds.
	drain(pending)
	assertOutcome(target, credited.ID, 0, 1, true)
	assertOutcome(target, pending.ID, 1, 1, false)
	f.advance(3 * time.Minute)
	drain(credited)
	assertOutcome(target, credited.ID, 1, 2, false)
	if n, err := resumedPayments.ProcessOutcomes(ctx, 10, func(context.Context, string, payment.Payment) error {
		return errors.New("acknowledged restore outcome was redelivered")
	}); n != 0 || err != nil {
		t.Fatalf("restored queue is not drained: %d %v", n, err)
	}
	again, found, err := resumedPoints.FindCreditByCommand(ctx, walletScope(f.scope), creditKey(credited.ID))
	if err != nil || !found || again.ID != original.ID || again.OriginalExpiryAt == nil || !again.OriginalExpiryAt.Equal(*original.OriginalExpiryAt) {
		t.Fatalf("restored replay changed original credit or expiry: %t %v", found, err)
	}
	newCredit, found, err := resumedPoints.FindCreditByCommand(ctx, walletScope(f.scope), creditKey(pending.ID))
	if err != nil || !found || newCredit.DeltaPoints != 105 || newCredit.ID == original.ID || newCredit.OriginalExpiryAt == nil || newCredit.OriginalExpiryAt.Sub(newCredit.CreatedAt) != offer.ExpiresAfter {
		t.Fatalf("restored pending capture did not receive its original purchased terms: %t %v", found, err)
	}
	var credits int
	if err = target.QueryRow(ctx, `SELECT count(*) FROM wallet.ledger_entries WHERE tenant_id=$1 AND category='WALLET_REFILL'`, f.scope.TenantID).Scan(&credits); err != nil || credits != 2 {
		t.Fatalf("restored ledger contains %d refill credits: %v", credits, err)
	}
	account, err := resumedPoints.Account(walletScope(f.scope))
	if err != nil || account.Balance != initial.Balance+210 || !wallet.Verify(account) {
		t.Fatalf("restored wallet balance or ledger verification failed: %v", err)
	}
	if f.provider.initializations.Load() != paymentCount {
		t.Fatal("a synthetic payment was initialized again during recovery")
	}
	recoveryElapsed := time.Since(restoreStarted)
	if failover != nil {
		failover.assertPrimaryUnavailable(t, sourceURL)
		failover.logEvidence(t, restoreElapsed, recoveryElapsed)
		return
	}
	if !bytes.Equal(restoreSnapshot(t, ctx, source, f.scope.TenantID), sourceExpected) {
		t.Fatal("source changed after the snapshot")
	}
	if pitr != nil {
		pitr.logEvidence(t, restoreElapsed, recoveryElapsed)
		return
	}
	dump, err := os.Open(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	defer dump.Close()
	digest := sha256.New()
	archiveBytes, err := io.Copy(digest, dump)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("P4U_RESTORE_REHEARSAL archive_bytes=%d archive_sha256=%x snapshot_ms=%d restore_ms=%d restore_to_recovered_ms=%d recovered_outcomes=2 refill_credits=2 source_unchanged=true",
		archiveBytes, digest.Sum(nil), dumpElapsed.Milliseconds(), restoreElapsed.Milliseconds(), recoveryElapsed.Milliseconds())
}

func localRestoreURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") ||
		(parsed.Hostname() != "127.0.0.1" && parsed.Hostname() != "localhost") || parsed.User == nil || parsed.User.Username() == "" ||
		parsed.Path != "/planext4u_test" || parsed.Fragment != "" {
		return nil, errors.New("restore rehearsal requires a supported loopback maintenance database URL")
	}
	port := parsed.Port()
	if port == "" {
		port = "5432"
	} else {
		if value, err := strconv.ParseUint(port, 10, 16); err != nil || value == 0 {
			return nil, errors.New("restore rehearsal database port is invalid")
		}
	}
	query, err := url.ParseQuery(parsed.RawQuery)
	if err != nil || (len(query) != 0 && (len(query) != 1 || len(query["sslmode"]) != 1)) {
		return nil, errors.New("restore rehearsal database permits only an sslmode option")
	}
	switch query.Get("sslmode") {
	case "":
		if len(query) != 0 {
			return nil, errors.New("restore rehearsal sslmode cannot be empty")
		}
		query.Set("sslmode", "prefer")
	case "disable", "allow", "prefer", "require", "verify-ca", "verify-full":
	default:
		return nil, errors.New("restore rehearsal sslmode is invalid")
	}
	parsed.Host = net.JoinHostPort(parsed.Hostname(), port)
	parsed.RawQuery = query.Encode()
	return parsed, nil
}

func TestLocalRestoreURLRejectsUnsafeTargets(t *testing.T) {
	for _, raw := range []string{
		"postgres://fixture@db.example/planext4u_test", "postgres://fixture@localhost/planext4u_production",
		"postgres://fixture@localhost/planext4u_local",
		"postgres://fixture@localhost/planext4u_test?hostaddr=203.0.113.5",
		"postgres://fixture@localhost/planext4u_test?sslmode=disable&sslmode=require",
		"postgres://fixture@localhost:65536/planext4u_test", "postgres://fixture@localhost:000/planext4u_test",
	} {
		if _, err := localRestoreURL(raw); err == nil {
			t.Fatalf("unsafe restore destination accepted: %s", raw)
		}
	}
	parsed, err := localRestoreURL("postgres://fixture@localhost/planext4u_test")
	if err != nil || parsed.Port() != "5432" || parsed.Query().Get("sslmode") != "prefer" {
		t.Fatalf("local defaults were not pinned: %v %v", parsed, err)
	}
}

func runRestoreTool(t *testing.T, ctx context.Context, database url.URL, readOnly bool, tool string, args ...string) {
	t.Helper()
	command := exec.CommandContext(ctx, tool, args...)
	for _, item := range os.Environ() {
		if !strings.HasPrefix(item, "PG") {
			command.Env = append(command.Env, item)
		}
	}
	password, _ := database.User.Password()
	command.Env = append(command.Env, "PGHOST="+database.Hostname(), "PGPORT="+database.Port(), "PGUSER="+database.User.Username(),
		"PGPASSWORD="+password, "PGDATABASE="+strings.TrimPrefix(database.Path, "/"), "PGSSLMODE="+database.Query().Get("sslmode"), "PGCONNECT_TIMEOUT=5")
	if readOnly {
		command.Env = append(command.Env, "PGOPTIONS=-c default_transaction_read_only=on")
	}
	output, err := command.CombinedOutput()
	if err != nil {
		detail := string(output)
		if password != "" {
			detail = strings.ReplaceAll(detail, password, "<database password>")
		}
		t.Fatalf("%s failed: %v %s", tool, err, detail)
	}
}

func restoreSnapshot(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tenant string) []byte {
	t.Helper()
	read, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer read.Rollback(ctx)
	var snapshot []byte
	if err := read.QueryRow(ctx, `SELECT jsonb_build_object(
		'migrations',(SELECT jsonb_agg(to_jsonb(m) ORDER BY service,version) FROM platform_migrations.applied m),
		'payments',(SELECT jsonb_agg(to_jsonb(p) ORDER BY id) FROM payment.payments p WHERE tenant_id=$1),
		'outcomes',(SELECT jsonb_agg(to_jsonb(o) ORDER BY payment_id) FROM payment.outcome_deliveries o WHERE tenant_id=$1),
		'processes',(SELECT jsonb_agg(to_jsonb(c) ORDER BY payment_id) FROM commerce.checkout_processes c WHERE tenant_id=$1),
		'intents',(SELECT jsonb_agg(to_jsonb(r) ORDER BY id) FROM commerce.wallet_refill_intents r WHERE tenant_id=$1),
		'credits',(SELECT jsonb_agg(to_jsonb(w) ORDER BY id) FROM wallet.ledger_entries w WHERE tenant_id=$1),
		'accounts',(SELECT jsonb_agg(to_jsonb(a) ORDER BY country,customer_identity_id) FROM wallet.accounts a WHERE tenant_id=$1)
	)`, tenant).Scan(&snapshot); err != nil {
		t.Fatal(fmt.Errorf("read restore verification snapshot: %w", err))
	}
	return snapshot
}
