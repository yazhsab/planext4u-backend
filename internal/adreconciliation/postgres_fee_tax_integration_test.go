//go:build integration

package adreconciliation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

type feeTaxEvidenceFixture struct {
	feeOriginalEvidenceFixture
	statement    func(context.Context, adcashevidence.Lookup) (adcashevidence.FeeTaxStatement, error)
	confirmation func(context.Context, adcashevidence.Lookup) (adcashevidence.FeeTaxConfirmation, error)
}

func (f feeTaxEvidenceFixture) ReadFeeTaxStatement(c context.Context, l adcashevidence.Lookup) (adcashevidence.FeeTaxStatement, error) {
	return f.statement(c, l)
}
func (f feeTaxEvidenceFixture) ReadFeeTaxConfirmation(c context.Context, l adcashevidence.Lookup) (adcashevidence.FeeTaxConfirmation, error) {
	return f.confirmation(c, l)
}

func TestPostgresAdvertisingFeeTaxOwnerRevisions(t *testing.T) {
	ctx, root := integrationfixture.DatabaseBeforeVersion(t, "ADVERTISING_FEE_TAX_OWNER_DATABASE_TEST_URL", "configuration", 34)
	path := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if path == "" {
		path = "../../migrations"
	}
	all, err := migrations.Discover(path)
	if err != nil {
		t.Fatal(err)
	}
	var migration migrations.Migration
	for _, m := range all {
		if m.Service == "configuration" && m.Version == 34 {
			migration = m
		}
	}
	if migration.Up == "" {
		t.Fatal("fee/tax owner migration missing")
	}
	apply := func(sql string) {
		t.Helper()
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err = tx.Exec(ctx, sql); err != nil {
			var p *pgconn.PgError
			if errors.As(err, &p) {
				t.Fatalf("migration: %s; position=%d internal_position=%d context=%s internal_query=%s", p.Message, p.Position, p.InternalPosition, p.Where, p.InternalQuery)
			}
			t.Fatal(err)
		}
		if err = tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	apply(migration.Up)
	pool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	if err := feeTaxReady(ctx, pool); err != nil {
		t.Fatal("owner ready", err)
	}
	t.Run("unused rollback and reupgrade", func(t *testing.T) {
		apply(migration.Down)
		apply(migration.Up)
		if err := feeTaxReady(ctx, pool); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("SQL matches independent Python fingerprints", func(t *testing.T) {
		for _, v := range []struct{ file, claim, hash, query string }{
			{"fee_tax_vectors.json", "statement", "statement_sha256", `SELECT configuration.advertising_fee_tax_claims_sha256($1,false)`},
			{"fee_tax_vectors.json", "confirmation", "confirmation_sha256", `SELECT configuration.advertising_fee_tax_claims_sha256($1,true)`},
			{"original_receipt_vectors.json", "publisher_claims", "publisher_sha256", `SELECT configuration.advertising_fee_tax_original_sha256($1,'FINAL')`},
			{"original_receipt_vectors.json", "bank_claims", "bank_sha256", `SELECT configuration.advertising_fee_tax_original_sha256($1,'SETTLED_CREDIT')`},
		} {
			t.Run(v.hash, func(t *testing.T) {
				raw, err := os.ReadFile("../adcashevidence/testdata/" + v.file)
				if err != nil {
					t.Fatal(err)
				}
				var vector map[string]json.RawMessage
				if err = json.Unmarshal(raw, &vector); err != nil {
					t.Fatal(err)
				}
				var expected, got string
				if err = json.Unmarshal(vector[v.hash], &expected); err != nil {
					t.Fatal(err)
				}
				if err = root.QueryRow(ctx, v.query, []byte(vector[v.claim])).Scan(&got); err != nil || expected != got {
					t.Fatal("SQL changed original canonical fingerprint", got, expected, err)
				}
			})
		}
	})
	t.Run("canonical UTC nanosecond time bounds", func(t *testing.T) {
		maximum := time.UnixMicro(9007199254740991).UTC()
		for _, tc := range []struct {
			value string
			valid bool
		}{
			{maximum.Add(999 * time.Nanosecond).Format(time.RFC3339Nano), true}, {maximum.Add(time.Microsecond).Format(time.RFC3339Nano), false},
			{"1970-01-01T00:00:00.000001001Z", true}, {"1970-01-01T00:00:00.000000999Z", false},
			{"2026-11-01T24:00:00Z", false}, {"2026-11-01T23:59:60Z", false}, {"2026-02-30T00:00:00Z", false},
			{"2026-11-01T06:00:00.000000789Z", true}, {"2026-11-01T11:30:00.000000789+05:30", false}, {"2026-11-01T06:00:00.000Z", false},
		} {
			var got bool
			if err := root.QueryRow(ctx, `SELECT configuration.advertising_fee_tax_time_valid($1)`, tc.value).Scan(&got); err != nil || got != tc.valid {
				t.Fatal("canonical UTC boundary mismatch", tc.value, got, err)
			}
		}
	})
	guard := func(context.Context, pgx.Tx) error { return nil }
	newID := func() string { return "change-" + strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "") }
	o, claims := feeOriginalFixture(t, "CASH_RECEIPT")
	base := ApplyRequest{TenantID: claims.Scope.TenantID, CountryCode: "IN", Provider: claims.Scope.Provider, PublisherID: claims.Scope.PublisherID, SettlementAccountID: claims.Scope.SettlementAccountID,
		RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Approve evidenced fees and tax classification"}
	original := base
	original.ChangeID, original.RemittanceReference, original.BankMovementReference = newID(), claims.Original.PublisherReference, claims.Original.AccountReference
	if _, err := NewService(pool, feeOriginalEvidenceFixture{original: o, claims: claims}).Apply(ctx, original, guard, guard); err != nil {
		t.Fatal(err)
	}
	req := FeeTaxRequest{ChangeID: newID(), OriginalChangeID: original.ChangeID, TenantID: base.TenantID, CountryCode: base.CountryCode, Provider: base.Provider, PublisherID: base.PublisherID, SettlementAccountID: base.SettlementAccountID,
		RequestedBy: base.RequestedBy, ApprovedBy: base.ApprovedBy, Reason: base.Reason, StatementReference: original.RemittanceReference, ConfirmationReference: "confirmation-fee-tax"}
	var calls atomic.Int64
	makeReader := func(r FeeTaxRequest, pc adcashevidence.FeeTaxStatementClaims) feeTaxEvidenceFixture {
		pc.Reference = r.StatementReference
		reader := feeTaxEvidenceFixture{feeOriginalEvidenceFixture: feeOriginalEvidenceFixture{original: o, claims: pc}}
		free := func(c context.Context) {
			c, cancel := context.WithTimeout(c, time.Second)
			defer cancel()
			var one int
			if err := pool.QueryRow(c, `SELECT 1`).Scan(&one); err != nil || one != 1 {
				t.Error("source I/O retained an owner connection", err)
			}
		}
		reader.statement = func(c context.Context, l adcashevidence.Lookup) (adcashevidence.FeeTaxStatement, error) {
			calls.Add(1)
			free(c)
			h, err := adcashevidence.FeeTaxStatementFingerprint(pc)
			return adcashevidence.FeeTaxStatement{FeeTaxStatementClaims: pc, ObservedAt: time.Now(), EvidenceSHA256: h}, err
		}
		reader.confirmation = func(c context.Context, l adcashevidence.Lookup) (adcashevidence.FeeTaxConfirmation, error) {
			calls.Add(1)
			free(c)
			ph, err := adcashevidence.FeeTaxStatementFingerprint(pc)
			if err != nil {
				return adcashevidence.FeeTaxConfirmation{}, err
			}
			ac := adcashevidence.FeeTaxConfirmationClaims{Scope: l.Scope, AuthorityID: pc.Original.AccountAuthorityID, Reference: l.Reference, PublisherAuthorityID: pc.AuthorityID,
				StatementReference: r.StatementReference, StatementEvidenceSHA256: ph, AccountingPolicyReference: "policy-india-net-cash-v1", RecognitionBasis: adcashevidence.FeeTaxCashRecognitionBasis, Currency: "INR", ConfirmedAt: pc.FinalizedAt.Add(time.Hour)}
			h, err := adcashevidence.FeeTaxConfirmationFingerprint(ac)
			return adcashevidence.FeeTaxConfirmation{FeeTaxConfirmationClaims: ac, ObservedAt: time.Now(), EvidenceSHA256: h}, err
		}
		return reader
	}
	reader := makeReader(req, claims)
	insertChange := func(r FeeTaxRequest) {
		t.Helper()
		if _, err := root.Exec(ctx, `INSERT INTO admin.changes(id,revision,tenant_id,country,command,risk,status,requested_by,created_at,updated_at) VALUES($1,1,$2,$3,'{}','HIGH','PENDING_APPROVAL',$4,clock_timestamp(),clock_timestamp())`, r.ChangeID, r.TenantID, r.CountryCode, r.RequestedBy); err != nil {
			t.Fatal(err)
		}
	}
	finalize := func(r FeeTaxRequest) Guard {
		return func(c context.Context, tx pgx.Tx) error {
			tag, err := tx.Exec(c, `UPDATE admin.changes SET status='EXECUTED',revision=revision+1,approved_by=$2 WHERE id=$1 AND status='PENDING_APPROVAL'`, r.ChangeID, r.ApprovedBy)
			if err == nil && tag.RowsAffected() != 1 {
				return ErrConflict
			}
			return err
		}
	}
	checkPending := func() {
		t.Helper()
		var status string
		var effects int
		if err := root.QueryRow(ctx, `SELECT status,(SELECT count(*) FROM configuration.advertising_fee_tax_statements WHERE change_id=$1) FROM admin.changes WHERE id=$1`, req.ChangeID).Scan(&status, &effects); err != nil || status != "PENDING_APPROVAL" || effects != 0 {
			t.Fatal("partial approval effect", status, effects, err)
		}
	}
	insertChange(req)
	t.Run("denied before source lookup", func(t *testing.T) {
		before := calls.Load()
		if _, err := NewService(pool, reader).ApplyFeeTax(ctx, req, func(context.Context, pgx.Tx) error { return ErrForbidden }, guard); !errors.Is(err, ErrForbidden) || calls.Load() != before {
			t.Fatal("unauthorized source lookup", err)
		}
		checkPending()
	})
	t.Run("approval audit failure rolls everything back", func(t *testing.T) {
		failure := errors.New("synthetic audit failure")
		if _, err := NewService(pool, reader).ApplyFeeTax(ctx, req, guard, func(c context.Context, tx pgx.Tx) error {
			if err := finalize(req)(c, tx); err != nil {
				return err
			}
			return failure
		}); !errors.Is(err, failure) {
			t.Fatal(err)
		}
		checkPending()
	})
	t.Run("authority withdrawn during source lookup", func(t *testing.T) {
		active := true
		changed := reader
		read := changed.confirmation
		changed.confirmation = func(c context.Context, l adcashevidence.Lookup) (adcashevidence.FeeTaxConfirmation, error) {
			v, err := read(c, l)
			active = false
			return v, err
		}
		if _, err := NewService(pool, changed).ApplyFeeTax(ctx, req, func(context.Context, pgx.Tx) error {
			if !active {
				return ErrForbidden
			}
			return nil
		}, finalize(req)); !errors.Is(err, ErrForbidden) {
			t.Fatal(err)
		}
		checkPending()
	})
	t.Run("final guard rolls back approval and evidence", func(t *testing.T) {
		active := true
		if _, err := NewService(pool, reader).ApplyFeeTax(ctx, req, func(context.Context, pgx.Tx) error {
			if !active {
				return ErrForbidden
			}
			return nil
		}, func(c context.Context, tx pgx.Tx) error { err := finalize(req)(c, tx); active = false; return err }); !errors.Is(err, ErrForbidden) {
			t.Fatal(err)
		}
		checkPending()
	})
	var preserved string
	if err := root.QueryRow(ctx, `SELECT to_jsonb(c)::text||':'||g.unadjusted_minor::text FROM configuration.advertising_cash_receipts c JOIN configuration.advertising_cash_change_claims g USING(change_id) WHERE change_id=$1`, original.ChangeID).Scan(&preserved); err != nil {
		t.Fatal(err)
	}
	result, err := NewService(pool, reader).ApplyFeeTax(ctx, req, guard, finalize(req))
	if err != nil {
		t.Fatal("first approval", err)
	}
	if result.Revision != 1 || result.CashAmountMinor != 100000 || result.GrossAmountMinor != 102180 || result.FeeExpenseMinor != 1000 || result.TaxExpenseMinor != 180 || result.TaxReceivableMinor != 1000 {
		t.Fatal("wrong components", result)
	}
	broken := reader
	broken.statement = func(context.Context, adcashevidence.Lookup) (adcashevidence.FeeTaxStatement, error) {
		calls.Add(1)
		return adcashevidence.FeeTaxStatement{}, adcashevidence.ErrUnavailable
	}
	t.Run("exact outage replay and changed command", func(t *testing.T) {
		before := calls.Load()
		v, err := NewService(pool, broken).ApplyFeeTax(ctx, req, guard, func(context.Context, pgx.Tx) error { t.Error("replay repeated approval"); return nil })
		if err != nil || v.ChangeID != result.ChangeID || v.Revision != 1 || calls.Load() != before {
			t.Fatal("lost response recovery", v, err)
		}
		changed := req
		changed.Reason += " changed"
		if _, err := NewService(pool, broken).ApplyFeeTax(ctx, changed, guard, guard); !errors.Is(err, ErrConflict) || calls.Load() != before {
			t.Fatal("changed command reused receipt", err)
		}
	})
	t.Run("current geography fails closed before fee witnesses", func(t *testing.T) {
		var current bool
		if err := pool.QueryRow(ctx, `SELECT cash_current FROM configuration.advertising_geographic_status WHERE original_change_id=$1`, original.ChangeID).Scan(&current); err != nil || current {
			t.Fatal("unsupported cost authority stayed current", current, err)
		}
	})
	t.Run("IST session preserves private receipt identity", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err = tx.Exec(ctx, `SET LOCAL TIME ZONE 'Asia/Kolkata'`); err != nil {
			t.Fatal(err)
		}
		rev, id, err := currentFeeTax(ctx, tx, req.OriginalChangeID, req.scope())
		if err != nil || rev != 1 || id == nil || *id != req.ChangeID {
			t.Fatal("timezone changed immutable history", rev, id, err)
		}
	})
	t.Run("direct malformed classification and types", func(t *testing.T) {
		for _, edit := range []string{
			`jsonb_set(statement_claims,'{charges,0}',(statement_claims#>'{charges,0}')-'treatment'||'{"unexpected":"EXPENSE"}'::jsonb)`,
			`jsonb_set(statement_claims,'{gross_amount_minor}','"102180"')`,
			`jsonb_set(statement_claims,'{charges,0,amount_minor}','1.5')`,
			`jsonb_set(statement_claims,'{charges,0,kind}','"OTHER"')`,
			`jsonb_set(statement_claims,'{charges,0,assessed_at}','"2026-11-01T24:00:00Z"')`,
			`jsonb_set(statement_claims,'{original,publisher_finalized_at}','"2026-11-01T06:00:00.000000788Z"')`,
		} {
			t.Run(fmt.Sprint(len(edit), "/", edit[:min(len(edit), 40)]), func(t *testing.T) {
				var valid bool
				q := `SELECT configuration.advertising_fee_tax_fields_valid(jsonb_populate_record(NULL::configuration.advertising_fee_tax_statements,to_jsonb(s)||jsonb_build_object('statement_claims',` + edit + `))) FROM configuration.advertising_fee_tax_statements s WHERE change_id=$1`
				if err := root.QueryRow(ctx, q, req.ChangeID).Scan(&valid); err != nil || valid {
					t.Fatal("direct invalid claims accepted", valid, err)
				}
			})
		}
	})
	t.Run("used migration refuses downgrade", func(t *testing.T) {
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err = tx.Exec(ctx, migration.Down); err == nil {
			t.Fatal("used receipts were removed")
		}
	})
	t.Run("runtime cannot mutate receipts or read private lineage", func(t *testing.T) {
		for _, q := range []string{`UPDATE configuration.advertising_fee_tax_statements SET reason='Changed accepted review'`, `DELETE FROM configuration.advertising_fee_tax_statements`, `TRUNCATE configuration.advertising_fee_tax_statements`,
			`SELECT * FROM configuration.advertising_fee_tax_claims`, `SELECT * FROM configuration.advertising_fee_tax_proof_claims`} {
			if _, err := pool.Exec(ctx, q); err == nil {
				t.Fatal("runtime authority escaped its boundary", q)
			}
		}
	})
	t.Run("owner immutable fences remain active", func(t *testing.T) {
		for _, q := range []string{`UPDATE configuration.advertising_fee_tax_statements SET reason='Changed accepted review'`, `DELETE FROM configuration.advertising_fee_tax_claims`, `TRUNCATE configuration.advertising_fee_tax_proof_claims`} {
			tx, err := root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(ctx, `SET LOCAL ROLE planext4u_configuration_owner`); err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(ctx, q); err == nil {
				t.Fatal("owner immutable fence was bypassed", q)
			}
			tx.Rollback(ctx)
		}
	})
	t.Run("missing fence and extra private column grant fail readiness", func(t *testing.T) {
		for _, q := range []string{`ALTER TABLE configuration.advertising_fee_tax_claims DISABLE TRIGGER advertising_fee_tax_claims_immutable`, `GRANT SELECT(receipt) ON configuration.advertising_fee_tax_claims TO planext4u_admin_runtime`} {
			tx, err := root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(ctx, q+`; SET LOCAL ROLE planext4u_admin_runtime`); err != nil {
				t.Fatal(err)
			}
			if err := feeTaxReady(ctx, tx); !errors.Is(err, ErrForbidden) {
				t.Fatal("damaged owner boundary stayed ready", err)
			}
			tx.Rollback(ctx)
		}
	})
	for _, damageSQL := range []string{
		`DELETE FROM configuration.advertising_fee_tax_statements WHERE change_id=$1`,
		`DELETE FROM configuration.advertising_fee_tax_claims WHERE change_id=$1`,
		`DELETE FROM configuration.advertising_fee_tax_proof_claims WHERE change_id=$1`,
		`DELETE FROM configuration.advertising_cash_change_claims WHERE change_id=$1`,
		`UPDATE configuration.advertising_fee_tax_statements SET reason='Substituted owner review' WHERE change_id=$1`,
	} {
		t.Run("missing or substituted lineage/"+damageSQL[0:32], func(t *testing.T) {
			tx, err := root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(ctx, damageSQL, req.ChangeID); err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role=origin;SET LOCAL ROLE planext4u_admin_runtime`); err != nil {
				t.Fatal(err)
			}
			if _, _, err := currentFeeTax(ctx, tx, req.OriginalChangeID, req.scope()); !errors.Is(err, ErrEvidence) {
				t.Fatal("damaged private history accepted", err)
			}
		})
	}
	t.Run("older nanosecond source cannot replace current review", func(t *testing.T) {
		r := req
		r.ChangeID, r.StatementReference, r.ConfirmationReference = newID(), "older-fee-statement", "older-fee-confirmation"
		r.ExpectedRevision = 1
		pc := claims
		pc.FinalizedAt = pc.FinalizedAt.Add(-time.Nanosecond)
		if _, err := NewService(pool, makeReader(r, pc)).ApplyFeeTax(ctx, r, guard, guard); !errors.Is(err, ErrEvidence) {
			t.Fatal("older source replaced current review", err)
		}
	})
	t.Run("stale reviewed revision stops before source lookup", func(t *testing.T) {
		r := req
		r.ChangeID, r.StatementReference, r.ConfirmationReference = newID(), "stale-fee-statement", "stale-fee-confirmation"
		before := calls.Load()
		if _, err := NewService(pool, broken).ApplyFeeTax(ctx, r, guard, guard); !errors.Is(err, ErrConflict) || calls.Load() != before {
			t.Fatal("stale revision queried source", err)
		}
	})
	t.Run("parallel revisions consume one reviewed revision", func(t *testing.T) {
		var wg sync.WaitGroup
		errs := make([]error, 2)
		receipts := make([]FeeTaxReceipt, 2)
		for i := range 2 {
			r := req
			r.ChangeID = newID()
			r.ExpectedRevision = 1
			r.StatementReference = fmt.Sprintf("revision-statement-%d", i)
			r.ConfirmationReference = fmt.Sprintf("revision-confirmation-%d", i)
			insertChange(r)
			wg.Go(func() {
				receipts[i], errs[i] = NewService(pool, makeReader(r, claims)).ApplyFeeTax(ctx, r, guard, finalize(r))
			})
		}
		wg.Wait()
		successes, conflicts := 0, 0
		for i, err := range errs {
			if err == nil {
				successes++
				if receipts[i].Revision != 2 || receipts[i].PreviousChangeID == nil || *receipts[i].PreviousChangeID != req.ChangeID {
					t.Fatal("wrong revision linkage", receipts[i])
				}
			} else if errors.Is(err, ErrConflict) {
				conflicts++
			} else {
				t.Fatal("unexpected competing revision error", err)
			}
		}
		if successes != 1 || conflicts != 1 {
			t.Fatal("review revision was consumed twice", errs)
		}
	})
	t.Run("historical exact replay survives later revision", func(t *testing.T) {
		before := calls.Load()
		v, err := NewService(pool, broken).ApplyFeeTax(ctx, req, guard, guard)
		if err != nil || v.Revision != 1 || calls.Load() != before {
			t.Fatal("historical replay changed", v, err)
		}
	})
	var after string
	if err := root.QueryRow(ctx, `SELECT to_jsonb(c)::text||':'||g.unadjusted_minor::text FROM configuration.advertising_cash_receipts c JOIN configuration.advertising_cash_change_claims g USING(change_id) WHERE change_id=$1`, original.ChangeID).Scan(&after); err != nil || after != preserved {
		t.Fatal("fee disclosure changed original cash", err)
	}
	var private, proofs, headers int
	if err := root.QueryRow(ctx, `SELECT (SELECT count(*) FROM configuration.advertising_fee_tax_claims),(SELECT count(*) FROM configuration.advertising_fee_tax_proof_claims),(SELECT count(*) FROM configuration.advertising_fee_tax_statements)`).Scan(&private, &proofs, &headers); err != nil || private != 2 || proofs != 4 || headers != 2 {
		t.Fatal("private publication was not atomic", private, proofs, headers, err)
	}
	// The same owner path must correlate all other accepted original kinds.
	previousClaims := claims
	previousClaims.Original.PublisherReference, previousClaims.Original.AccountReference = "previous-original", "previous-bank"
	previousClaims.Original.PublisherFinalizedAt = previousClaims.Original.PublisherFinalizedAt.Add(-3 * time.Hour)
	previousClaims.Original.AccountFinalizedAt = previousClaims.Original.AccountFinalizedAt.Add(-3 * time.Hour)
	prevReader := feeOriginalEvidenceFixture{original: o, claims: previousClaims}
	pub, _ := prevReader.ReadRemittance(ctx, adcashevidence.Lookup{Scope: claims.Scope, Reference: "previous-original"})
	bank, _ := prevReader.ReadBankMovement(ctx, adcashevidence.Lookup{Scope: claims.Scope, Reference: "previous-bank"})
	previousClaims.Original.PublisherEvidenceSHA256, _ = adcashevidence.RemittanceFingerprint(pub)
	previousClaims.Original.AccountEvidenceSHA256, _ = adcashevidence.BankMovementFingerprint(bank)
	previous := base
	previous.ChangeID, previous.RemittanceReference, previous.BankMovementReference = newID(), "previous-original", "previous-bank"
	if _, err := NewService(pool, feeOriginalEvidenceFixture{original: o, claims: previousClaims}).Apply(ctx, previous, guard, guard); err != nil {
		t.Fatal("previous correction capacity", err)
	}
	for _, kind := range []string{"NETTED_DEPOSIT", "ZERO_CASH_SETTLEMENT", "SPLIT_CREDIT_SETTLEMENT"} {
		t.Run("owner original/"+kind, func(t *testing.T) {
			o, pc := feeOriginalFixture(t, kind)
			r := base
			r.ChangeID, r.RemittanceReference, r.BankMovementReference = newID(), pc.Original.PublisherReference, pc.Original.AccountReference
			svc := NewService(pool, feeOriginalEvidenceFixture{original: o, claims: pc})
			var err error
			switch kind {
			case "NETTED_DEPOSIT":
				_, err = svc.ApplyNettedDeposit(ctx, r, guard, guard)
			case "ZERO_CASH_SETTLEMENT":
				_, err = svc.ApplyZeroCash(ctx, ZeroCashRequest{ChangeID: r.ChangeID, TenantID: r.TenantID, CountryCode: r.CountryCode, Provider: r.Provider, PublisherID: r.PublisherID, SettlementAccountID: r.SettlementAccountID,
					RequestedBy: r.RequestedBy, ApprovedBy: r.ApprovedBy, Reason: r.Reason, PublisherSettlementReference: r.RemittanceReference, AccountConfirmationReference: r.BankMovementReference}, guard, guard)
			case "SPLIT_CREDIT_SETTLEMENT":
				_, err = svc.ApplySplitCredits(ctx, SplitCreditRequest{ChangeID: r.ChangeID, TenantID: r.TenantID, CountryCode: r.CountryCode, Provider: r.Provider, PublisherID: r.PublisherID, SettlementAccountID: r.SettlementAccountID,
					RequestedBy: r.RequestedBy, ApprovedBy: r.ApprovedBy, Reason: r.Reason, PublisherRemittanceReference: r.RemittanceReference, AccountConfirmationReference: r.BankMovementReference}, guard, guard)
			}
			if err != nil {
				t.Fatal("original acceptance", err)
			}
			f := req
			f.ChangeID, f.OriginalChangeID, f.StatementReference, f.ConfirmationReference = newID(), r.ChangeID, "fee-"+kind, "confirm-"+kind
			v, err := NewService(pool, makeReader(f, pc)).ApplyFeeTax(ctx, f, guard, guard)
			if err != nil || v.Revision != 1 || v.CashAmountMinor != pc.Original.CashAmountMinor || v.OriginalAccountingMinor != pc.Original.AccountingAmountMinor {
				t.Fatal("exact owner source mismatch", v, err)
			}
		})
	}
}
