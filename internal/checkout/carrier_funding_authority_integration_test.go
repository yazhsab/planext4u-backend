//go:build integration

package checkout

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/carrier"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/vendorqueue"
)

var carrierFundingMigrations = []struct{ owner, name string }{
	{"commerce", "000027_carrier_checkout_funding"},
	{"payment", "000022_carrier_checkout_tender"},
	{"ordering", "000029_carrier_checkout_funding"},
	{"fulfillment", "000040_carrier_checkout_funding"},
	{"wallet", "000016_carrier_catalog_cash_debit"},
}

func TestPostgresCarrierFundingDowngradeWaitsForInFlightBinding(t *testing.T) {
	testGovernedCarrierCheckout(t, "CARRIER_FUNDING_DOWN_RACE_DATABASE_TEST_URL", 400, 8000, true, carrierCheckoutTestOptions{rollbackRace: true})
}

func testCarrierFundingDownWaitsForBinding(t *testing.T, ctx context.Context, root *pgxpool.Pool,
	service *vendorqueue.CarrierBindingService, scope vendorqueue.Scope, request vendorqueue.CarrierBindingRequest) {
	t.Helper()
	gate := time.Now().UnixNano() & 0x7fffffff
	fixture := fmt.Sprintf(`CREATE FUNCTION fulfillment.pause_carrier_binding_fixture() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN PERFORM pg_advisory_xact_lock_shared(%d::bigint); RETURN NEW; END $$;
		CREATE TRIGGER carrier_binding_pause_fixture BEFORE INSERT ON fulfillment.carrier_product_bindings
		FOR EACH ROW EXECUTE FUNCTION fulfillment.pause_carrier_binding_fixture();`, gate)
	if _, err := root.Exec(ctx, fixture); err != nil {
		t.Fatal(err)
	}
	defer root.Exec(ctx, `DROP TRIGGER carrier_binding_pause_fixture ON fulfillment.carrier_product_bindings; DROP FUNCTION fulfillment.pause_carrier_binding_fixture()`)
	barrier, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer barrier.Rollback(ctx)
	if _, err := barrier.Exec(ctx, `SELECT pg_advisory_xact_lock($1::bigint)`, gate); err != nil {
		t.Fatal(err)
	}
	type bindResult struct {
		value carrier.Status
		err   error
	}
	bound := make(chan bindResult, 1)
	go func() {
		value, err := service.BindApprovedCarrier(ctx, scope, request)
		bound <- bindResult{value, err}
	}()
	wait := func(query string, args ...any) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			var blocked bool
			if err := root.QueryRow(ctx, query, args...).Scan(&blocked); err != nil {
				t.Fatal(err)
			}
			if blocked {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("owned concurrency fixture did not reach its database lock")
	}
	wait(`SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND classid=0 AND objid=$1 AND NOT granted)`, gate)
	raw, err := os.ReadFile("../../migrations/wallet/000016_carrier_catalog_cash_debit.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	down := make(chan error, 1)
	downPID := make(chan uint32, 1)
	go func() {
		tx, err := root.Begin(ctx)
		if err != nil {
			down <- err
			return
		}
		defer tx.Rollback(ctx)
		downPID <- tx.Conn().PgConn().PID()
		_, err = tx.Exec(ctx, string(raw))
		down <- err
	}()
	pid := <-downPID
	deadline := time.Now().Add(5 * time.Second)
	blocked := false
loop:
	for time.Now().Before(deadline) {
		select {
		case err := <-down:
			t.Errorf("downgrade passed an in-flight binding's history check: %v", err)
			break loop
		default:
		}
		if err := root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE pid=$1 AND locktype='advisory' AND NOT granted)`, pid).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := barrier.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	result := <-bound
	if result.err != nil || result.value.BindingID == "" {
		t.Fatalf("original binding did not commit after its barrier: %v", result.err)
	}
	if !blocked {
		t.Error("downgrade did not wait for the entire financial binding transaction")
		return
	}
	if err := <-down; err == nil || !strings.Contains(err.Error(), "roll-forward repair") {
		t.Fatalf("downgrade discarded newly committed funding history: %v", err)
	}
}

func carrierFundingMigrationRoundtrip(t *testing.T, ctx context.Context, root *pgxpool.Pool) {
	t.Helper()
	tx, err := root.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	apply := func(owner, name, direction string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join("../../migrations", owner, name+"."+direction+".sql"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, string(raw)); err != nil {
			t.Fatalf("%s %s: %v", name, direction, err)
		}
	}
	for index := len(carrierFundingMigrations) - 1; index >= 0; index-- {
		spec := carrierFundingMigrations[index]
		apply(spec.owner, spec.name, "down")
	}
	for _, spec := range carrierFundingMigrations {
		apply(spec.owner, spec.name, "up")
	}
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE planext4u_fulfillment_runtime`); err != nil {
		t.Fatal(err)
	}
	var ready bool
	if err := tx.QueryRow(ctx, `SELECT fulfillment.carrier_checkout_funding_ready()`).Scan(&ready); err != nil || !ready {
		t.Fatalf("restored funding cohort is not ready: %v", err)
	}
}

