//go:build integration

package adreconciliation

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

type nettingEvidenceFixture struct {
	evidenceFixture
	netting func(context.Context, adcashevidence.Lookup) (adcashevidence.NettedRemittance, error)
}

func (f nettingEvidenceFixture) ReadNettedRemittance(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.NettedRemittance, error) {
	return f.netting(ctx, l)
}

func TestPostgresAdvertisingNettedDepositConservesCashAndOriginalHistory(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "ADVERTISING_CASH_NETTING_DATABASE_TEST_URL")
	pool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	owner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_configuration_owner")
	base := ApplyRequest{TenantID: uuid.NewString(), CountryCode: "IN", Provider: "ADMOB", PublisherID: "publisher-1", SettlementAccountID: "account-1",
		RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Reconcile independently verified net deposit"}
	newRequest := func(remittance, bank string) ApplyRequest {
		r := base
		r.ChangeID = "change-" + strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
		r.RemittanceReference, r.BankMovementReference = remittance, bank
		return r
	}
	guard := func(context.Context, pgx.Tx) error { return nil }
	denied := func(context.Context, pgx.Tx) error { return ErrForbidden }
	path := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if path == "" {
		path = "../../migrations"
	}
	all, err := migrations.Discover(path)
	if err != nil {
		t.Fatal(err)
	}
	var migration migrations.Migration
	var later []migrations.Migration
	for _, m := range all {
		if m.Service == "configuration" && m.Version == 27 {
			migration = m
		}
		if m.Service == "configuration" && m.Version > 27 {
			later = append(later, m)
		}
	}
	if migration.Up == "" {
		t.Fatal("netting migration missing")
	}
	t.Run("unused cohort rollback and reupgrade", func(t *testing.T) {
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
		if _, err := tx.Exec(ctx, migration.Down); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, migration.Up); err != nil {
			t.Fatal(err)
		}
		for _, m := range later {
			if _, err := tx.Exec(ctx, m.Up); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := tx.Exec(ctx, `SET LOCAL ROLE planext4u_admin_runtime`); err != nil {
			t.Fatal(err)
		}
		if err := nettingReady(ctx, tx); err != nil {
			t.Fatal("reupgraded netting capability", err)
		}
	})
	now := time.Now().UTC().Truncate(time.Microsecond)
	originalA, originalB := newRequest("original-a", "bank-a"), newRequest("original-b", "bank-b")
	for i, req := range []ApplyRequest{originalA, originalB} {
		amount := int64(100000)
		if i == 1 {
			amount = 50000
		}
		reader := newEvidence(req.RemittanceReference)
		readR, readB := reader.remittance, reader.movement
		reader.remittance = func(l adcashevidence.Lookup) (adcashevidence.Remittance, error) {
			r, err := readR(l)
			r.AmountMinor, r.FinalizedAt = amount, now.Add(-4*time.Hour)
			return r, err
		}
		reader.movement = func(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
			r, err := readB(ctx, l)
			r.AmountMinor, r.SettledAt = amount, now.Add(-3*time.Hour)
			return r, err
		}
		if _, err := NewService(pool, reader).Apply(ctx, req, guard, guard); err != nil {
			t.Fatal(err)
		}
	}
	var originalRows []byte
	if err := root.QueryRow(ctx, `SELECT jsonb_agg(to_jsonb(r) ORDER BY change_id) FROM configuration.advertising_cash_receipts r WHERE tenant_id=$1`, base.TenantID).Scan(&originalRows); err != nil {
		t.Fatal(err)
	}
	request := newRequest("net-remittance", "net-credit")
	var reads atomic.Int32
	var parallelActive atomic.Bool
	reader := nettingEvidenceFixture{evidenceFixture: newEvidence(request.RemittanceReference)}
	reader.netting = func(_ context.Context, l adcashevidence.Lookup) (adcashevidence.NettedRemittance, error) {
		reads.Add(1)
		if !parallelActive.Load() && pool.Stat().AcquiredConns() != 0 {
			t.Error("netting evidence retained an owner connection")
		}
		claims := adcashevidence.NettedRemittanceClaims{Scope: l.Scope, AuthorityID: "publisher-source", Reference: l.Reference,
			Currency: "INR", AmountMinor: 70000, GrossAmountMinor: 120000, FinalizedAt: now.Add(-time.Hour).Add(999 * time.Nanosecond),
			Deductions: []adcashevidence.NettingDeduction{
				{OriginalRemittanceReference: originalA.RemittanceReference, Reference: "correction-a", AmountMinor: 40000, FinalizedAt: now.Add(-2 * time.Hour).Add(999 * time.Nanosecond)},
				{OriginalRemittanceReference: originalB.RemittanceReference, Reference: "correction-b", AmountMinor: 10000, FinalizedAt: now.Add(-2 * time.Hour)},
			}}
		digest, err := adcashevidence.NettedRemittanceFingerprint(claims)
		return adcashevidence.NettedRemittance{NettedRemittanceClaims: claims, ObservedAt: time.Now(), EvidenceSHA256: digest}, err
	}
	bankRead := reader.movement
	reader.movement = func(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
		if !parallelActive.Load() && pool.Stat().AcquiredConns() != 0 {
			t.Error("bank evidence retained an owner connection")
		}
		r, err := bankRead(ctx, l)
		r.AmountMinor, r.SettledAt = 70000, now.Add(-30*time.Minute)
		return r, err
	}
	service := NewService(pool, reader)
	if err := service.ReadyNetting(ctx); err != nil {
		t.Fatal("runtime netting readiness", err)
	}
	if err := NewService(owner, reader).ReadyNetting(ctx); !errors.Is(err, ErrForbidden) {
		t.Fatal("owner accepted as restricted runtime", err)
	}
	if _, err := service.ApplyNettedDeposit(ctx, request, denied, guard); !errors.Is(err, ErrForbidden) || reads.Load() != 0 {
		t.Fatal("unauthorized netting reached source", err)
	}
	checkUnchanged := func() {
		t.Helper()
		var rows []byte
		var capacity int64
		if err := root.QueryRow(ctx, `SELECT jsonb_agg(to_jsonb(r) ORDER BY change_id) FROM configuration.advertising_cash_receipts r WHERE tenant_id=$1`, base.TenantID).Scan(&rows); err != nil || string(rows) != string(originalRows) {
			t.Fatal("failed netting changed cash receipts", err)
		}
		if err := root.QueryRow(ctx, `SELECT sum(remaining_minor) FROM configuration.advertising_cash_receipt_balances WHERE original_change_id IN($1,$2)`, originalA.ChangeID, originalB.ChangeID).Scan(&capacity); err != nil || capacity != 150000 {
			t.Fatal("failed netting consumed original capacity", capacity, err)
		}
	}
	t.Run("missing insert grant and atomic trigger", func(t *testing.T) {
		for _, missing := range []string{"grant", "trigger"} {
			restore := `GRANT INSERT ON configuration.advertising_cash_nettings TO planext4u_admin_runtime`
			remove := `REVOKE INSERT ON configuration.advertising_cash_nettings FROM planext4u_admin_runtime`
			if missing == "trigger" {
				remove = `ALTER TABLE configuration.advertising_cash_receipts DISABLE TRIGGER advertising_cash_netting_atomic`
				restore = `ALTER TABLE configuration.advertising_cash_receipts ENABLE TRIGGER advertising_cash_netting_atomic`
			}
			func() {
				if _, err := root.Exec(ctx, remove); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if _, err := root.Exec(ctx, restore); err != nil {
						t.Error(err)
					}
				}()
				if err := service.ReadyNetting(ctx); !errors.Is(err, ErrForbidden) {
					t.Fatal(missing, "readiness accepted missing authority", err)
				}
				if _, err := service.ApplyNettedDeposit(ctx, request, guard, guard); !errors.Is(err, ErrForbidden) {
					t.Fatal(missing, "write accepted missing authority", err)
				}
				checkUnchanged()
			}()
		}
	})
	t.Run("credit without atomic netting evidence", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		_, err = tx.Exec(ctx, `INSERT INTO configuration.advertising_cash_receipts
            (change_id,tenant_id,country_code,provider,publisher_id,settlement_account_id,requested_by,approved_by,request_sha256,
             remittance_authority_id,remittance_reference,remittance_evidence_sha256,remittance_finalized_at,
             bank_authority_id,bank_movement_reference,bank_evidence_sha256,bank_settled_at,currency,amount_minor,netting_evidence_sha256)
            SELECT $2,tenant_id,country_code,provider,publisher_id,settlement_account_id,requested_by,approved_by,request_sha256,
             remittance_authority_id,'unpaired-remittance',remittance_evidence_sha256,remittance_finalized_at,
             bank_authority_id,'unpaired-credit',bank_evidence_sha256,bank_settled_at,currency,amount_minor,remittance_evidence_sha256
            FROM configuration.advertising_cash_receipts WHERE change_id=$1`, originalA.ChangeID, newRequest("unused", "unused").ChangeID)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err == nil || !strings.Contains(err.Error(), "atomic final netting evidence") {
			t.Fatal("unpaired credit committed", err)
		}
		checkUnchanged()
	})
	t.Run("atomic approval failure", func(t *testing.T) {
		failed := errors.New("synthetic approval finalization failed")
		if _, err := service.ApplyNettedDeposit(ctx, request, guard, func(context.Context, pgx.Tx) error { return failed }); !errors.Is(err, failed) {
			t.Fatal(err)
		}
		checkUnchanged()
	})
	t.Run("current authority revoked after external verification", func(t *testing.T) {
		var checks int
		if _, err := service.ApplyNettedDeposit(ctx, request, func(context.Context, pgx.Tx) error {
			checks++
			if checks == 3 {
				return ErrForbidden
			}
			return nil
		}, guard); !errors.Is(err, ErrForbidden) {
			t.Fatal(err)
		}
		checkUnchanged()
	})
	t.Run("wrong original and excessive correction", func(t *testing.T) {
		for _, mode := range []string{"original", "excess"} {
			bad := reader
			bad.netting = func(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.NettedRemittance, error) {
				r, err := reader.netting(ctx, l)
				if mode == "original" {
					r.Deductions[0].OriginalRemittanceReference = "unrecorded-original"
				} else {
					r.Deductions[0].AmountMinor = 100001
					r.GrossAmountMinor = r.AmountMinor + 110001
				}
				r.EvidenceSHA256, _ = adcashevidence.NettedRemittanceFingerprint(r.NettedRemittanceClaims)
				return r, err
			}
			if _, err := NewService(pool, bad).ApplyNettedDeposit(ctx, request, guard, guard); !errors.Is(err, ErrEvidence) {
				t.Fatal(mode, err)
			}
			checkUnchanged()
		}
	})
	var receipt NettedReceipt
	t.Run("concurrent exact recovery on one connection", func(t *testing.T) {
		parallelActive.Store(true)
		defer parallelActive.Store(false)
		arrived, release := make(chan struct{}, 2), make(chan struct{})
		parallel := reader
		parallel.netting = func(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.NettedRemittance, error) {
			arrived <- struct{}{}
			select {
			case <-release:
				return reader.netting(ctx, l)
			case <-ctx.Done():
				return adcashevidence.NettedRemittance{}, ctx.Err()
			}
		}
		type outcome struct {
			receipt NettedReceipt
			err     error
		}
		results := make(chan outcome, 2)
		var finalized atomic.Int32
		for i := 0; i < 2; i++ {
			go func() {
				r, err := NewService(pool, parallel).ApplyNettedDeposit(ctx, request, guard, func(context.Context, pgx.Tx) error {
					finalized.Add(1)
					return nil
				})
				results <- outcome{r, err}
			}()
		}
		for i := 0; i < 2; i++ {
			select {
			case <-arrived:
			case <-time.After(5 * time.Second):
				close(release)
				t.Fatal("external lookup retained the only owner connection")
			}
		}
		close(release)
		for i := 0; i < 2; i++ {
			r := <-results
			if r.err != nil || r.receipt.AmountMinor != 70000 || r.receipt.GrossAmountMinor != 120000 || r.receipt.NettedInAmountMinor != 50000 {
				t.Fatal("exact netting failed", r.receipt, r.err)
			}
			if i == 0 {
				receipt = r.receipt
			} else if !reflect.DeepEqual(receipt, r.receipt) {
				t.Fatal("concurrent recovery changed the original receipt")
			}
		}
		if finalized.Load() != 1 {
			t.Fatal("concurrent recovery finalized approval more than once", finalized.Load())
		}
	})
	t.Run("lost acknowledgement and publisher outage", func(t *testing.T) {
		broken := reader
		broken.netting = func(context.Context, adcashevidence.Lookup) (adcashevidence.NettedRemittance, error) {
			t.Error("exact committed recovery contacted the publisher")
			return adcashevidence.NettedRemittance{}, adcashevidence.ErrUnavailable
		}
		replayed, err := NewService(pool, broken).ApplyNettedDeposit(ctx, request, guard, guard)
		if err != nil || !reflect.DeepEqual(replayed, receipt) {
			t.Fatal("exact committed netting changed", replayed, err)
		}
		if _, err := NewService(pool, broken).ApplyNettedDeposit(ctx, request, denied, guard); !errors.Is(err, ErrForbidden) {
			t.Fatal("recovery bypassed current authority", err)
		}
	})
	items, err := service.List(ctx, base.TenantID, "IN", "", 50, guard)
	if err != nil || len(items) != 3 {
		t.Fatal(items, err)
	}
	byID := map[string]Receipt{}
	for _, r := range items {
		byID[r.ChangeID] = r
	}
	if byID[originalA.ChangeID].AdjustedAmountMinor != 40000 || byID[originalB.ChangeID].AdjustedAmountMinor != 10000 ||
		byID[request.ChangeID].AdjustedAmountMinor != 0 || byID[request.ChangeID].NettedInAmountMinor != 50000 {
		t.Fatal("receipt summary confused recovered amounts and cash", byID)
	}
	var actual, recognized int64
	if err := root.QueryRow(ctx, `SELECT sum(cash_amount_minor),sum(remaining_minor) FROM configuration.advertising_cash_accounting_balances b
        JOIN configuration.advertising_cash_receipts r ON r.change_id=b.original_change_id WHERE r.tenant_id=$1`, base.TenantID).Scan(&actual, &recognized); err != nil || actual != 220000 || recognized != actual {
		t.Fatal("netting created or lost money", actual, recognized, err)
	}
	var unchanged []byte
	if err := root.QueryRow(ctx, `SELECT jsonb_agg(to_jsonb(r) ORDER BY change_id) FROM configuration.advertising_cash_receipts r WHERE change_id IN($1,$2)`, originalA.ChangeID, originalB.ChangeID).Scan(&unchanged); err != nil || string(unchanged) != string(originalRows) {
		t.Fatal("netting rewrote original bank/publisher facts", err)
	}
	var debits int
	if err := root.QueryRow(ctx, `SELECT count(*) FROM configuration.advertising_cash_adjustments WHERE tenant_id=$1`, base.TenantID).Scan(&debits); err != nil || debits != 0 {
		t.Fatal("netting fabricated a bank debit", debits, err)
	}
	for _, statement := range []string{
		`UPDATE configuration.advertising_cash_nettings SET claims='{}'`,
		`DELETE FROM configuration.advertising_cash_nettings`,
		`TRUNCATE configuration.advertising_cash_nettings`,
		`INSERT INTO configuration.advertising_cash_netting_deductions SELECT * FROM configuration.advertising_cash_netting_deductions`,
	} {
		if _, err := pool.Exec(ctx, statement); err == nil {
			t.Fatal("restricted runtime changed immutable netting evidence", statement)
		}
	}
	for _, m := range all {
		if m.Service == "configuration" && m.Version == 27 {
			tx, err := root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			_, err = tx.Exec(ctx, m.Down)
			_ = tx.Rollback(ctx)
			if err == nil || !strings.Contains(err.Error(), "requires roll-forward") {
				t.Fatal("downgrade discarded netting history", err)
			}
		}
	}
	if _, err := json.Marshal(receipt); err != nil {
		t.Fatal(err)
	}
}
