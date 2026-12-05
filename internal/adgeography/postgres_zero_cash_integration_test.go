//go:build integration

package adgeography_test

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
	"github.com/yazhsab/planext4u-backend/internal/adgeography"
	"github.com/yazhsab/planext4u-backend/internal/adreconciliation"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

type evidenceFixture struct {
	remittance func(adcashevidence.Lookup) (adcashevidence.Remittance, error)
	movement   func(context.Context, adcashevidence.Lookup) (adcashevidence.BankMovement, error)
}

func (f evidenceFixture) ReadRemittance(_ context.Context, l adcashevidence.Lookup) (adcashevidence.Remittance, error) {
	return f.remittance(l)
}
func (f evidenceFixture) ReadBankMovement(c context.Context, l adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
	return f.movement(c, l)
}

type nettingEvidenceFixture struct {
	evidenceFixture
	netting func(context.Context, adcashevidence.Lookup) (adcashevidence.NettedRemittance, error)
}

func (f nettingEvidenceFixture) ReadNettedRemittance(c context.Context, l adcashevidence.Lookup) (adcashevidence.NettedRemittance, error) {
	return f.netting(c, l)
}
func newEvidence(reference string) evidenceFixture {
	return evidenceFixture{remittance: func(l adcashevidence.Lookup) (adcashevidence.Remittance, error) {
		return adcashevidence.Remittance{Scope: l.Scope, AuthorityID: "publisher-source", Reference: l.Reference, Currency: "INR", AmountMinor: 100000, FinalizedAt: time.Now().Add(-time.Hour), ObservedAt: time.Now(), EvidenceSHA256: strings.Repeat("a", 64)}, nil
	},
		movement: func(_ context.Context, l adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
			return adcashevidence.BankMovement{Scope: l.Scope, AuthorityID: "bank-source", Reference: l.Reference, RemittanceAuthorityID: "publisher-source", RemittanceReference: reference, Currency: "INR", AmountMinor: 100000, SettledAt: time.Now().Add(-time.Hour), ObservedAt: time.Now(), EvidenceSHA256: strings.Repeat("b", 64)}, nil
		}}
}

func requestScope(r adreconciliation.ZeroCashRequest) adcashevidence.Scope {
	return adcashevidence.Scope{TenantID: r.TenantID, CountryCode: r.CountryCode, Provider: r.Provider, PublisherID: r.PublisherID, SettlementAccountID: r.SettlementAccountID}
}

type zeroCashEvidenceFixture struct {
	nettingEvidenceFixture
	publisher func(context.Context, adcashevidence.Lookup) (adcashevidence.ZeroCashSettlement, error)
	account   func(context.Context, adcashevidence.Lookup) (adcashevidence.NonCashConfirmation, error)
}

func (f zeroCashEvidenceFixture) ReadZeroCashSettlement(c context.Context, l adcashevidence.Lookup) (adcashevidence.ZeroCashSettlement, error) {
	return f.publisher(c, l)
}
func (f zeroCashEvidenceFixture) ReadNonCashConfirmation(c context.Context, l adcashevidence.Lookup) (adcashevidence.NonCashConfirmation, error) {
	return f.account(c, l)
}

type zeroCashGeographicFixture struct {
	claims adcashevidence.GeographicClaims
}

func (f *zeroCashGeographicFixture) ReadGeographicAllocation(_ context.Context, _ adcashevidence.Lookup) (adcashevidence.GeographicAllocation, error) {
	digest, err := adcashevidence.GeographicFingerprint(f.claims)
	return adcashevidence.GeographicAllocation{GeographicClaims: f.claims, ObservedAt: time.Now(), EvidenceSHA256: digest}, err
}
func zeroCashSource(r adreconciliation.ZeroCashReceipt) adcashevidence.ZeroCashSource {
	return adcashevidence.ZeroCashSource{Kind: "ZERO_CASH_SETTLEMENT", PublisherAuthorityID: r.PublisherAuthorityID, PublisherSettlementReference: r.PublisherSettlementReference,
		AccountAuthorityID: r.AccountAuthorityID, AccountConfirmationReference: r.AccountConfirmationReference, PublisherEvidenceSHA256: r.PublisherEvidenceSHA256, AccountEvidenceSHA256: r.AccountEvidenceSHA256,
		GrossAmountMinor: r.GrossAmountMinor, PublisherFinalizedAtUS: r.PublisherFinalizedAt.UnixMicro(), AccountFinalizedAtUS: r.AccountFinalizedAt.UnixMicro()}
}
func zeroCashRecoveries(r adreconciliation.ZeroCashReceipt) []adcashevidence.ZeroCashRecovery {
	result := []adcashevidence.ZeroCashRecovery{}
	for _, d := range r.Deductions {
		result = append(result, adcashevidence.ZeroCashRecovery{Settlement: zeroCashSource(r), OriginalRemittanceReference: d.OriginalRemittanceReference, Reference: d.Reference, AmountMinor: d.AmountMinor, FinalizedAtUS: d.FinalizedAt.UnixMicro()})
	}
	return result
}

