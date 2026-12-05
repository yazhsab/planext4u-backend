//go:build integration

package adgeography

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
	"github.com/yazhsab/planext4u-backend/internal/adreconciliation"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

func TestPostgresAdvertisingGeographicRevenue(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "ADVERTISING_GEOGRAPHY_DATABASE_TEST_URL")
	base := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	config := base.Config()
	config.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	now := time.Now().UTC().Truncate(time.Microsecond)
	tenant, requester, approver := uuid.NewString(), uuid.NewString(), uuid.NewString()
	cash := &cashFixture{now: now, adjustmentReference: "adjustment-1", debitAmount: 2000}
	cashService := adreconciliation.NewService(pool, cash)
	cashRequest := adreconciliation.ApplyRequest{ChangeID: changeID("original"), TenantID: tenant, CountryCode: "IN", RequestedBy: requester, ApprovedBy: approver, Reason: "Independent synthetic cash evidence", Provider: "ADMOB", PublisherID: "publisher-geo", SettlementAccountID: "bank-alias", RemittanceReference: "remittance-original", BankMovementReference: "bank-credit-original"}
	cashGuard := func(context.Context, pgx.Tx) error { return nil }
	original, err := cashService.Apply(ctx, cashRequest, cashGuard, cashGuard)
	if err != nil {
		t.Fatal(err)
	}
	rawCash := func() string {
		t.Helper()
		var raw string
		if err := root.QueryRow(ctx, `SELECT to_jsonb(c)::text FROM configuration.advertising_cash_receipts c WHERE change_id=$1`, original.ChangeID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	protected := rawCash()
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	all, err := migrations.Discover(migrationRoot)
	if err != nil {
		t.Fatal(err)
	}
	var migration migrations.Migration
	var history migrations.Migration
	var netting migrations.Migration
	var later []migrations.Migration
	for _, m := range all {
		if m.Service == "configuration" && m.Version == 25 {
			migration = m
		}
		if m.Service == "configuration" && m.Version == 26 && m.Name == "advertising_geographic_history_reader" {
			history = m
		}
		if m.Service == "configuration" && m.Version == 28 {
			netting = m
		}
		if m.Service == "configuration" && m.Version > 28 {
			later = append(later, m)
		}
	}
	if migration.Name != "advertising_geographic_revenue" {
		t.Fatal("geographic migration missing")
	}
	t.Run("unused-migration-roundtrip-preserves-cash", func(t *testing.T) {
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		for i := len(later) - 1; i >= 0; i-- {
			if _, err := tx.Exec(ctx, later[i].Down); err != nil {
				t.Fatal(err)
			}
		}
		if netting.Name != "" {
			if _, err = tx.Exec(ctx, netting.Down); err != nil {
				t.Fatal(err)
			}
		}
		if history.Name != "" {
			if _, err = tx.Exec(ctx, history.Down); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = tx.Exec(ctx, migration.Down); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, migration.Up); err != nil {
			t.Fatal(err)
		}
		if history.Name != "" {
			if _, err = tx.Exec(ctx, history.Up); err != nil {
				t.Fatal(err)
			}
		}
		if netting.Name != "" {
			if _, err = tx.Exec(ctx, netting.Up); err != nil {
				t.Fatal(err)
			}
		}
		for _, m := range later {
			if _, err := tx.Exec(ctx, m.Up); err != nil {
				t.Fatal(err)
			}
		}
		if err = tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if rawCash() != protected {
			t.Fatal("migration rewrote collected cash")
		}
	})
	reader := &geographicFixture{proof: adcashevidence.GeographicClaims{
		Scope:       adcashevidence.Scope{TenantID: tenant, CountryCode: "IN", Provider: original.Provider, PublisherID: original.PublisherID, SettlementAccountID: original.SettlementAccountID},
		AuthorityID: "geographic-source", Reference: "geographic-1", Basis: "VERIFIED_GEOGRAPHIC_REVENUE", BasisReference: "accounted-geographic-revenue-1", Currency: "INR",
		Original: adcashevidence.CashSource{RemittanceAuthorityID: original.RemittanceAuthorityID, RemittanceReference: original.RemittanceReference,
			BankAuthorityID: original.BankAuthorityID, BankMovementReference: original.BankMovementReference, AmountMinor: original.AmountMinor},
		Lines:          []adcashevidence.GeographicLine{{PostalCode: "600001", AmountMinor: 6000}, {PostalCode: "600002", AmountMinor: 4000}},
		NetAmountMinor: 10000, FinalizedAt: now.Add(-time.Minute),
	}, onRead: func() {
		check, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := pool.Ping(check); err != nil {
			t.Error("remote verification held the one runtime connection", err)
		}
	}}
	provider := signedGeographicFixture(t, reader)
	service, err := NewService(pool, provider, "geographic-source")
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Ready(ctx); err != nil {
		t.Fatal("restricted ready", err)
	}
	t.Run("readiness-rejects-missing-and-excessive-privileges", func(t *testing.T) {
		for _, pair := range [][2]string{
			{`REVOKE EXECUTE ON FUNCTION configuration.advertising_cash_netting_facts(uuid,text,text) FROM planext4u_admin_runtime`, `GRANT EXECUTE ON FUNCTION configuration.advertising_cash_netting_facts(uuid,text,text) TO planext4u_admin_runtime`},
			{`REVOKE INSERT ON configuration.advertising_geographic_allocations FROM planext4u_admin_runtime`, `GRANT INSERT ON configuration.advertising_geographic_allocations TO planext4u_admin_runtime`},
			{`GRANT TRUNCATE ON configuration.advertising_geographic_heads TO planext4u_admin_runtime`, `REVOKE TRUNCATE ON configuration.advertising_geographic_heads FROM planext4u_admin_runtime`},
			{`ALTER TABLE configuration.advertising_geographic_allocations DISABLE TRIGGER advertising_geographic_allocation_validate`, `ALTER TABLE configuration.advertising_geographic_allocations ENABLE TRIGGER advertising_geographic_allocation_validate`},
		} {
			if _, err := root.Exec(ctx, pair[0]); err != nil {
				t.Fatal(err)
			}
			probe := service.Ready(ctx)
			if _, err := root.Exec(ctx, pair[1]); err != nil {
				t.Fatal(err)
			}
			if !errors.Is(probe, ErrForbidden) {
				t.Fatal("unsafe schema was ready", probe)
			}
		}
		if err := service.Ready(ctx); err != nil {
			t.Fatal(err)
		}
	})
	{
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		claims := adcashevidence.GeographicAllocation{GeographicClaims: reader.proof}.CanonicalClaims()
		raw, _ := json.Marshal(claims)
		_, err = tx.Exec(ctx, `INSERT INTO configuration.advertising_geographic_allocations(change_id,original_change_id,tenant_id,country_code,revision,requested_by,approved_by,request_sha256,authority_id,reference,evidence_sha256,claims) VALUES($1,$2,$3,'IN',1,$4,$5,$6,'geographic-source','geographic-1',$6,$7)`, changeID("schema-probe"), original.ChangeID, tenant, requester, approver, strings.Repeat("a", 64), raw)
		_ = tx.Rollback(ctx)
		if err != nil {
			var failure *pgconn.PgError
			if errors.As(err, &failure) {
				t.Fatalf("canonical schema probe: %s %s", failure.ConstraintName, failure.Message)
			}
			t.Fatal(err)
		}
	}
	request := Request{TenantID: tenant, Country: "IN", ChangeID: changeID("geographic-1"), OriginalChangeID: original.ChangeID,
		RequestedBy: requester, ApprovedBy: approver, Reason: "Independent geographic revenue review", AuthorityID: "geographic-source", Reference: "geographic-1"}
	var allowed atomic.Bool
	allowed.Store(true)
	guard := func(context.Context, pgx.Tx) error {
		if !allowed.Load() {
			return ErrForbidden
		}
		return nil
	}
	finalize := func(ctx context.Context, tx pgx.Tx) error { _, err := tx.Exec(ctx, `SELECT 1`); return err }
	t.Run("unattributed-cash-is-visible-and-ineligible", func(t *testing.T) {
		var eligible bool
		var amount int64
		var postal string
		if err := pool.QueryRow(ctx, `SELECT eligible,revenue_minor,postal_code FROM configuration.advertising_geographic_revenue_sources WHERE tenant_id=$1`, tenant).Scan(&eligible, &amount, &postal); err != nil || eligible || amount != 10000 || postal != "" {
			t.Fatal("unattributed cash became profit", eligible, amount, postal, err)
		}
	})
	t.Run("missing-current-guard-denied", func(t *testing.T) {
		if _, err := service.Apply(ctx, request, nil, finalize); !errors.Is(err, ErrForbidden) {
			t.Fatal(err)
		}
		allowed.Store(false)
		defer allowed.Store(true)
		if _, err := service.Apply(ctx, request, guard, finalize); !errors.Is(err, ErrForbidden) {
			t.Fatal(err)
		}
	})
	t.Run("foreign-scope-and-stale-revision-never-contact-source", func(t *testing.T) {
		before := reader.calls.Load()
		other := request
		other.TenantID = uuid.NewString()
		if _, err := service.Apply(ctx, other, guard, finalize); !errors.Is(err, ErrEvidence) {
			t.Fatal(err)
		}
		other = request
		other.ExpectedRevision = 1
		if _, err := service.Apply(ctx, other, guard, finalize); !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
		if reader.calls.Load() != before {
			t.Fatal("invalid source reached the provider")
		}
	})
	t.Run("finalization-failure-rolls-back-attribution-and-head", func(t *testing.T) {
		failure := errors.New("synthetic approval transaction failed")
		if _, err := service.Apply(ctx, request, guard, func(context.Context, pgx.Tx) error { return failure }); !errors.Is(err, failure) {
			t.Fatal(err)
		}
		var count int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM configuration.advertising_geographic_allocations`).Scan(&count); err != nil || count != 0 {
			t.Fatal(count, err)
		}
	})
	t.Run("authority-rechecked-after-provider-read", func(t *testing.T) {
		originalRead := reader.onRead
		reader.onRead = func() { originalRead(); allowed.Store(false) }
		_, err := service.Apply(ctx, request, guard, finalize)
		reader.onRead = originalRead
		allowed.Store(true)
		if !errors.Is(err, ErrForbidden) {
			t.Fatal(err)
		}
	})
	t.Run("concurrent-exact-retry-has-one-committed-allocation", func(t *testing.T) {
		var wait sync.WaitGroup
		results := make(chan error, 2)
		for range 2 {
			wait.Add(1)
			go func() { defer wait.Done(); _, err := service.Apply(ctx, request, guard, finalize); results <- err }()
		}
		wait.Wait()
		close(results)
		for err := range results {
			if err != nil {
				t.Fatal(err)
			}
		}
		var count int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM configuration.advertising_geographic_allocations`).Scan(&count); err != nil || count != 1 {
			t.Fatal(count, err)
		}
	})
	t.Run("outage-replay-and-changed-command-fence", func(t *testing.T) {
		reader.offline.Store(true)
		defer reader.offline.Store(false)
		got, err := service.Apply(ctx, request, guard, finalize)
		if err != nil || got.Revision != 1 || got.NetAmountMinor != 10000 {
			t.Fatal(got, err)
		}
		changed := request
		changed.Reason = "A different reviewed reason"
		if _, err := service.Apply(ctx, changed, guard, finalize); !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
	})
	var identityBefore string
	if err := pool.QueryRow(ctx, `SELECT jsonb_agg(jsonb_build_array(id,postal_code) ORDER BY postal_code)::text FROM configuration.advertising_geographic_revenue_sources WHERE tenant_id=$1`, tenant).Scan(&identityBefore); err != nil {
		t.Fatal(err)
	}
	t.Run("approved-revenue-conserves-cash-and-protects-storage", func(t *testing.T) {
		var sum int64
		var all bool
		var count int
		if err := pool.QueryRow(ctx, `SELECT sum(revenue_minor)::bigint,bool_and(eligible),count(*) FROM configuration.advertising_geographic_revenue_sources WHERE tenant_id=$1`, tenant).Scan(&sum, &all, &count); err != nil || sum != 10000 || !all || count != 2 {
			t.Fatal(sum, all, count, err)
		}
		for _, table := range []string{"advertising_geographic_roots", "advertising_geographic_heads", "advertising_geographic_line_identities"} {
			if _, err := pool.Exec(ctx, `DELETE FROM configuration.`+table); err == nil {
				t.Fatal("runtime can delete private authority", table)
			}
		}
		if _, err := pool.Exec(ctx, `UPDATE configuration.advertising_geographic_allocations SET revision=revision+1`); err == nil {
			t.Fatal("runtime rewrote geography")
		}
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, migration.Down); err == nil {
			t.Fatal("rollback erased approved source evidence")
		}
	})
	t.Run("settled-debit-invalidates-every-old-revenue-line", func(t *testing.T) {
		req := cashRequest
		req.ChangeID = changeID("debit-1")
		req.RemittanceReference = "adjustment-1"
		req.BankMovementReference = "bank-debit-1"
		// Pause the debit after its balance update. Geography must wait on the
		// shared franchise fence before reading that balance, rather than
		// acquiring the locks in the reverse order and deadlocking.
		_, err := root.Exec(ctx, `SET ROLE planext4u_configuration_owner;
          CREATE FUNCTION configuration.test_adgeo_debit_pause() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
          BEGIN PERFORM pg_advisory_xact_lock(hashtextextended('test-adgeo-debit-pause',0)); RETURN NULL; END $$;
          CREATE TRIGGER advertising_cash_f_debit_test_pause AFTER INSERT ON configuration.advertising_cash_adjustments FOR EACH ROW EXECUTE FUNCTION configuration.test_adgeo_debit_pause();
          RESET ROLE;`)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, err := root.Exec(context.Background(), `DROP TRIGGER advertising_cash_f_debit_test_pause ON configuration.advertising_cash_adjustments; DROP FUNCTION configuration.test_adgeo_debit_pause()`)
			if err != nil {
				t.Error(err)
			}
		})
		pause, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer pause.Rollback(ctx)
		if _, err := pause.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('test-adgeo-debit-pause',0))`); err != nil {
			t.Fatal(err)
		}
		waitBlocked := func(want int) {
			t.Helper()
			deadline := time.Now().Add(3 * time.Second)
			for {
				var count int
				if err := root.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event='advisory'`).Scan(&count); err != nil {
					t.Fatal(err)
				}
				if count >= want {
					return
				}
				if time.Now().After(deadline) {
					t.Fatal("expected database lock wait", want, count)
				}
				time.Sleep(5 * time.Millisecond)
			}
		}
		debitResult := make(chan error, 1)
		parallelCash := adreconciliation.NewService(base, cash)
		go func() {
			_, err := parallelCash.ApplyAdjustment(ctx, adreconciliation.ApplyAdjustmentRequest{ApplyRequest: req, OriginalChangeID: original.ChangeID}, cashGuard, cashGuard)
			debitResult <- err
		}()
		waitBlocked(1)
		oldProof := request
		oldProof.ChangeID = changeID("stale-geography-during-debit")
		oldProof.ExpectedRevision = 1
		geoResult := make(chan error, 1)
		go func() { _, err := service.Apply(ctx, oldProof, guard, finalize); geoResult <- err }()
		waitBlocked(2)
		if err := pause.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-debitResult; err != nil {
			t.Fatal(err)
		}
		if err := <-geoResult; !errors.Is(err, ErrEvidence) {
			t.Fatal("concurrent stale cash proof was accepted or deadlocked", err)
		}
		var eligible bool
		if err := pool.QueryRow(ctx, `SELECT bool_or(eligible) FROM configuration.advertising_geographic_revenue_sources WHERE tenant_id=$1`, tenant).Scan(&eligible); err != nil || eligible {
			t.Fatal("changed cash remained payable", err)
		}
		if rawCash() != protected {
			t.Fatal("debit overwrote original cash")
		}
	})
	t.Run("reapproval-matches-all-debits-and-preserves-source-identities", func(t *testing.T) {
		reader.proof.Reference = "geographic-2"
		reader.proof.NetAmountMinor = 8000
		reader.proof.Adjustments = []adcashevidence.CashSource{{RemittanceAuthorityID: original.RemittanceAuthorityID, RemittanceReference: "adjustment-1", BankAuthorityID: original.BankAuthorityID, BankMovementReference: "bank-debit-1", AmountMinor: 2000}}
		reader.proof.Lines = []adcashevidence.GeographicLine{{PostalCode: "600001", AmountMinor: 5000}, {PostalCode: "600002", AmountMinor: 3000}}
		req := request
		req.ChangeID = changeID("geographic-2")
		req.Reference = "geographic-2"
		req.ExpectedRevision = 1
		result, err := service.Apply(ctx, req, guard, finalize)
		if err != nil || result.Revision != 2 || result.NetAmountMinor != 8000 {
			t.Fatal(result, err)
		}
		var identities string
		if err := pool.QueryRow(ctx, `SELECT jsonb_agg(jsonb_build_array(id,postal_code) ORDER BY postal_code)::text FROM configuration.advertising_geographic_revenue_sources WHERE tenant_id=$1`, tenant).Scan(&identities); err != nil || identities != identityBefore {
			t.Fatal("reapproval changed source identities", identities, err)
		}
		var eligible bool
		if err := pool.QueryRow(ctx, `SELECT bool_and(eligible) FROM configuration.advertising_geographic_revenue_sources WHERE tenant_id=$1`, tenant).Scan(&eligible); err != nil || !eligible {
			t.Fatal(err)
		}
	})
	t.Run("zero-line-required-when-postal-revenue-is-removed", func(t *testing.T) {
		reader.proof.Reference = "geographic-3"
		reader.proof.Lines = []adcashevidence.GeographicLine{{PostalCode: "600001", AmountMinor: 8000}}
		req := request
		req.ChangeID = changeID("geographic-3")
		req.Reference = "geographic-3"
		req.ExpectedRevision = 2
		if _, err := service.Apply(ctx, req, guard, finalize); !errors.Is(err, ErrEvidence) {
			t.Fatal("removed prior postal identity", err)
		}
		reader.proof.Lines = append(reader.proof.Lines, adcashevidence.GeographicLine{PostalCode: "600002", AmountMinor: 0})
		if _, err := service.Apply(ctx, req, guard, finalize); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("national-attribution-keeps-one-hundred-thousand-postal-sources-pageable", func(t *testing.T) {
		reader.proof.Reference = "geographic-national"
		reader.proof.Lines = []adcashevidence.GeographicLine{{PostalCode: "600001", AmountMinor: 8000}, {PostalCode: "600002", AmountMinor: 0}}
		for i := 0; i < 99998; i++ {
			reader.proof.Lines = append(reader.proof.Lines, adcashevidence.GeographicLine{PostalCode: strconv.Itoa(100000 + i), AmountMinor: 0})
		}
		req := request
		req.ChangeID, req.Reference, req.ExpectedRevision = changeID("geographic-national"), reader.proof.Reference, 3
		started := time.Now()
		if _, err := service.Apply(ctx, req, guard, finalize); err != nil {
			t.Fatal("national signed allocation", err)
		}
		posted := time.Since(started)
		readOnly, err := NewReadService(pool)
		if err != nil {
			t.Fatal(err)
		}
		if err := readOnly.ReadyRead(ctx); err != nil {
			t.Fatal(err)
		}
		before := reader.calls.Load()
		reader.offline.Store(true)
		defer reader.offline.Store(false)
		status, history, err := readOnly.List(ctx, tenant, "IN", original.ChangeID, "", 2, guard)
		if err != nil || status.LineCount != 100000 || len(history) != 2 || history[0].LineCount != 100000 || !history[0].Current {
			t.Fatal("national allocation truncated", status, len(history), err)
		}
		started = time.Now()
		first, err := readOnly.Lines(ctx, tenant, "IN", original.ChangeID, req.ChangeID, "", 51, guard)
		if err != nil || len(first) != 51 || first[0].PostalCode != "100000" || first[50].PostalCode != "100050" {
			t.Fatal("wrong bounded national page", len(first), err)
		}
		pageTime := time.Since(started)
		last, err := readOnly.Lines(ctx, tenant, "IN", original.ChangeID, req.ChangeID, "199996", 51, guard)
		if err != nil || len(last) != 3 || last[0].PostalCode != "199997" || last[1].PostalCode != "600001" || last[1].AmountMinor != 8000 || last[2].PostalCode != "600002" {
			t.Fatal("national postal tail lost", last, err)
		}
		if reader.calls.Load() != before {
			t.Fatal("read-only history contacted the evidence provider")
		}
		t.Logf("national signed allocation %s; bounded first source page %s", posted, pageTime)
	})
}
func changeID(value string) string {
	v := sha256.Sum256([]byte(value))
	return "change-" + hex.EncodeToString(v[:])
}

type geographicFixture struct {
	proof   adcashevidence.GeographicClaims
	onRead  func()
	calls   atomic.Int32
	offline atomic.Bool
}

func (r *geographicFixture) ReadGeographicAllocation(_ context.Context, lookup adcashevidence.Lookup) (adcashevidence.GeographicAllocation, error) {
	r.calls.Add(1)
	if r.offline.Load() {
		return adcashevidence.GeographicAllocation{}, adcashevidence.ErrUnavailable
	}
	if r.onRead != nil {
		r.onRead()
	}
	claims := r.proof
	claims.Scope = lookup.Scope
	digest, err := adcashevidence.GeographicFingerprint(claims)
	return adcashevidence.GeographicAllocation{GeographicClaims: claims, ObservedAt: time.Now(), EvidenceSHA256: digest}, err
}

type cashFixture struct {
	now                 time.Time
	adjustmentReference string
	debitAmount         int64
}

func (r *cashFixture) ReadRemittance(_ context.Context, l adcashevidence.Lookup) (adcashevidence.Remittance, error) {
	return adcashevidence.Remittance{Scope: l.Scope, AuthorityID: "publisher-source", Reference: l.Reference, Currency: "INR", AmountMinor: 10000, FinalizedAt: r.now.Add(-time.Hour), ObservedAt: time.Now(), EvidenceSHA256: strings.Repeat("a", 64)}, nil
}
func (r *cashFixture) ReadBankMovement(_ context.Context, l adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
	return adcashevidence.BankMovement{Scope: l.Scope, AuthorityID: "bank-source", Reference: l.Reference, RemittanceAuthorityID: "publisher-source", RemittanceReference: "remittance-original", Currency: "INR", AmountMinor: 10000, SettledAt: r.now.Add(-30 * time.Minute), ObservedAt: time.Now(), EvidenceSHA256: strings.Repeat("b", 64)}, nil
}
func (r *cashFixture) ReadPublisherAdjustment(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.PublisherAdjustment, error) {
	v, _ := r.ReadRemittance(ctx, l)
	v.AmountMinor = r.debitAmount
	v.FinalizedAt = r.now.Add(-10 * time.Minute)
	return adcashevidence.PublisherAdjustment{Remittance: v, OriginalRemittanceReference: "remittance-original"}, nil
}
func (r *cashFixture) ReadBankDebit(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.BankDebit, error) {
	v, _ := r.ReadBankMovement(ctx, l)
	v.AmountMinor = r.debitAmount
	v.SettledAt = r.now.Add(-10 * time.Minute)
	v.RemittanceReference = r.adjustmentReference
	return adcashevidence.BankDebit{BankMovement: v, OriginalBankMovementReference: "bank-credit-original"}, nil
}

func signedGeographicFixture(t *testing.T, source *geographicFixture) *adcashevidence.GeographyClient {
	t.Helper()
	key := bytes.Repeat([]byte{0xc3}, 32)
	sign := func(purpose, binding string, body []byte) string {
		sum := sha256.Sum256(body)
		mac := hmac.New(sha256.New, key)
		_, _ = io.WriteString(mac, purpose+"\n"+binding+"\n"+hex.EncodeToString(sum[:]))
		return hex.EncodeToString(mac.Sum(nil))
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
		var request struct {
			adcashevidence.Lookup
			AuthorityID string `json:"authority_id"`
			Nonce       string `json:"nonce"`
			Issued      int64  `json:"issued_at_ms"`
			Deadline    int64  `json:"deadline_ms"`
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		proof := r.Header.Get("X-P4U-Ad-Cash-Proof")
		if err != nil || r.Method != "POST" || r.URL.Path != "/v1/advertising-cash/geographic-allocations/lookup" || decoder.Decode(&request) != nil || decoder.Decode(new(any)) != io.EOF ||
			proof != sign("p4u-advertising-cash-request-v1", "POST\n"+r.URL.Path+"\ngeographic-source", raw) || request.AuthorityID != "geographic-source" ||
			request.Scope != source.proof.Scope || request.Deadline <= time.Now().UnixMilli() || request.Deadline-request.Issued != 4000 || len(request.Nonce) != 32 {
			t.Error("invalid signed geographic fixture request")
			w.WriteHeader(403)
			return
		}
		reply, err := source.ReadGeographicAllocation(r.Context(), request.Lookup)
		status := 200
		var body []byte
		if err != nil {
			status = 503
		} else {
			body, _ = json.Marshal(struct {
				Status     string                          `json:"status"`
				ObservedAt time.Time                       `json:"observed_at"`
				Receipt    adcashevidence.GeographicClaims `json:"receipt"`
			}{"FINAL_GEOGRAPHIC_REVENUE_ALLOCATION", reply.ObservedAt, reply.CanonicalClaims()})
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-P4U-Ad-Cash-Proof", sign("p4u-advertising-cash-response-v1", proof+"\n"+strconv.Itoa(status), body))
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	client, err := adcashevidence.NewGeographyClient(adcashevidence.AuthorityConfig{BaseURL: server.URL, ID: "geographic-source", Key: key},
		adcashevidence.AuthorityConfig{BaseURL: "https://synthetic-publisher.example", ID: "publisher-source", Key: bytes.Repeat([]byte{0xa1}, 32)},
		adcashevidence.AuthorityConfig{BaseURL: "https://synthetic-bank.example", ID: "bank-source", Key: bytes.Repeat([]byte{0xb2}, 32)}, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.CloseIdleConnections)
	return client
}
