//go:build integration

package adreconciliation

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

func TestPostgresAdvertisingCashAdjustmentSQLInvariants(t *testing.T) {
	// Exercise the historical v21 removal before v25 adds owned geographic
	// projections over that ledger. Current cash/debit compatibility is also
	// tested on the complete schema by the geographic revenue authority gate.
	ctx, root := integrationfixture.DatabaseBeforeVersion(t, "ADVERTISING_CASH_ADJUSTMENTS_DATABASE_TEST_URL", "configuration", 25)
	runtime := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	owner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_configuration_owner")
	clock := time.Now().UTC().Truncate(time.Microsecond).Add(-24 * time.Hour)
	tenant, requester, approver := uuid.NewString(), uuid.NewString(), uuid.NewString()

	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	all, err := migrations.Discover(migrationRoot)
	if err != nil {
		t.Fatal(err)
	}
	var adjustmentMigration []migrations.Migration
	for _, item := range all {
		if item.Service == "configuration" && item.Version == 21 && item.Name == "advertising_cash_adjustments" {
			adjustmentMigration = append(adjustmentMigration, item)
		}
	}
	if len(adjustmentMigration) != 1 {
		t.Fatal("advertising cash adjustment migration missing")
	}
	connection, err := root.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Release()
	runner, err := migrations.NewRunner(connection.Conn())
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Down(ctx, adjustmentMigration, "configuration", 1); err != nil {
		t.Fatal("empty adjustment downgrade", err)
	}

	credit := func(amount int64) rawCashEntry {
		return rawCashEntry{
			change: "change-" + uuid.NewString(), tenant: tenant, country: "IN", provider: "ADMOB",
			publisher: "publisher-alias", account: "receiving-account-alias", currency: "INR",
			requester: requester, approver: approver, amount: amount,
			publisherAuthority: "publisher-authority", publisherRef: "publisher-" + uuid.NewString(),
			bankAuthority: "bank-authority", bankRef: "bank-" + uuid.NewString(),
			publisherTime: clock, bankTime: clock.Add(time.Hour),
		}
	}
	adjust := func(original rawCashEntry, amount int64) rawCashEntry {
		value := credit(amount)
		value.original = original.change
		value.publisherTime, value.bankTime = original.publisherTime.Add(time.Hour), original.bankTime.Add(time.Hour)
		return value
	}
	insert := func(t *testing.T, entry rawCashEntry) {
		t.Helper()
		if err := entry.insert(ctx, runtime, false); err != nil {
			t.Fatal("insert restricted advertising cash event", err)
		}
	}
	expectState := func(t *testing.T, err error, state string) {
		t.Helper()
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != state {
			t.Fatalf("SQLSTATE = %v, want %s", err, state)
		}
	}
	original := credit(math.MaxInt64)
	insert(t, original)
	// Older receipt uniqueness distinguished each authority role. Keep an
	// occupied key when a historical reference appeared in both roles.
	legacy := credit(120)
	legacy.publisherAuthority, legacy.publisherRef = original.bankAuthority, original.bankRef
	legacy.bankAuthority = "legacy-other-authority"
	insert(t, legacy)
	if err := runner.Up(ctx, adjustmentMigration, "configuration"); err != nil {
		t.Fatal("upgrade with existing cash receipts", err)
	}
	var claims, balances int
	if err := root.QueryRow(ctx, `SELECT (SELECT count(*) FROM configuration.advertising_cash_source_claims),
		(SELECT count(*) FROM configuration.advertising_cash_change_claims WHERE unadjusted_minor IS NOT NULL)`).Scan(&claims, &balances); err != nil || claims != 3 || balances != 2 {
		t.Fatalf("legacy claims = %d, balances = %d, %v", claims, balances, err)
	}
	var before []byte
	if err := runtime.QueryRow(ctx, `SELECT to_jsonb(r) FROM configuration.advertising_cash_receipts r WHERE change_id=$1`, original.change).Scan(&before); err != nil {
		t.Fatal(err)
	}

	t.Run("existing credit conflict does not occupy fresh sources", func(t *testing.T) {
		skipped := credit(20)
		skipped.change = original.change
		if err := skipped.insert(ctx, runtime, true); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("existing credit ON CONFLICT = %v, want no row", err)
		}
		partial := adjust(original, 1)
		partial.publisherRef, partial.bankRef = skipped.publisherRef, skipped.bankRef
		insert(t, partial)
		duplicate := adjust(original, 1)
		duplicate.publisherRef = partial.publisherRef
		expectState(t, duplicate.insert(ctx, runtime, false), "23505")
		crossRole := credit(10)
		crossRole.publisherAuthority, crossRole.publisherRef = partial.bankAuthority, partial.bankRef
		crossRole.bankAuthority = "another-bank-authority"
		expectState(t, crossRole.insert(ctx, runtime, true), "23505")
		creditChange := credit(10)
		creditChange.change = partial.change
		expectState(t, creditChange.insert(ctx, runtime, true), "23505")
		adjustmentChange := adjust(original, 1)
		adjustmentChange.change = legacy.change
		expectState(t, adjustmentChange.insert(ctx, runtime, false), "23505")
		oldRef := adjust(original, 1)
		oldRef.bankRef = original.bankRef
		expectState(t, oldRef.insert(ctx, runtime, false), "23505")
	})

	t.Run("independent scope currency and chronology", func(t *testing.T) {
		for _, condition := range []struct {
			name  string
			alter func(*rawCashEntry)
		}{
			{"missing original", func(v *rawCashEntry) { v.original = "unknown-receipt" }},
			{"tenant", func(v *rawCashEntry) { v.tenant = uuid.NewString() }},
			{"country", func(v *rawCashEntry) { v.country = "NG" }},
			{"provider", func(v *rawCashEntry) { v.provider = "OTHER" }},
			{"publisher", func(v *rawCashEntry) { v.publisher = "another-publisher" }},
			{"account", func(v *rawCashEntry) { v.account = "another-account" }},
			{"currency", func(v *rawCashEntry) { v.currency = "NGN" }},
			{"remittance authority", func(v *rawCashEntry) { v.publisherAuthority = "new-publisher-authority" }},
			{"bank authority", func(v *rawCashEntry) { v.bankAuthority = "new-bank-authority" }},
			{"old publisher event", func(v *rawCashEntry) { v.publisherTime = original.publisherTime.Add(-time.Second) }},
			{"old bank event", func(v *rawCashEntry) { v.bankTime = original.bankTime.Add(-time.Second) }},
			{"future bank event", func(v *rawCashEntry) { v.bankTime = time.Now().UTC().Add(time.Hour) }},
		} {
			t.Run(condition.name, func(t *testing.T) {
				v := adjust(original, 1)
				condition.alter(&v)
				expectState(t, v.insert(ctx, runtime, false), "23514")
			})
		}
	})

	t.Run("exact ceiling and rollback of rejected keys", func(t *testing.T) {
		last := adjust(original, math.MaxInt64)
		expectState(t, last.insert(ctx, runtime, false), "23514")
		last.amount--
		insert(t, last)
		expectState(t, adjust(original, 1).insert(ctx, runtime, false), "23514")
		var net int64
		if err := runtime.QueryRow(ctx, `SELECT remaining_minor FROM configuration.advertising_cash_receipt_balances WHERE original_change_id=$1`, original.change).Scan(&net); err != nil || net != 0 {
			t.Fatalf("exact remaining balance = %d, %v", net, err)
		}
		if err := runtime.QueryRow(ctx, `SELECT remaining_minor FROM configuration.advertising_cash_receipt_balances WHERE original_change_id=$1`, last.change).Scan(&net); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("balance projection exposed adjustment change: %v", err)
		}
	})

	for _, isolation := range []pgx.TxIsoLevel{pgx.ReadCommitted, pgx.RepeatableRead, pgx.Serializable} {
		t.Run("concurrent ceiling "+string(isolation), func(t *testing.T) {
			credit := credit(100)
			insert(t, credit)
			first, err := runtime.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer first.Rollback(ctx)
			second, err := runtime.BeginTx(ctx, pgx.TxOptions{IsoLevel: isolation})
			if err != nil {
				t.Fatal(err)
			}
			defer second.Rollback(ctx)
			var pid int32
			if err := second.QueryRow(ctx, `SELECT pg_backend_pid() FROM configuration.advertising_cash_receipts WHERE change_id=$1`, credit.change).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			if err := adjust(credit, 60).insert(ctx, first, false); err != nil {
				t.Fatal("first adjustment", err)
			}
			waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			secondResult := make(chan error, 1)
			go func() { secondResult <- adjust(credit, 60).insert(waitCtx, second, false) }()
			for {
				var waiting bool
				if err := root.QueryRow(waitCtx, `SELECT cardinality(pg_blocking_pids($1))>0`, pid).Scan(&waiting); err != nil {
					<-secondResult
					t.Fatal("concurrent debit did not wait on the balance row", err)
				}
				if waiting {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			if err := first.Commit(ctx); err != nil {
				cancel()
				<-secondResult
				t.Fatal(err)
			}
			state := "40001"
			if isolation == pgx.ReadCommitted {
				state = "23514"
			}
			expectState(t, <-secondResult, state)
			if err := second.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			insert(t, adjust(credit, 40))
			expectState(t, adjust(credit, 1).insert(ctx, runtime, false), "23514")
		})
	}

	t.Run("append-only access and guarded downgrade", func(t *testing.T) {
		for _, statement := range []string{
			`UPDATE configuration.advertising_cash_adjustments SET amount_minor=1`,
			`DELETE FROM configuration.advertising_cash_adjustments`,
			`TRUNCATE configuration.advertising_cash_adjustments`,
			`UPDATE configuration.advertising_cash_change_claims SET unadjusted_minor=100`,
			`INSERT INTO configuration.advertising_cash_source_claims VALUES ('test','test')`,
			`SELECT * FROM configuration.advertising_cash_change_claims`,
		} {
			_, err := runtime.Exec(ctx, statement)
			expectState(t, err, "42501")
		}
		var readOnly bool
		if err := runtime.QueryRow(ctx, `SELECT has_table_privilege(current_user,'configuration.advertising_cash_receipt_balances','SELECT')
			AND NOT has_table_privilege(current_user,'configuration.advertising_cash_receipt_balances','INSERT,UPDATE,DELETE,TRUNCATE,TRIGGER')`).Scan(&readOnly); err != nil || !readOnly {
			t.Fatalf("runtime balance view grants = %t, %v", readOnly, err)
		}
		_, err := runtime.Exec(ctx, `UPDATE configuration.advertising_cash_receipt_balances SET remaining_minor=100`)
		expectState(t, err, "55000")
		for _, statement := range []string{
			`UPDATE configuration.advertising_cash_adjustments SET amount_minor=1`,
			`DELETE FROM configuration.advertising_cash_adjustments`,
			`TRUNCATE configuration.advertising_cash_adjustments`,
			`UPDATE configuration.advertising_cash_receipt_balances SET remaining_minor=100`,
		} {
			if _, err := owner.Exec(ctx, statement); err == nil {
				t.Fatal("configuration owner mutated append-only adjustments")
			}
		}
		if err := runner.Down(ctx, adjustmentMigration, "configuration", 1); err == nil || !strings.Contains(err.Error(), "cannot drop a ledger with reconciled advertising cash adjustments") {
			t.Fatalf("downgrade erased recorded accounting evidence: %v", err)
		}
		var after []byte
		if err := runtime.QueryRow(ctx, `SELECT to_jsonb(r) FROM configuration.advertising_cash_receipts r WHERE change_id=$1`, original.change).Scan(&after); err != nil || !bytes.Equal(before, after) {
			t.Fatalf("adjustments changed the original credit: %v", err)
		}
	})
}

type rawCashEntry struct {
	change, original, tenant, country, provider, publisher, account, currency     string
	requester, approver, publisherAuthority, publisherRef, bankAuthority, bankRef string
	publisherTime, bankTime                                                       time.Time
	amount                                                                        int64
}

func (e rawCashEntry) insert(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, ignoreConflicts bool) error {
	table, columns, values := "configuration.advertising_cash_receipts", "", ""
	if e.original != "" {
		table, columns, values = "configuration.advertising_cash_adjustments", ",original_change_id", ",$20"
	}
	ignore := ""
	if ignoreConflicts {
		ignore = " ON CONFLICT DO NOTHING"
	}
	digest := strings.Repeat("a", 64)
	args := []any{e.change, e.tenant, e.country, e.provider, e.publisher, e.account, e.requester, e.approver, digest,
		e.publisherAuthority, e.publisherRef, digest, e.publisherTime, e.bankAuthority, e.bankRef, digest, e.bankTime, e.currency, e.amount}
	if e.original != "" {
		args = append(args, e.original)
	}
	var change string
	return q.QueryRow(ctx, `INSERT INTO `+table+`
		(change_id,tenant_id,country_code,provider,publisher_id,settlement_account_id,requested_by,approved_by,request_sha256,
		remittance_authority_id,remittance_reference,remittance_evidence_sha256,remittance_finalized_at,
		bank_authority_id,bank_movement_reference,bank_evidence_sha256,bank_settled_at,currency,amount_minor`+columns+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19`+values+`)`+ignore+` RETURNING change_id`, args...).Scan(&change)
}