func TestPostgresCarrierFundingReadinessRequiresEveryOwnerGrantAndSafeRollback(t *testing.T) {
	const key = "CARRIER_FUNDING_READINESS_DATABASE_TEST_URL"
	if raw := os.Getenv(key); raw != "" {
		target, err := url.Parse(raw)
		if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") || !strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("carrier funding readiness requires a disposable loopback database")
		}
	}
	ctx, root := integrationfixture.Database(t, key)
	carrierFundingMigrationRoundtrip(t, ctx, root)
	transaction := integrationfixture.RuntimePool(t, ctx, root, "planext4u_transaction_runtime")
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	binder, err := carrier.NewBinder(carrier.BinderConfig{Enabled: true, RequireCheckoutFunding: true,
		Generations: []carrier.ProviderGeneration{{AuthorityID: "synthetic-funding-readiness", GenerationID: uuid.NewString(),
			TenantID: uuid.NewString(), Country: "IN"}}}, transaction)
	if err != nil {
		t.Fatal(err)
	}
	executor, err := adminops.NewPostgresDomainExecutor(admin, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	operations, err := adminops.NewPostgresService(admin, time.Now, executor)
	if err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		if err := binder.Ready(ctx); (err == nil) != want {
			t.Fatalf("binding readiness=%v expected %t", err, want)
		}
		if err := operations.CarrierConsignmentApprovalsReady(ctx); (err == nil) != want {
			t.Fatalf("approval readiness=%v expected %t", err, want)
		}
	}
	check(true)
	for _, grant := range []struct{ object, privilege, grantee string }{
		{"FUNCTION commerce.verify_carrier_checkout_funding(uuid,text,uuid,uuid,jsonb)", "EXECUTE", "planext4u_ordering_owner"},
		{"FUNCTION wallet.verify_carrier_catalog_cash_debit(uuid,text,uuid,uuid,text,uuid,uuid,bigint,text,timestamptz,timestamptz)", "EXECUTE", "planext4u_commerce_owner"},
		{"FUNCTION payment.verify_carrier_checkout_payment(uuid,text,uuid,uuid,text,uuid,text,bigint,text,timestamptz)", "EXECUTE", "planext4u_commerce_owner"},
		{"TABLE payment.cash_wallet_funding_facts", "SELECT", "planext4u_wallet_owner"},
		{"TABLE payment.hosted_initialization_authority", "SELECT", "planext4u_wallet_owner"},
	} {
		func() {
			if _, err := root.Exec(ctx, "REVOKE "+grant.privilege+" ON "+grant.object+" FROM "+grant.grantee); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if _, err := root.Exec(ctx, "GRANT "+grant.privilege+" ON "+grant.object+" TO "+grant.grantee); err != nil {
					t.Fatal(err)
				}
			}()
			check(false)
		}()
		check(true)
	}
	// The Fulfillment-owner grant is needed by binding, while Admin's own
	// source-owner checks remain independently available.
	if _, err := root.Exec(ctx, `REVOKE EXECUTE ON FUNCTION ordering.verify_carrier_product_funding(uuid,text,uuid,uuid,uuid,text,text,bigint,text) FROM planext4u_fulfillment_owner`); err != nil {
		t.Fatal(err)
	}
	defer root.Exec(ctx, `GRANT EXECUTE ON FUNCTION ordering.verify_carrier_product_funding(uuid,text,uuid,uuid,uuid,text,text,bigint,text) TO planext4u_fulfillment_owner`)
	if binder.Ready(ctx) == nil || operations.CarrierConsignmentApprovalsReady(ctx) != nil {
		t.Fatal("binding and approval owner permissions were conflated")
	}
}