func TestPostgresZeroCashSettlementConservesCashAndOriginalEarnings(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "ADVERTISING_ZERO_CASH_DATABASE_TEST_URL")
	basePool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	cfg := basePool.Config()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	owner := integrationfixture.RuntimePool(t, ctx, root, "planext4u_configuration_owner")
	now := time.Now().UTC().Truncate(time.Microsecond)
	base := adreconciliation.ZeroCashRequest{TenantID: uuid.NewString(), CountryCode: "IN", RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Verify a fully offset independent settlement", Provider: "ADMOB", PublisherID: "zero-publisher", SettlementAccountID: "zero-account"}
	newRequest := func(publisher, account string) adreconciliation.ZeroCashRequest {
		r := base
		r.ChangeID = "change-" + strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
		r.PublisherSettlementReference, r.AccountConfirmationReference = publisher, account
		return r
	}
	guard := func(context.Context, pgx.Tx) error { return nil }
	originals := map[string]adreconciliation.Receipt{}
	for _, seed := range []struct {
		reference string
		amount    int64
	}{{"original-a", 100000}, {"original-b", 50000}} {
		r := newRequest(seed.reference, "bank-"+seed.reference)
		evidence := newEvidence(seed.reference)
		readP, readB := evidence.remittance, evidence.movement
		evidence.remittance = func(l adcashevidence.Lookup) (adcashevidence.Remittance, error) {
			v, e := readP(l)
			v.AmountMinor, v.FinalizedAt = seed.amount, now.Add(-10*time.Hour)
			return v, e
		}
		evidence.movement = func(c context.Context, l adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
			v, e := readB(c, l)
			v.AmountMinor, v.SettledAt = seed.amount, now.Add(-9*time.Hour)
			return v, e
		}
		receipt, err := adreconciliation.NewService(pool, evidence).Apply(ctx, adreconciliation.ApplyRequest{ChangeID: r.ChangeID, TenantID: r.TenantID, CountryCode: "IN", Provider: r.Provider, PublisherID: r.PublisherID, SettlementAccountID: r.SettlementAccountID, RequestedBy: r.RequestedBy, ApprovedBy: r.ApprovedBy, Reason: r.Reason, RemittanceReference: r.PublisherSettlementReference, BankMovementReference: r.AccountConfirmationReference}, guard, guard)
		if err != nil {
			t.Fatal(err)
		}
		originals[seed.reference] = receipt
	}
	var protectedCash string
	if err := root.QueryRow(ctx, `SELECT jsonb_agg(to_jsonb(r) ORDER BY change_id)::text FROM configuration.advertising_cash_receipts r`).Scan(&protectedCash); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if path == "" {
		path = "../../migrations"
	}
	all, err := migrations.Discover(path)
	if err != nil {
		t.Fatal(err)
	}
	var migration migrations.Migration
	var geographyMigration migrations.Migration
	var later []migrations.Migration
	for _, m := range all {
		if m.Service == "configuration" && m.Version == 29 {
			migration = m
		}
		if m.Service == "configuration" && m.Version == 30 {
			geographyMigration = m
		}
		if m.Service == "configuration" && m.Version > 30 {
			later = append(later, m)
		}
	}
	if migration.Up == "" {
		t.Fatal("non-cash accounting migration missing")
	}
	t.Run("unused-downgrade-and-reupgrade-preserve-historical-bank-cash", func(t *testing.T) {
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
		if geographyMigration.Up != "" {
			if _, err := tx.Exec(ctx, geographyMigration.Down); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := tx.Exec(ctx, migration.Down); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, migration.Up); err != nil {
			t.Fatal(err)
		}
		if geographyMigration.Up != "" {
			if _, err := tx.Exec(ctx, geographyMigration.Up); err != nil {
				t.Fatal(err)
			}
		}
		for _, m := range later {
			if _, err := tx.Exec(ctx, m.Up); err != nil {
				t.Fatal(err)
			}
		}
		var raw string
		if err := tx.QueryRow(ctx, `SELECT jsonb_agg(to_jsonb(r) ORDER BY change_id)::text FROM configuration.advertising_cash_receipts r`).Scan(&raw); err != nil || raw != protectedCash {
			t.Fatal("unused migration changed bank cash", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	})
	request := newRequest("zero-settlement-one", "zero-confirmation-one")
	claims := adcashevidence.ZeroCashClaims{Scope: requestScope(request), AuthorityID: "publisher-source", Reference: request.PublisherSettlementReference, Currency: "INR", AmountMinor: 0, GrossAmountMinor: 50000,
		FinalizedAt: now.Add(-6 * time.Hour).Add(999 * time.Nanosecond), Deductions: []adcashevidence.NettingDeduction{
			{OriginalRemittanceReference: "original-a", Reference: "zero-correction-a", AmountMinor: 40000, FinalizedAt: now.Add(-7 * time.Hour).Add(999 * time.Nanosecond)},
			{OriginalRemittanceReference: "original-b", Reference: "zero-correction-b", AmountMinor: 10000, FinalizedAt: now.Add(-7 * time.Hour)}}}
	var reads, finalized atomic.Int32
	var outage, badAccount, revoked, parallel atomic.Bool
	reader := zeroCashEvidenceFixture{nettingEvidenceFixture: nettingEvidenceFixture{evidenceFixture: newEvidence("unused-bank-cash")}}
	reader.publisher = func(_ context.Context, l adcashevidence.Lookup) (adcashevidence.ZeroCashSettlement, error) {
		reads.Add(1)
		if outage.Load() {
			return adcashevidence.ZeroCashSettlement{}, adcashevidence.ErrUnavailable
		}
		if !parallel.Load() && pool.Stat().AcquiredConns() != 0 {
			t.Error("publisher verification held the only owner connection")
		}
		v := claims
		v.Scope, v.Reference = l.Scope, l.Reference
		digest, err := adcashevidence.ZeroCashFingerprint(v)
		return adcashevidence.ZeroCashSettlement{ZeroCashClaims: v, ObservedAt: time.Now(), EvidenceSHA256: digest}, err
	}
	reader.account = func(_ context.Context, l adcashevidence.Lookup) (adcashevidence.NonCashConfirmation, error) {
		reads.Add(1)
		if outage.Load() {
			return adcashevidence.NonCashConfirmation{}, adcashevidence.ErrUnavailable
		}
		if !parallel.Load() && pool.Stat().AcquiredConns() != 0 {
			t.Error("account confirmation held the only owner connection")
		}
		digest, _ := adcashevidence.ZeroCashFingerprint(claims)
		v := adcashevidence.NonCashConfirmationClaims{Scope: l.Scope, AuthorityID: "bank-source", Reference: l.Reference, Basis: "FULLY_OFFSET_NO_TRANSFER", PublisherAuthorityID: "publisher-source", PublisherSettlementReference: claims.Reference, PublisherEvidenceSHA256: digest, Currency: "INR", CashAmountMinor: 0, FinalizedAt: claims.FinalizedAt.Add(time.Hour)}
		if badAccount.Load() {
			v.PublisherEvidenceSHA256 = strings.Repeat("d", 64)
		}
		digest, err := adcashevidence.NonCashConfirmationFingerprint(v)
		return adcashevidence.NonCashConfirmation{NonCashConfirmationClaims: v, ObservedAt: time.Now(), EvidenceSHA256: digest}, err
	}
	service := adreconciliation.NewService(pool, reader)
	finalize := func(context.Context, pgx.Tx) error { finalized.Add(1); return nil }
	state := func() string {
		t.Helper()
		var raw string
		if err := root.QueryRow(ctx, `SELECT jsonb_build_array(
 (SELECT jsonb_agg(to_jsonb(r) ORDER BY change_id) FROM configuration.advertising_cash_receipts r),
 (SELECT jsonb_agg(to_jsonb(r) ORDER BY change_id) FROM configuration.advertising_zero_cash_settlements r),
 (SELECT jsonb_agg(to_jsonb(r) ORDER BY change_id) FROM configuration.advertising_cash_change_claims r),
 (SELECT jsonb_agg(to_jsonb(r) ORDER BY authority_id,reference) FROM configuration.advertising_cash_source_claims r),
 (SELECT jsonb_agg(to_jsonb(r) ORDER BY settlement_change_id,reference) FROM configuration.advertising_zero_cash_recoveries r))::text`).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	unchanged := state()
	if err := service.ReadyZeroCash(ctx); err != nil {
		t.Fatal("restricted no-transfer readiness", err)
	}
	if err := adreconciliation.NewService(owner, reader).ReadyZeroCash(ctx); !errors.Is(err, adreconciliation.ErrForbidden) {
		t.Fatal("owner became runtime", err)
	}
	t.Run("missing-grants-and-fences-deny-both-zero-and-mixed-netting", func(t *testing.T) {
		for _, pair := range [][2]string{
			{`REVOKE INSERT ON configuration.advertising_zero_cash_settlements FROM planext4u_admin_runtime`, `GRANT INSERT ON configuration.advertising_zero_cash_settlements TO planext4u_admin_runtime`},
			{`REVOKE SELECT ON configuration.advertising_zero_cash_recoveries FROM planext4u_admin_runtime`, `GRANT SELECT ON configuration.advertising_zero_cash_recoveries TO planext4u_admin_runtime`},
			{`GRANT UPDATE(amount_minor) ON configuration.advertising_zero_cash_recoveries TO planext4u_admin_runtime`, `REVOKE UPDATE(amount_minor) ON configuration.advertising_zero_cash_recoveries FROM planext4u_admin_runtime`},
			{`ALTER TABLE configuration.advertising_zero_cash_settlements DISABLE TRIGGER advertising_zero_cash_validate`, `ALTER TABLE configuration.advertising_zero_cash_settlements ENABLE TRIGGER advertising_zero_cash_validate`},
			{`ALTER TABLE configuration.advertising_zero_cash_settlements DISABLE TRIGGER advertising_zero_cash_geographic_fence`, `ALTER TABLE configuration.advertising_zero_cash_settlements ENABLE TRIGGER advertising_zero_cash_geographic_fence`},
		} {
			if _, err := root.Exec(ctx, pair[0]); err != nil {
				t.Fatal(err)
			}
			probe := service.ReadyZeroCash(ctx)
			_, restore := root.Exec(ctx, pair[1])
			if restore != nil || !errors.Is(probe, adreconciliation.ErrForbidden) {
				t.Fatal("unsafe zero-cash source accepted", probe, restore)
			}
		}
	})
	t.Run("authorization-and-finalization-fail-without-money-effects", func(t *testing.T) {
		before := reads.Load()
		denied := func(context.Context, pgx.Tx) error { return adreconciliation.ErrForbidden }
		if _, err := service.ApplyZeroCash(ctx, request, denied, finalize); !errors.Is(err, adreconciliation.ErrForbidden) || reads.Load() != before {
			t.Fatal("unauthorized source read", err)
		}
		if _, err := service.ApplyZeroCash(ctx, request, guard, denied); !errors.Is(err, adreconciliation.ErrForbidden) || state() != unchanged {
			t.Fatal("failed finalization left accounting effects", err)
		}
		badAccount.Store(true)
		_, err := service.ApplyZeroCash(ctx, request, guard, finalize)
		badAccount.Store(false)
		if !errors.Is(err, adreconciliation.ErrEvidence) || state() != unchanged {
			t.Fatal("unrelated no-transfer acknowledgement reached the ledger", err)
		}
		currentGuard := func(context.Context, pgx.Tx) error {
			if revoked.Swap(true) {
				return adreconciliation.ErrForbidden
			}
			return nil
		}
		if _, err := service.ApplyZeroCash(ctx, request, currentGuard, finalize); !errors.Is(err, adreconciliation.ErrForbidden) || state() != unchanged {
			t.Fatal("revoked approval authority committed", err)
		}
	})
	var first adreconciliation.ZeroCashReceipt
	t.Run("final-no-transfer-settlement-reclassifies-earnings-without-bank-rows", func(t *testing.T) {
		first, err = service.ApplyZeroCash(ctx, request, guard, finalize)
		if err != nil || first.GrossAmountMinor != 50000 || len(first.Deductions) != 2 || first.SourceID == "" || finalized.Load() != 1 {
			t.Fatal("non-cash settlement failed", first, err)
		}
		var cashRows, debits, placeholders int
		var cashTotal, remaining int64
		if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM configuration.advertising_cash_receipts),(SELECT count(*) FROM configuration.advertising_cash_adjustments),(SELECT sum(amount_minor) FROM configuration.advertising_cash_receipts),(SELECT sum(b.remaining_minor) FROM configuration.advertising_cash_receipt_balances b JOIN configuration.advertising_accounting_receipts r ON r.change_id=b.original_change_id),(SELECT count(*) FROM configuration.advertising_geographic_revenue_sources WHERE tenant_id=$1 AND id=$2 AND NOT eligible)`, base.TenantID, first.SourceID).Scan(&cashRows, &debits, &cashTotal, &remaining, &placeholders); err != nil || cashRows != 2 || debits != 0 || cashTotal != 150000 || remaining != cashTotal || placeholders != 1 {
			t.Fatal("non-cash accounting omitted or fabricated money", cashRows, debits, cashTotal, remaining, placeholders, err)
		}
		var current int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM configuration.advertising_geographic_status WHERE tenant_id=$1 AND cash_current`, base.TenantID).Scan(&current); err != nil || current != 0 {
			t.Fatal("non-cash recoveries authorized stale geography", current, err)
		}
	})
	t.Run("committed-recovery-works-during-source-outage-and-still-checks-authority", func(t *testing.T) {
		before := reads.Load()
		outage.Store(true)
		replay, err := service.ApplyZeroCash(ctx, request, guard, finalize)
		if err != nil || !reflect.DeepEqual(replay, first) || reads.Load() != before || finalized.Load() != 1 {
			t.Fatal("committed non-cash recovery repeated effects", replay, err)
		}
		if _, err := service.ApplyZeroCash(ctx, request, func(context.Context, pgx.Tx) error { return adreconciliation.ErrForbidden }, finalize); !errors.Is(err, adreconciliation.ErrForbidden) {
			t.Fatal("recovery bypassed current authority", err)
		}
		outage.Store(false)
		changed := request
		changed.Reason = "Changed approval reason for same command"
		if _, err := service.ApplyZeroCash(ctx, changed, guard, finalize); !errors.Is(err, adreconciliation.ErrConflict) {
			t.Fatal("changed request reused approval", err)
		}
	})
	geoProof := &zeroCashGeographicFixture{}
	geography, err := adgeography.NewService(pool, geoProof, "zero-geographic-authority")
	if err != nil {
		t.Fatal(err)
	}
	if err := geography.Ready(ctx); err != nil {
		t.Fatal("complete non-cash geography readiness", err)
	}
	allocate := func(original string, revision int64, proof adcashevidence.GeographicClaims) (adgeography.Receipt, error) {
		proof.Scope, proof.AuthorityID, proof.Basis, proof.BasisReference, proof.Currency, proof.FinalizedAt = requestScope(base), "zero-geographic-authority", "VERIFIED_GEOGRAPHIC_REVENUE", "independent-zero-geographic-ledger", "INR", now.Add(-time.Minute)
		proof.Reference = "geo-" + strings.ReplaceAll(uuid.NewString(), "-", "")
		geoProof.claims = proof
		return geography.Apply(ctx, adgeography.Request{ChangeID: newRequest("unused", "unused").ChangeID, TenantID: base.TenantID, Country: "IN", OriginalChangeID: original, ExpectedRevision: revision,
			RequestedBy: base.RequestedBy, ApprovedBy: base.ApprovedBy, Reason: base.Reason, AuthorityID: proof.AuthorityID, Reference: proof.Reference}, guard, guard)
	}
	firstSource := zeroCashSource(first)
	firstProof := adcashevidence.GeographicClaims{Original: adcashevidence.CashSource{}, ZeroCashOriginal: &firstSource,
		ZeroCashRecoveries: &adcashevidence.GeographicZeroCashRecoveries{Incoming: zeroCashRecoveries(first), Outgoing: []adcashevidence.ZeroCashRecovery{}}, NetAmountMinor: 50000,
		Lines: []adcashevidence.GeographicLine{{PostalCode: "600001", AmountMinor: 30000}, {PostalCode: "600002", AmountMinor: 20000}}}
	t.Run("independent-geography-recognizes-non-cash-and-current-original-earnings", func(t *testing.T) {
		for _, name := range []string{"original-a", "original-b"} {
			original := originals[name]
			proof := adcashevidence.GeographicClaims{Original: adcashevidence.CashSource{RemittanceAuthorityID: original.RemittanceAuthorityID, RemittanceReference: original.RemittanceReference, BankAuthorityID: original.BankAuthorityID, BankMovementReference: original.BankMovementReference, AmountMinor: original.AmountMinor}, ZeroCashRecoveries: &adcashevidence.GeographicZeroCashRecoveries{Incoming: []adcashevidence.ZeroCashRecovery{}, Outgoing: []adcashevidence.ZeroCashRecovery{}}}
			for _, recovery := range zeroCashRecoveries(first) {
				if recovery.OriginalRemittanceReference == name {
					proof.ZeroCashRecoveries.Outgoing = append(proof.ZeroCashRecoveries.Outgoing, recovery)
					proof.NetAmountMinor = original.AmountMinor - recovery.AmountMinor
				}
			}
			proof.Lines = []adcashevidence.GeographicLine{{PostalCode: "600001", AmountMinor: proof.NetAmountMinor}}
			if _, err := allocate(original.ChangeID, 0, proof); err != nil {
				t.Fatal("original cash did not bind exact non-cash recovery", name, err)
			}
		}
		if v, err := allocate(first.ChangeID, 0, firstProof); err != nil || v.NetAmountMinor != 50000 || len(v.Lines) != 2 {
			t.Fatal("non-cash geographic attribution failed", v, err)
		}
		var earned int64
		var eligible, incomplete int
		if err := pool.QueryRow(ctx, `SELECT sum(revenue_minor),count(*) FILTER(WHERE eligible),count(*) FILTER(WHERE NOT eligible) FROM configuration.advertising_geographic_revenue_sources WHERE tenant_id=$1`, base.TenantID).Scan(&earned, &eligible, &incomplete); err != nil || earned != 150000 || eligible != 4 || incomplete != 0 {
			t.Fatal("franchise projection omitted non-cash earnings or counted extra cash", earned, eligible, incomplete, err)
		}
	})
	t.Run("same-money-with-unrelated-confirmation-is-rejected-by-owner", func(t *testing.T) {
		copy := firstProof
		source := *copy.ZeroCashOriginal
		source.AccountEvidenceSHA256 = strings.Repeat("e", 64)
		copy.ZeroCashOriginal = &source
		copy.ZeroCashRecoveries = &adcashevidence.GeographicZeroCashRecoveries{Incoming: append([]adcashevidence.ZeroCashRecovery{}, firstProof.ZeroCashRecoveries.Incoming...), Outgoing: []adcashevidence.ZeroCashRecovery{}}
		for i := range copy.ZeroCashRecoveries.Incoming {
			copy.ZeroCashRecoveries.Incoming[i].Settlement = source
		}
		if _, err := allocate(first.ChangeID, 1, copy); !errors.Is(err, adgeography.ErrEvidence) {
			t.Fatal("same amount reauthorized different no-transfer evidence", err)
		}
	})
	t.Run("damaged-recovery-lineage-invalidates-both-source-kinds", func(t *testing.T) {
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `ALTER TABLE configuration.advertising_zero_cash_recoveries DISABLE TRIGGER USER`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM configuration.advertising_zero_cash_recoveries WHERE settlement_change_id=$1 AND reference='zero-correction-a'`, first.ChangeID); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{first.ChangeID, originals["original-a"].ChangeID} {
			var current, unsupported bool
			if err := tx.QueryRow(ctx, `SELECT cash_current,configuration.advertising_recovery_facts($1,'IN',$2)?'unsupported' FROM configuration.advertising_geographic_status WHERE original_change_id=$2`, base.TenantID, id).Scan(&current, &unsupported); err != nil || current || !unsupported {
				t.Fatal("damaged non-cash lineage left eligible money", current, unsupported, err)
			}
		}
	})
	t.Run("used-geographic-non-cash-proof-refuses-downgrade", func(t *testing.T) {
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, geographyMigration.Down); err == nil {
			t.Fatal("geographic zero-cash evidence was removed")
		}
	})
	t.Run("used-downgrade-cannot-delete-accounting-history", func(t *testing.T) {
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, migration.Down); err == nil {
			t.Fatal("used non-cash history was removed")
		}
	})
	t.Run("over-recovery-duplicate-reference-and-foreign-original-leave-no-effects", func(t *testing.T) {
		before := state()
		saved := claims
		defer func() { claims = saved }()
		for _, tc := range []struct {
			name, original, reference string
			amount                    int64
			country                   string
		}{
			{"over recovery", "original-a", "excess-correction", 60001, "IN"},
			{"duplicate correction", "original-a", "zero-correction-a", 1, "IN"},
			{"missing original", "missing-original", "missing-correction", 1, "IN"},
			{"foreign scope", "original-a", "foreign-correction", 1, "NG"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := newRequest("zero-rejected-"+strings.ReplaceAll(tc.name, " ", "-"), "confirmation-rejected-"+strings.ReplaceAll(tc.name, " ", "-"))
				r.CountryCode = tc.country
				claims = saved
				claims.Reference = r.PublisherSettlementReference
				claims.GrossAmountMinor = tc.amount
				claims.Deductions = []adcashevidence.NettingDeduction{{OriginalRemittanceReference: tc.original, Reference: tc.reference, AmountMinor: tc.amount, FinalizedAt: now.Add(-7 * time.Hour)}}
				if _, err := service.ApplyZeroCash(ctx, r, guard, finalize); err == nil || state() != before {
					t.Fatal("invalid non-cash recovery changed financial state", err)
				}
			})
		}
	})
	t.Run("zero-to-zero-and-later-positive-cash-recovery-conserve-the-entire-ledger", func(t *testing.T) {
		r := newRequest("zero-settlement-two", "zero-confirmation-two")
		claims.Reference, claims.GrossAmountMinor, claims.FinalizedAt = r.PublisherSettlementReference, 20000, now.Add(-3*time.Hour)
		claims.Deductions = []adcashevidence.NettingDeduction{{OriginalRemittanceReference: request.PublisherSettlementReference, Reference: "zero-to-zero", AmountMinor: 15000, FinalizedAt: now.Add(-4 * time.Hour)}, {OriginalRemittanceReference: "original-a", Reference: "cash-to-zero", AmountMinor: 5000, FinalizedAt: now.Add(-4 * time.Hour)}}
		second, err := service.ApplyZeroCash(ctx, r, guard, finalize)
		if err != nil {
			t.Fatal("later non-cash recovery", err)
		}
		cashRequest := adreconciliation.ApplyRequest{ChangeID: newRequest("unused", "unused").ChangeID, TenantID: base.TenantID, CountryCode: "IN", RequestedBy: base.RequestedBy, ApprovedBy: base.ApprovedBy, Reason: base.Reason, Provider: base.Provider, PublisherID: base.PublisherID, SettlementAccountID: base.SettlementAccountID, RemittanceReference: "later-net-cash", BankMovementReference: "later-bank-credit"}
		reader.netting = func(_ context.Context, l adcashevidence.Lookup) (adcashevidence.NettedRemittance, error) {
			v := adcashevidence.NettedRemittanceClaims{Scope: l.Scope, AuthorityID: "publisher-source", Reference: l.Reference, Currency: "INR", AmountMinor: 30000, GrossAmountMinor: 50000, FinalizedAt: now.Add(-30 * time.Minute), Deductions: []adcashevidence.NettingDeduction{{OriginalRemittanceReference: request.PublisherSettlementReference, Reference: "later-cash-first-zero", AmountMinor: 10000, FinalizedAt: now.Add(-time.Hour)}, {OriginalRemittanceReference: r.PublisherSettlementReference, Reference: "later-cash-second-zero", AmountMinor: 10000, FinalizedAt: now.Add(-time.Hour)}}}
			digest, err := adcashevidence.NettedRemittanceFingerprint(v)
			return adcashevidence.NettedRemittance{NettedRemittanceClaims: v, ObservedAt: time.Now(), EvidenceSHA256: digest}, err
		}
		reader.movement = func(_ context.Context, l adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
			return adcashevidence.BankMovement{Scope: l.Scope, AuthorityID: "bank-source", Reference: l.Reference, RemittanceAuthorityID: "publisher-source", RemittanceReference: cashRequest.RemittanceReference, Currency: "INR", AmountMinor: 30000, SettledAt: now.Add(-15 * time.Minute), ObservedAt: time.Now(), EvidenceSHA256: strings.Repeat("a", 64)}, nil
		}
		netted, err := adreconciliation.NewService(pool, reader).ApplyNettedDeposit(ctx, cashRequest, guard, finalize)
		if err != nil || netted.GrossAmountMinor != 50000 || netted.AmountMinor != 30000 {
			t.Fatal("positive cash cannot recover non-cash earnings", netted, err)
		}
		var actual, remaining int64
		var lines int
		if err := pool.QueryRow(ctx, `SELECT (SELECT sum(amount_minor) FROM configuration.advertising_cash_receipts),(SELECT sum(b.remaining_minor) FROM configuration.advertising_cash_receipt_balances b JOIN configuration.advertising_accounting_receipts r ON r.change_id=b.original_change_id),(SELECT count(*) FROM configuration.advertising_zero_cash_recoveries)`).Scan(&actual, &remaining, &lines); err != nil || actual != 180000 || remaining != actual || lines != 6 {
			t.Fatal("mixed zero and positive settlements created or lost cash", actual, remaining, lines, err)
		}
		var gross int64
		if err := pool.QueryRow(ctx, `SELECT gross_amount_minor FROM configuration.advertising_cash_accounting_balances WHERE original_change_id=$1`, cashRequest.ChangeID).Scan(&gross); err != nil || gross != 50000 {
			t.Fatal("cash history omitted recovered non-cash earnings", gross, err)
		}
		cashSource := adcashevidence.CashSource{RemittanceAuthorityID: netted.RemittanceAuthorityID, RemittanceReference: netted.RemittanceReference, BankAuthorityID: netted.BankAuthorityID, BankMovementReference: netted.BankMovementReference, AmountMinor: netted.AmountMinor}
		cashRecoveries := []adcashevidence.NettingRecovery{}
		for _, d := range netted.Deductions {
			cashRecoveries = append(cashRecoveries, adcashevidence.NettingRecovery{Deposit: cashSource, RemittanceEvidenceSHA256: netted.RemittanceEvidenceSHA256, BankEvidenceSHA256: netted.BankEvidenceSHA256,
				OriginalRemittanceReference: d.OriginalRemittanceReference, Reference: d.Reference, AmountMinor: d.AmountMinor, FinalizedAtUS: d.FinalizedAt.UnixMicro(), DepositFinalizedAtUS: netted.RemittanceFinalizedAt.UnixMicro(), DepositSettledAtUS: netted.BankSettledAt.UnixMicro()})
		}
		firstCurrent := (adcashevidence.GeographicAllocation{GeographicClaims: firstProof}).CanonicalClaims()
		firstCurrent.Netting = &adcashevidence.GeographicNetting{Incoming: []adcashevidence.NettingRecovery{}, Outgoing: []adcashevidence.NettingRecovery{cashRecoveries[0]}}
		for _, recovery := range zeroCashRecoveries(second) {
			if recovery.OriginalRemittanceReference == first.PublisherSettlementReference {
				firstCurrent.ZeroCashRecoveries.Outgoing = append(firstCurrent.ZeroCashRecoveries.Outgoing, recovery)
			}
		}
		firstCurrent.NetAmountMinor, firstCurrent.Lines[0].AmountMinor, firstCurrent.Lines[1].AmountMinor = 25000, 15000, 10000
		if _, err := allocate(first.ChangeID, 1, firstCurrent); err != nil {
			t.Fatal("complete mixed later recoveries did not reauthorize the original non-cash source", err)
		}
		secondSource := zeroCashSource(second)
		secondProof := adcashevidence.GeographicClaims{ZeroCashOriginal: &secondSource, Netting: &adcashevidence.GeographicNetting{Incoming: []adcashevidence.NettingRecovery{}, Outgoing: []adcashevidence.NettingRecovery{cashRecoveries[1]}},
			ZeroCashRecoveries: &adcashevidence.GeographicZeroCashRecoveries{Incoming: zeroCashRecoveries(second), Outgoing: []adcashevidence.ZeroCashRecovery{}}, NetAmountMinor: 10000, Lines: []adcashevidence.GeographicLine{{PostalCode: "600001", AmountMinor: 10000}}}
		if _, err := allocate(second.ChangeID, 0, secondProof); err != nil {
			t.Fatal("new non-cash source did not bind zero-to-zero and later bank recovery", err)
		}
		if _, err := allocate(netted.ChangeID, 0, adcashevidence.GeographicClaims{Original: cashSource, Netting: &adcashevidence.GeographicNetting{Incoming: cashRecoveries, Outgoing: []adcashevidence.NettingRecovery{}}, NetAmountMinor: 50000, Lines: []adcashevidence.GeographicLine{{PostalCode: "600001", AmountMinor: 50000}}}); err != nil {
			t.Fatal("new bank credit lost recovered non-cash basis", err)
		}
		a := originals["original-a"]
		outgoing := []adcashevidence.ZeroCashRecovery{}
		for _, recovery := range append(zeroCashRecoveries(first), zeroCashRecoveries(second)...) {
			if recovery.OriginalRemittanceReference == a.RemittanceReference {
				outgoing = append(outgoing, recovery)
			}
		}
		if _, err := allocate(a.ChangeID, 1, adcashevidence.GeographicClaims{Original: adcashevidence.CashSource{RemittanceAuthorityID: a.RemittanceAuthorityID, RemittanceReference: a.RemittanceReference, BankAuthorityID: a.BankAuthorityID, BankMovementReference: a.BankMovementReference, AmountMinor: a.AmountMinor},
			ZeroCashRecoveries: &adcashevidence.GeographicZeroCashRecoveries{Incoming: []adcashevidence.ZeroCashRecovery{}, Outgoing: outgoing}, NetAmountMinor: 55000, Lines: []adcashevidence.GeographicLine{{PostalCode: "600001", AmountMinor: 55000}}}); err != nil {
			t.Fatal("original bank earnings did not bind both no-transfer corrections", err)
		}
		var earned int64
		var incomplete int
		if err := pool.QueryRow(ctx, `SELECT sum(revenue_minor),count(*) FILTER(WHERE NOT eligible) FROM configuration.advertising_geographic_revenue_sources WHERE tenant_id=$1`, base.TenantID).Scan(&earned, &incomplete); err != nil || earned != 180000 || incomplete != 0 {
			t.Fatal("complete mixed proofs created or omitted earned value", earned, incomplete, err)
		}
	})
	t.Run("concurrent-exact-settlement-has-one-approval-and-one-recovery", func(t *testing.T) {
		r := newRequest("parallel-zero", "parallel-confirmation")
		claims.Reference, claims.GrossAmountMinor, claims.FinalizedAt = r.PublisherSettlementReference, 10000, now.Add(-10*time.Minute)
		claims.Deductions = []adcashevidence.NettingDeduction{{OriginalRemittanceReference: "original-a", Reference: "parallel-recovery", AmountMinor: 10000, FinalizedAt: now.Add(-12 * time.Minute)}}
		// Confirmation follows the publisher but remains historical.
		accountRead := reader.account
		reader.account = func(c context.Context, l adcashevidence.Lookup) (adcashevidence.NonCashConfirmation, error) {
			v, e := accountRead(c, l)
			v.FinalizedAt = now.Add(-5 * time.Minute)
			v.EvidenceSHA256, _ = adcashevidence.NonCashConfirmationFingerprint(v.NonCashConfirmationClaims)
			return v, e
		}
		s := adreconciliation.NewService(pool, reader)
		parallel.Store(true)
		defer parallel.Store(false)
		before := finalized.Load()
		var wg sync.WaitGroup
		results := make(chan adreconciliation.ZeroCashReceipt, 2)
		failures := make(chan error, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); v, e := s.ApplyZeroCash(ctx, r, guard, finalize); results <- v; failures <- e }()
		}
		wg.Wait()
		close(results)
		close(failures)
		for err := range failures {
			if err != nil {
				t.Fatal("concurrent exact retry failed", err)
			}
		}
		var prior *adreconciliation.ZeroCashReceipt
		for v := range results {
			if prior != nil && !reflect.DeepEqual(*prior, v) {
				t.Fatal("concurrent recovery returned different receipt")
			}
			copy := v
			prior = &copy
		}
		if finalized.Load() != before+1 {
			t.Fatal("concurrent retry repeated approval", finalized.Load()-before)
		}
	})
	t.Run("scoped-non-cash-pages-preserve-cursors-and-reject-cross-source-cursors", func(t *testing.T) {
		firstPage, err := service.ListZeroCash(ctx, base.TenantID, "IN", "", 1, guard)
		if err != nil || len(firstPage) != 1 || firstPage[0].PublisherSettlementReference != "parallel-zero" {
			t.Fatal("newest scoped non-cash page was lost", firstPage, err)
		}
		older, err := service.ListZeroCash(ctx, base.TenantID, "IN", firstPage[0].ChangeID, 1, guard)
		if err != nil || len(older) != 1 || older[0].ChangeID == firstPage[0].ChangeID || older[0].PublisherSettlementReference != "zero-settlement-two" {
			t.Fatal("scoped non-cash cursor repeated or omitted a settlement", older, err)
		}
		if _, err := service.ListZeroCash(ctx, uuid.NewString(), "IN", firstPage[0].ChangeID, 1, guard); !errors.Is(err, adreconciliation.ErrInvalid) {
			t.Fatal("foreign tenant used a private cursor", err)
		}
		if _, err := service.ListZeroCash(ctx, base.TenantID, "IN", originals["original-a"].ChangeID, 1, guard); !errors.Is(err, adreconciliation.ErrInvalid) {
			t.Fatal("a bank receipt was accepted as a non-cash cursor", err)
		}
		if got, err := service.ListZeroCash(ctx, base.TenantID, "NG", "", 1, guard); err != nil || len(got) != 0 {
			t.Fatal("foreign country read non-cash history", got, err)
		}
	})
	var raw string
	if err := root.QueryRow(ctx, `SELECT jsonb_agg(to_jsonb(r) ORDER BY change_id)::text FROM configuration.advertising_cash_receipts r WHERE remittance_reference IN('original-a','original-b')`).Scan(&raw); err != nil || raw != protectedCash {
		t.Fatal("later non-cash history rewrote original bank receipts", err)
	}
}
