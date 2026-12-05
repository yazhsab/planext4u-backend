//go:build integration

package adgeography_test

import (
	"context"
	"encoding/json"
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

type splitDebitEvidenceFixture struct {
	evidenceFixture
	publisher adcashevidence.PublisherAdjustment
	bank      adcashevidence.BankDebit
	reads     *atomic.Int64
	outage    *atomic.Bool
	onBank    func()
}

func (f splitDebitEvidenceFixture) ReadPublisherAdjustment(context.Context, adcashevidence.Lookup) (adcashevidence.PublisherAdjustment, error) {
	if f.reads != nil {
		f.reads.Add(1)
	}
	if f.outage != nil && f.outage.Load() {
		return adcashevidence.PublisherAdjustment{}, adcashevidence.ErrUnavailable
	}
	return f.publisher, nil
}
func (f splitDebitEvidenceFixture) ReadBankDebit(context.Context, adcashevidence.Lookup) (adcashevidence.BankDebit, error) {
	if f.reads != nil {
		f.reads.Add(1)
	}
	if f.outage != nil && f.outage.Load() {
		return adcashevidence.BankDebit{}, adcashevidence.ErrUnavailable
	}
	if f.onBank != nil {
		f.onBank()
	}
	return f.bank, nil
}
func splitDebitWitness(v adreconciliation.SplitCreditAdjustmentReceipt) adcashevidence.SplitCreditDebit {
	return adcashevidence.SplitCreditDebit{Debit: adcashevidence.CashSource{RemittanceAuthorityID: v.RemittanceAuthorityID, RemittanceReference: v.RemittanceReference, BankAuthorityID: v.BankAuthorityID, BankMovementReference: v.BankMovementReference, AmountMinor: v.AmountMinor}, OriginalTransferReference: v.OriginalTransferReference, OriginalBankMovementReference: v.OriginalBankMovementReference,
		PublisherEvidenceSHA256: v.RemittanceEvidenceSHA256, BankEvidenceSHA256: v.BankEvidenceSHA256, PublisherFinalizedAtUS: v.RemittanceFinalizedAt.UnixMicro(), BankSettledAtUS: v.BankSettledAt.UnixMicro()}
}

func TestPostgresSplitCreditPhysicalDebitsConserveCashAndGeographicAuthority(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "ADVERTISING_SPLIT_DEBITS_DATABASE_TEST_URL")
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
	parentAt := now.Add(-5 * time.Hour).Add(789 * time.Nanosecond)
	scope := adcashevidence.Scope{TenantID: uuid.NewString(), CountryCode: "IN", Provider: "ADMOB", PublisherID: "india-physical-debit-publisher", SettlementAccountID: "india-physical-debit-account"}
	requester, approver := uuid.NewString(), uuid.NewString()
	change := func() string { return "change-" + strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "") }
	guard := func(context.Context, pgx.Tx) error { return nil }
	r := adreconciliation.SplitCreditRequest{ChangeID: change(), TenantID: scope.TenantID, CountryCode: "IN", Provider: scope.Provider, PublisherID: scope.PublisherID, SettlementAccountID: scope.SettlementAccountID, RequestedBy: requester, ApprovedBy: approver, Reason: "Verify physical debits against actual India split credits", PublisherRemittanceReference: "physical-original-remittance", AccountConfirmationReference: "physical-original-confirmation"}
	p := adcashevidence.SplitRemittanceClaims{Scope: scope, AuthorityID: "publisher-source", Reference: r.PublisherRemittanceReference, Currency: "INR", AmountMinor: 100000, GrossAmountMinor: 100000, FinalizedAt: parentAt, Deductions: []adcashevidence.NettingDeduction{},
		Transfers: []adcashevidence.SplitTransfer{{Reference: "physical-transfer-a", AmountMinor: 60000, IssuedAt: parentAt.Add(-time.Hour)}, {Reference: "physical-transfer-b", AmountMinor: 40000, IssuedAt: parentAt}}}
	ph, _ := adcashevidence.SplitRemittanceFingerprint(p)
	b := adcashevidence.SplitCreditConfirmationClaims{Scope: scope, AuthorityID: "bank-source", Reference: r.AccountConfirmationReference, PublisherAuthorityID: p.AuthorityID, PublisherRemittanceReference: p.Reference, PublisherEvidenceSHA256: ph, Currency: "INR", AmountMinor: 100000, FinalizedAt: parentAt.Add(time.Hour),
		Credits: []adcashevidence.SplitCredit{{TransferReference: "physical-transfer-a", BankMovementReference: "physical-credit-a", AmountMinor: 60000, SettledAt: parentAt.Add(-30 * time.Minute)}, {TransferReference: "physical-transfer-b", BankMovementReference: "physical-credit-b", AmountMinor: 40000, SettledAt: parentAt.Add(30 * time.Minute)}}}
	parent, err := adreconciliation.NewService(pool, geographicSplitEvidenceFixture{evidenceFixture: newEvidence("unused"), publisher: p, account: b}).ApplySplitCredits(ctx, r, guard, guard)
	if err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int64
	var outage atomic.Bool
	makeDebit := func(name string, amount int64, credit int) (adreconciliation.ApplyAdjustmentRequest, splitDebitEvidenceFixture) {
		req := adreconciliation.ApplyAdjustmentRequest{OriginalChangeID: parent.ChangeID, ApplyRequest: adreconciliation.ApplyRequest{ChangeID: change(), TenantID: scope.TenantID, CountryCode: "IN", Provider: scope.Provider, PublisherID: scope.PublisherID, SettlementAccountID: scope.SettlementAccountID, RequestedBy: requester, ApprovedBy: approver, Reason: "Approve independently verified physical split bank debit", RemittanceReference: "physical-adjustment:" + name, BankMovementReference: "physical-debit:" + name}}
		pub := adcashevidence.PublisherAdjustment{Remittance: adcashevidence.Remittance{Scope: scope, AuthorityID: "publisher-source", Reference: req.RemittanceReference, Currency: "INR", AmountMinor: amount, FinalizedAt: now.Add(-2 * time.Hour).Add(789 * time.Nanosecond), ObservedAt: now}, OriginalRemittanceReference: p.Reference}
		bank := adcashevidence.BankDebit{BankMovement: adcashevidence.BankMovement{Scope: scope, AuthorityID: "bank-source", Reference: req.BankMovementReference, RemittanceAuthorityID: pub.AuthorityID, RemittanceReference: pub.Reference, Currency: "INR", AmountMinor: amount, SettledAt: now.Add(-90 * time.Minute).Add(789 * time.Nanosecond), ObservedAt: now}, OriginalBankMovementReference: b.Credits[credit].BankMovementReference}
		pub.EvidenceSHA256, _ = adcashevidence.PublisherAdjustmentFingerprint(pub.CanonicalClaims())
		bank.EvidenceSHA256, _ = adcashevidence.BankDebitFingerprint(bank.CanonicalClaims())
		return req, splitDebitEvidenceFixture{evidenceFixture: newEvidence("unused"), publisher: pub, bank: bank, reads: &reads, outage: &outage, onBank: func() {
			if pool.Stat().AcquiredConns() != 0 {
				t.Error("bank lookup held the only database connection")
			}
		}}
	}
	req, proof := makeDebit("first", 25000, 0)
	service := adreconciliation.NewService(pool, proof)
	if err := service.ReadySplitCreditAdjustments(ctx); err != nil || reads.Load() != 0 {
		t.Fatal("restricted physical-debit readiness", err, reads.Load())
	}
	if err := adreconciliation.NewService(owner, proof).ReadySplitCreditAdjustments(ctx); !errors.Is(err, adreconciliation.ErrForbidden) {
		t.Fatal("owner pool accepted runtime authority", err)
	}
	snapshot := func() string {
		t.Helper()
		var s string
		if err := root.QueryRow(ctx, `SELECT jsonb_build_array(
 (SELECT jsonb_agg(to_jsonb(s) ORDER BY change_id) FROM configuration.advertising_split_credit_adjustments s),
 (SELECT jsonb_agg(to_jsonb(s) ORDER BY change_id) FROM configuration.advertising_split_credit_debit_claims s),
 (SELECT jsonb_agg(to_jsonb(s) ORDER BY change_id) FROM configuration.advertising_cash_change_claims s),
 (SELECT jsonb_agg(to_jsonb(s) ORDER BY authority_id,reference) FROM configuration.advertising_cash_source_claims s),
 (SELECT jsonb_agg(to_jsonb(s) ORDER BY change_id) FROM configuration.advertising_cash_receipts s))::text`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := snapshot()
	var migration migrations.Migration
	var later []migrations.Migration
	path := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if path == "" {
		path = "../../migrations"
	}
	all, err := migrations.Discover(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range all {
		if m.Service == "configuration" && m.Version == 33 {
			migration = m
		}
		if m.Service == "configuration" && m.Version > 33 {
			later = append(later, m)
		}
	}
	if migration.Up == "" {
		t.Fatal("physical split debit migration missing")
	}
	t.Run("independent-python-hashes-and-nanoseconds-agree-with-postgres", func(t *testing.T) {
		raw, err := os.ReadFile("../adcashevidence/testdata/split_debit_vectors.json")
		if err != nil {
			t.Fatal(err)
		}
		var v struct {
			Publisher    json.RawMessage `json:"publisher_claims"`
			PublisherSHA string          `json:"publisher_sha256"`
			Bank         json.RawMessage `json:"bank_claims"`
			BankSHA      string          `json:"bank_sha256"`
		}
		if err = json.Unmarshal(raw, &v); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			raw  json.RawMessage
			bank bool
			want string
		}{{v.Publisher, false, v.PublisherSHA}, {v.Bank, true, v.BankSHA}} {
			var got string
			if err := owner.QueryRow(ctx, `SELECT configuration.advertising_split_debit_claims_sha256($1::jsonb,$2)`, tc.raw, tc.bank).Scan(&got); err != nil || got != tc.want {
				t.Fatal(got, tc.want, err)
			}
		}
		var exact bool
		if err := owner.QueryRow(ctx, `SELECT configuration.advertising_split_debit_utc_nanos('2025-11-20T10:15:00.123456789Z')=1763633700123456789::numeric`).Scan(&exact); err != nil || !exact {
			t.Fatal("nanoseconds were rounded", exact, err)
		}
	})
	t.Run("unused-down-and-up-preserve-original-bank-evidence", func(t *testing.T) {
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		for i := len(later) - 1; i >= 0; i-- {
			if _, err = tx.Exec(ctx, later[i].Down); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = tx.Exec(ctx, migration.Down); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, migration.Up); err != nil {
			t.Fatal(err)
		}
		for _, m := range later {
			if _, err = tx.Exec(ctx, m.Up); err != nil {
				t.Fatal(err)
			}
		}
		if err = tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if snapshot() != before {
			t.Fatal("unused migration rewrote financial history")
		}
	})
	if t.Failed() {
		return
	}
	t.Run("current-guard-and-finalizer-rollback-are-atomic", func(t *testing.T) {
		if _, err := service.ApplySplitCreditAdjustment(ctx, req, func(context.Context, pgx.Tx) error { return adreconciliation.ErrForbidden }, guard); !errors.Is(err, adreconciliation.ErrForbidden) || reads.Load() != 0 {
			t.Fatal(err, reads.Load())
		}
		failed := errors.New("independent audit finalizer outage")
		if _, err := service.ApplySplitCreditAdjustment(ctx, req, guard, func(context.Context, pgx.Tx) error { return failed }); !errors.Is(err, failed) {
			t.Fatal(err)
		}
		revoked := false
		if _, err := service.ApplySplitCreditAdjustment(ctx, req, func(context.Context, pgx.Tx) error {
			if revoked {
				return adreconciliation.ErrForbidden
			}
			return nil
		}, func(context.Context, pgx.Tx) error { revoked = true; return nil }); !errors.Is(err, adreconciliation.ErrForbidden) {
			t.Fatal(err)
		}
		if snapshot() != before {
			t.Fatal("rejected debit changed source claims, child capacity or earnings")
		}
	})
	first, err := service.ApplySplitCreditAdjustment(ctx, req, guard, guard)
	if err != nil {
		t.Fatal(err)
	}
	debits := []adcashevidence.SplitCreditDebit{splitDebitWitness(first)}
	geoReader := &zeroCashGeographicFixture{}
	geo, err := adgeography.NewService(pool, geoReader, "physical-geographic-authority")
	if err != nil {
		t.Fatal(err)
	}
	parentSource := geographicSplitSource(parent)
	allocation := adcashevidence.GeographicClaims{Scope: scope, AuthorityID: "physical-geographic-authority", Reference: "physical-allocation-one", Basis: "VERIFIED_GEOGRAPHIC_REVENUE", BasisReference: "independent-india-physical-debit-attribution", Currency: "INR", SplitCreditOriginal: &parentSource, SplitCreditDebits: debits, Adjustments: []adcashevidence.CashSource{}, NetAmountMinor: 75000, Lines: []adcashevidence.GeographicLine{{PostalCode: "600001", AmountMinor: 45000}, {PostalCode: "600002", AmountMinor: 30000}}, FinalizedAt: now.Add(-time.Minute)}
	geoRequest := adgeography.Request{ChangeID: change(), OriginalChangeID: parent.ChangeID, TenantID: scope.TenantID, Country: "IN", RequestedBy: requester, ApprovedBy: approver, Reason: "Approve complete split credit and physical bank debit witnesses", AuthorityID: allocation.AuthorityID, Reference: allocation.Reference}
	approveGeo := func(amount int64) (adgeography.Receipt, error) {
		allocation.Reference = "geo-" + uuid.NewString()
		allocation.SplitCreditDebits = append([]adcashevidence.SplitCreditDebit{}, debits...)
		allocation.NetAmountMinor = amount
		allocation.Lines[0].AmountMinor = amount * 3 / 5
		allocation.Lines[1].AmountMinor = amount - amount*3/5
		geoReader.claims = allocation
		geoRequest.ChangeID = change()
		geoRequest.Reference = allocation.Reference
		v, e := geo.Apply(ctx, geoRequest, guard, guard)
		if e == nil {
			geoRequest.ExpectedRevision = v.Revision
		}
		return v, e
	}
	var firstGeo adgeography.Receipt
	t.Run("actual-credit-debit-and-complete-geographic-witness-conserve-inr", func(t *testing.T) {
		if first.OriginalTransferReference != "physical-transfer-a" || first.OriginalBankMovementReference != "physical-credit-a" || first.AmountMinor != 25000 {
			t.Fatal("debit used a fictional aggregate credit", first)
		}
		firstGeo, err = approveGeo(75000)
		if err != nil {
			t.Fatal(err)
		}
		var remaining, earned int64
		var invalid int
		if err := pool.QueryRow(ctx, `SELECT (SELECT remaining_minor FROM configuration.advertising_cash_receipt_balances WHERE original_change_id=$1),(SELECT sum(revenue_minor) FROM configuration.advertising_geographic_revenue_sources WHERE tenant_id=$2),(SELECT count(*) FROM configuration.advertising_geographic_revenue_sources WHERE tenant_id=$2 AND NOT eligible)`, parent.ChangeID, scope.TenantID).Scan(&remaining, &earned, &invalid); err != nil || remaining != 75000 || earned != remaining || invalid != 0 {
			t.Fatal("physical debit lost conservation", remaining, earned, invalid, err)
		}
	})
	if t.Failed() {
		return
	}
	t.Run("accepted-outage-replay-is-exact-and-requires-current-authority", func(t *testing.T) {
		outage.Store(true)
		defer outage.Store(false)
		count := reads.Load()
		got, err := service.ApplySplitCreditAdjustment(ctx, req, guard, func(context.Context, pgx.Tx) error { t.Error("accepted debit finalized twice"); return nil })
		if err != nil || !reflect.DeepEqual(got, first) || reads.Load() != count {
			t.Fatal(got, err, reads.Load())
		}
		changed := req
		changed.Reason = "A different command cannot reuse the accepted debit"
		if _, err := service.ApplySplitCreditAdjustment(ctx, changed, guard, guard); !errors.Is(err, adreconciliation.ErrConflict) {
			t.Fatal(err)
		}
		if _, err := service.ApplySplitCreditAdjustment(ctx, req, func(context.Context, pgx.Tx) error { return adreconciliation.ErrForbidden }, guard); !errors.Is(err, adreconciliation.ErrForbidden) {
			t.Fatal(err)
		}
	})
	t.Run("raw-owner-fence-preserves-every-nanosecond-and-exact-boundary", func(t *testing.T) {
		before := snapshot()
		for _, bankEarly := range []bool{false, true} {
			r, f := makeDebit("raw-nanosecond-"+uuid.NewString(), 1, 0)
			if bankEarly {
				f.bank.SettledAt = b.Credits[0].SettledAt.Add(-time.Nanosecond)
			} else {
				f.publisher.FinalizedAt = parentAt.Add(-time.Nanosecond)
			}
			f.publisher.EvidenceSHA256, _ = adcashevidence.PublisherAdjustmentFingerprint(f.publisher.CanonicalClaims())
			f.bank.EvidenceSHA256, _ = adcashevidence.BankDebitFingerprint(f.bank.CanonicalClaims())
			pj, _ := json.Marshal(f.publisher.CanonicalClaims())
			bj, _ := json.Marshal(f.bank.CanonicalClaims())
			tx, err := root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(ctx, `SET LOCAL ROLE planext4u_admin_runtime`); err != nil {
				t.Fatal(err)
			}
			_, err = tx.Exec(ctx, `INSERT INTO configuration.advertising_split_credit_adjustments(change_id,tenant_id,country_code,provider,publisher_id,settlement_account_id,requested_by,approved_by,request_sha256,
 remittance_authority_id,remittance_reference,remittance_evidence_sha256,remittance_finalized_at,bank_authority_id,bank_movement_reference,bank_evidence_sha256,bank_settled_at,currency,amount_minor,
 original_change_id,original_transfer_reference,original_bank_movement_reference,publisher_claims,bank_claims)
 VALUES($1,$2,'IN',$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,'INR',1,$17,'physical-transfer-a','physical-credit-a',$18,$19)`,
				r.ChangeID, scope.TenantID, scope.Provider, scope.PublisherID, scope.SettlementAccountID, requester, approver, strings.Repeat("a", 64), f.publisher.AuthorityID, f.publisher.Reference, f.publisher.EvidenceSHA256, f.publisher.FinalizedAt,
				f.bank.AuthorityID, f.bank.Reference, f.bank.EvidenceSHA256, f.bank.SettledAt, parent.ChangeID, pj, bj)
			_ = tx.Rollback(ctx)
			var state interface{ SQLState() string }
			if !errors.As(err, &state) || state.SQLState() != "23514" {
				t.Fatal("SQL rounded an early signed timestamp into authority", bankEarly, err)
			}
		}
		r, f := makeDebit("precise-equal-boundary", 1, 0)
		f.publisher.FinalizedAt = parentAt
		f.bank.SettledAt = b.Credits[0].SettledAt
		f.publisher.EvidenceSHA256, _ = adcashevidence.PublisherAdjustmentFingerprint(f.publisher.CanonicalClaims())
		f.bank.EvidenceSHA256, _ = adcashevidence.BankDebitFingerprint(f.bank.CanonicalClaims())
		rejected := errors.New("rollback a qualified exact boundary after owner validation")
		if _, err := adreconciliation.NewService(pool, f).ApplySplitCreditAdjustment(ctx, r, guard, func(context.Context, pgx.Tx) error { return rejected }); !errors.Is(err, rejected) {
			t.Fatal("exact original nanoseconds were rejected", err)
		}
		if snapshot() != before {
			t.Fatal("nanosecond refusal or boundary rollback changed accounting")
		}
	})
	t.Run("physical-source-identities-cannot-be-reused-by-other-event-formats", func(t *testing.T) {
		before := snapshot()
		for _, bankReuse := range []bool{false, true} {
			r, f := makeDebit("source-reuse-"+uuid.NewString(), 1, 0)
			if bankReuse {
				r.BankMovementReference = b.Credits[1].BankMovementReference
				f.bank.Reference = r.BankMovementReference
			} else {
				r.RemittanceReference = p.Transfers[1].Reference
				f.publisher.Reference = r.RemittanceReference
				f.bank.RemittanceReference = r.RemittanceReference
			}
			f.publisher.EvidenceSHA256, _ = adcashevidence.PublisherAdjustmentFingerprint(f.publisher.CanonicalClaims())
			f.bank.EvidenceSHA256, _ = adcashevidence.BankDebitFingerprint(f.bank.CanonicalClaims())
			if _, err := adreconciliation.NewService(pool, f).ApplySplitCreditAdjustment(ctx, r, guard, guard); !errors.Is(err, adreconciliation.ErrConflict) {
				t.Fatal("claimed split source reused as a physical debit", err)
			}
		}
		cashReq := req.ApplyRequest
		cashReq.ChangeID = change()
		cashReq.RemittanceReference = "ordinary-reuse-of-physical-debit"
		cashReq.BankMovementReference = first.BankMovementReference
		if _, err := adreconciliation.NewService(pool, newEvidence(cashReq.RemittanceReference)).Apply(ctx, cashReq, guard, guard); !errors.Is(err, adreconciliation.ErrConflict) {
			t.Fatal("ordinary cash reused a settled debit identity", err)
		}
		if snapshot() != before {
			t.Fatal("cross-format identity reuse changed source occupancy")
		}
	})
	t.Run("source-pair-rejects-bundle-foreign-credit-changed-hash-and-early-nanosecond", func(t *testing.T) {
		before := snapshot()
		for _, tc := range []struct {
			name   string
			mutate func(*adreconciliation.ApplyAdjustmentRequest, *splitDebitEvidenceFixture)
		}{
			{"bundle-as-bank-credit", func(_ *adreconciliation.ApplyAdjustmentRequest, f *splitDebitEvidenceFixture) {
				f.bank.OriginalBankMovementReference = parent.AccountConfirmationReference
			}},
			{"foreign-credit", func(_ *adreconciliation.ApplyAdjustmentRequest, f *splitDebitEvidenceFixture) {
				f.bank.OriginalBankMovementReference = "unrelated-bank-credit"
			}},
			{"changed-publisher-hash", func(_ *adreconciliation.ApplyAdjustmentRequest, f *splitDebitEvidenceFixture) {
				f.publisher.EvidenceSHA256 = strings.Repeat("a", 64)
			}},
			{"changed-bank-hash", func(_ *adreconciliation.ApplyAdjustmentRequest, f *splitDebitEvidenceFixture) {
				f.bank.EvidenceSHA256 = strings.Repeat("b", 64)
			}},
			{"publisher-one-nanosecond-early", func(_ *adreconciliation.ApplyAdjustmentRequest, f *splitDebitEvidenceFixture) {
				f.publisher.FinalizedAt = parentAt.Add(-time.Nanosecond)
				f.publisher.EvidenceSHA256, _ = adcashevidence.PublisherAdjustmentFingerprint(f.publisher.CanonicalClaims())
			}},
			{"bank-one-nanosecond-early", func(_ *adreconciliation.ApplyAdjustmentRequest, f *splitDebitEvidenceFixture) {
				f.bank.SettledAt = b.Credits[0].SettledAt.Add(-time.Nanosecond)
				f.bank.EvidenceSHA256, _ = adcashevidence.BankDebitFingerprint(f.bank.CanonicalClaims())
			}},
			{"foreign-original-scope", func(r *adreconciliation.ApplyAdjustmentRequest, _ *splitDebitEvidenceFixture) {
				r.TenantID = uuid.NewString()
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r, f := makeDebit(tc.name, 100, 0)
				tc.mutate(&r, &f)
				if _, err := adreconciliation.NewService(pool, f).ApplySplitCreditAdjustment(ctx, r, guard, guard); !errors.Is(err, adreconciliation.ErrEvidence) {
					t.Fatal("unrelated physical evidence accepted", err)
				}
				if snapshot() != before {
					t.Fatal("invalid debit changed accounting")
				}
			})
		}
	})
	t.Run("same-money-changed-debit-or-credit-identity-requires-new-attribution", func(t *testing.T) {
		for _, mutate := range []func(*adcashevidence.SplitCreditDebit){func(d *adcashevidence.SplitCreditDebit) { d.BankEvidenceSHA256 = strings.Repeat("e", 64) }, func(d *adcashevidence.SplitCreditDebit) { d.PublisherEvidenceSHA256 = strings.Repeat("f", 64) }, func(d *adcashevidence.SplitCreditDebit) { d.OriginalTransferReference = "different-actual-transfer" }, func(d *adcashevidence.SplitCreditDebit) { d.OriginalBankMovementReference = "different-actual-credit" }} {
			copy := adcashevidence.GeographicAllocation{GeographicClaims: geoReader.claims}.CanonicalClaims()
			mutate(&copy.SplitCreditDebits[0])
			copy.Reference = "geo-" + uuid.NewString()
			geoReader.claims = copy
			candidate := geoRequest
			candidate.ChangeID = change()
			candidate.Reference = copy.Reference
			if _, err := geo.Apply(ctx, candidate, guard, guard); !errors.Is(err, adgeography.ErrEvidence) {
				t.Fatal("same amount reauthorized a changed physical debit", err)
			}
		}
	})
	t.Run("competing-physical-debits-cannot-exceed-one-actual-credit", func(t *testing.T) {
		cfg := basePool.Config()
		cfg.MaxConns = 2
		parallel, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer parallel.Close()
		ready := make(chan struct{}, 2)
		release := make(chan struct{})
		results := make(chan adreconciliation.SplitCreditAdjustmentReceipt, 2)
		failures := make(chan error, 2)
		var wg sync.WaitGroup
		for _, name := range []string{"competing-a", "competing-b"} {
			rr, f := makeDebit(name, 25000, 1)
			f.onBank = func() { ready <- struct{}{}; <-release }
			wg.Add(1)
			go func() {
				defer wg.Done()
				v, e := adreconciliation.NewService(parallel, f).ApplySplitCreditAdjustment(ctx, rr, guard, guard)
				if e != nil {
					failures <- e
				} else {
					results <- v
				}
			}()
		}
		for i := 0; i < 2; i++ {
			select {
			case <-ready:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		close(release)
		wg.Wait()
		close(results)
		close(failures)
		if len(results) != 1 || len(failures) != 1 {
			t.Fatal("per-credit capacity admitted both physical debits", len(results), len(failures))
		}
		if e := <-failures; !errors.Is(e, adreconciliation.ErrEvidence) {
			t.Fatal(e)
		}
		for v := range results {
			debits = append(debits, splitDebitWitness(v))
		}
		var current bool
		if err := pool.QueryRow(ctx, `SELECT cash_current FROM configuration.advertising_geographic_status WHERE original_change_id=$1`, parent.ChangeID).Scan(&current); err != nil || current {
			t.Fatal("new debit retained stale attribution", current, err)
		}
		if _, err := approveGeo(50000); err != nil {
			t.Fatal(err)
		}
		read, _ := adgeography.NewReadService(pool)
		oldLines, err := read.Lines(ctx, scope.TenantID, "IN", parent.ChangeID, firstGeo.ChangeID, "", 100, guard)
		if err != nil {
			t.Fatal(err)
		}
		_, history, err := read.List(ctx, scope.TenantID, "IN", parent.ChangeID, "", 1, guard)
		if err != nil || len(history) != 1 {
			t.Fatal(err)
		}
		newLines, err := read.Lines(ctx, scope.TenantID, "IN", parent.ChangeID, history[0].ChangeID, "", 100, guard)
		if err != nil || len(newLines) != 2 {
			t.Fatal(newLines, err)
		}
		for i := range newLines {
			if oldLines[i].SourceID != newLines[i].SourceID {
				t.Fatal("physical correction replaced postal source identity")
			}
		}
	})
	if t.Failed() {
		return
	}
	t.Run("partial-credit-capacity-is-distinct-from-parent-earnings", func(t *testing.T) {
		r, f := makeDebit("credit-a-overrun", 35001, 0)
		if _, err := adreconciliation.NewService(pool, f).ApplySplitCreditAdjustment(ctx, r, guard, guard); !errors.Is(err, adreconciliation.ErrEvidence) {
			t.Fatal("child capacity was replaced with larger parent balance", err)
		}
		r, f = makeDebit("credit-a-exact-remainder", 35000, 0)
		v, err := adreconciliation.NewService(pool, f).ApplySplitCreditAdjustment(ctx, r, guard, guard)
		if err != nil {
			t.Fatal(err)
		}
		debits = append(debits, splitDebitWitness(v))
		r, f = makeDebit("exhausted-actual-credit", 1, 0)
		if _, err := adreconciliation.NewService(pool, f).ApplySplitCreditAdjustment(ctx, r, guard, guard); !errors.Is(err, adreconciliation.ErrEvidence) {
			t.Fatal("exhausted bank credit funded another debit", err)
		}
	})
	netRequest := adreconciliation.ApplyRequest{ChangeID: change(), TenantID: scope.TenantID, CountryCode: "IN", Provider: scope.Provider, PublisherID: scope.PublisherID, SettlementAccountID: scope.SettlementAccountID, RequestedBy: requester, ApprovedBy: approver, Reason: "Verify later cash recovery of prior split earnings", RemittanceReference: "physical-later-remittance", BankMovementReference: "physical-later-bank-credit"}
	netReader := nettingEvidenceFixture{evidenceFixture: newEvidence(netRequest.RemittanceReference)}
	netReader.netting = func(_ context.Context, l adcashevidence.Lookup) (adcashevidence.NettedRemittance, error) {
		v := adcashevidence.NettedRemittanceClaims{Scope: scope, AuthorityID: "publisher-source", Reference: l.Reference, Currency: "INR", AmountMinor: 5000, GrossAmountMinor: 15000, FinalizedAt: now.Add(-30 * time.Minute), Deductions: []adcashevidence.NettingDeduction{{OriginalRemittanceReference: p.Reference, Reference: "physical-later-recovery", AmountMinor: 10000, FinalizedAt: now.Add(-time.Hour)}}}
		h, e := adcashevidence.NettedRemittanceFingerprint(v)
		return adcashevidence.NettedRemittance{NettedRemittanceClaims: v, ObservedAt: now, EvidenceSHA256: h}, e
	}
	netReader.movement = func(_ context.Context, l adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
		return adcashevidence.BankMovement{Scope: scope, AuthorityID: "bank-source", Reference: l.Reference, RemittanceAuthorityID: "publisher-source", RemittanceReference: netRequest.RemittanceReference, Currency: "INR", AmountMinor: 5000, SettledAt: now.Add(-15 * time.Minute), ObservedAt: now, EvidenceSHA256: strings.Repeat("b", 64)}, nil
	}
	net, err := adreconciliation.NewService(pool, netReader).ApplyNettedDeposit(ctx, netRequest, guard, guard)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("physical-debit-cannot-consume-earnings-already-recovered-by-later-cash", func(t *testing.T) {
		r, f := makeDebit("parent-capacity-overrun", 6000, 1)
		if _, err := adreconciliation.NewService(pool, f).ApplySplitCreditAdjustment(ctx, r, guard, guard); !errors.Is(err, adreconciliation.ErrEvidence) {
			t.Fatal("larger child capacity bypassed recovered parent earnings", err)
		}
		r, f = makeDebit("parent-exact-remainder", 5000, 1)
		v, err := adreconciliation.NewService(pool, f).ApplySplitCreditAdjustment(ctx, r, guard, guard)
		if err != nil {
			t.Fatal(err)
		}
		debits = append(debits, splitDebitWitness(v))
	})
	if t.Failed() {
		return
	}
	deposit := adcashevidence.CashSource{RemittanceAuthorityID: net.RemittanceAuthorityID, RemittanceReference: net.RemittanceReference, BankAuthorityID: net.BankAuthorityID, BankMovementReference: net.BankMovementReference, AmountMinor: net.AmountMinor}
	d := net.Deductions[0]
	recovery := adcashevidence.NettingRecovery{Deposit: deposit, RemittanceEvidenceSHA256: net.RemittanceEvidenceSHA256, BankEvidenceSHA256: net.BankEvidenceSHA256, OriginalRemittanceReference: d.OriginalRemittanceReference, Reference: d.Reference, AmountMinor: d.AmountMinor, FinalizedAtUS: d.FinalizedAt.UnixMicro(), DepositFinalizedAtUS: net.RemittanceFinalizedAt.UnixMicro(), DepositSettledAtUS: net.BankSettledAt.UnixMicro()}
	allocation.Netting = &adcashevidence.GeographicNetting{Incoming: []adcashevidence.NettingRecovery{}, Outgoing: []adcashevidence.NettingRecovery{recovery}}
	t.Run("fully-corrected-split-keeps-zero-postal-identities-and-cash-conservation", func(t *testing.T) {
		if _, err := approveGeo(0); err != nil {
			t.Fatal(err)
		}
		proof := allocation
		proof.SplitCreditOriginal = nil
		proof.SplitCreditDebits = nil
		proof.Original = deposit
		proof.Netting = &adcashevidence.GeographicNetting{Incoming: []adcashevidence.NettingRecovery{recovery}, Outgoing: []adcashevidence.NettingRecovery{}}
		proof.Reference = "geo-" + uuid.NewString()
		proof.NetAmountMinor = 15000
		proof.Lines = []adcashevidence.GeographicLine{{PostalCode: "600001", AmountMinor: 15000}}
		geoReader.claims = proof
		if _, err := geo.Apply(ctx, adgeography.Request{ChangeID: change(), OriginalChangeID: net.ChangeID, TenantID: scope.TenantID, Country: "IN", RequestedBy: requester, ApprovedBy: approver, Reason: geoRequest.Reason, AuthorityID: proof.AuthorityID, Reference: proof.Reference}, guard, guard); err != nil {
			t.Fatal(err)
		}
		var bankCash, remaining, earned int64
		var headers, claims, ordinaryDebits, invalid int
		if err := root.QueryRow(ctx, `SELECT
 (SELECT sum(cash_amount_minor) FROM configuration.advertising_accounting_receipts WHERE tenant_id=$1)-(SELECT sum(amount_minor) FROM configuration.advertising_split_credit_adjustments WHERE tenant_id=$1),
 (SELECT sum(b.remaining_minor) FROM configuration.advertising_cash_receipt_balances b JOIN configuration.advertising_accounting_receipts r ON r.change_id=b.original_change_id WHERE r.tenant_id=$1),
 (SELECT sum(revenue_minor) FROM configuration.advertising_geographic_revenue_sources WHERE tenant_id=$1),
 (SELECT count(*) FROM configuration.advertising_split_credit_adjustments),(SELECT count(*) FROM configuration.advertising_split_credit_debit_claims),(SELECT count(*) FROM configuration.advertising_cash_adjustments),
 (SELECT count(*) FROM configuration.advertising_geographic_revenue_sources WHERE tenant_id=$1 AND NOT eligible)`, scope.TenantID).Scan(&bankCash, &remaining, &earned, &headers, &claims, &ordinaryDebits, &invalid); err != nil || bankCash != 15000 || remaining != bankCash || earned != bankCash || headers != 4 || claims != headers || ordinaryDebits != 0 || invalid != 0 {
			t.Fatal("mixed physical/netted conservation", bankCash, remaining, earned, headers, claims, ordinaryDebits, invalid, err)
		}
	})
	t.Run("missing-header-or-private-lineage-fails-current-geographic-authority", func(t *testing.T) {
		for _, table := range []string{"configuration.advertising_split_credit_adjustments", "configuration.advertising_split_credit_debit_claims"} {
			tx, err := root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(ctx, "ALTER TABLE "+table+" DISABLE TRIGGER USER"); err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(ctx, "DELETE FROM "+table+" WHERE change_id=$1", first.ChangeID); err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(ctx, "ALTER TABLE "+table+" ENABLE TRIGGER USER"); err != nil {
				t.Fatal(err)
			}
			var current, unsupported bool
			err = tx.QueryRow(ctx, `SELECT cash_current,configuration.advertising_split_credit_debit_facts($1,'IN',$2)?'unsupported' FROM configuration.advertising_geographic_status WHERE original_change_id=$2`, scope.TenantID, parent.ChangeID).Scan(&current, &unsupported)
			_ = tx.Rollback(ctx)
			if err != nil || current || !unsupported {
				t.Fatal("damaged restore silently restored eligible earnings", table, current, unsupported, err)
			}
		}
	})
	t.Run("same-microsecond-unsigned-byte-substitution-stays-ineligible", func(t *testing.T) {
		for _, field := range []string{"publisher_claims", "bank_claims"} {
			tx, err := root.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			key, at := "finalized_at", proof.publisher.FinalizedAt.Add(time.Nanosecond)
			if field == "bank_claims" {
				key, at = "settled_at", proof.bank.SettledAt.Add(time.Nanosecond)
			}
			if _, err = tx.Exec(ctx, `ALTER TABLE configuration.advertising_split_credit_adjustments DISABLE TRIGGER USER`); err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(ctx, "UPDATE configuration.advertising_split_credit_adjustments SET "+field+"=jsonb_set("+field+",ARRAY[$2],to_jsonb($3::text)) WHERE change_id=$1", first.ChangeID, key, at.Format(time.RFC3339Nano)); err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(ctx, `ALTER TABLE configuration.advertising_split_credit_adjustments ENABLE TRIGGER USER`); err != nil {
				t.Fatal(err)
			}
			var current, unsupported bool
			err = tx.QueryRow(ctx, `SELECT cash_current,configuration.advertising_split_credit_debit_facts($1,'IN',$2)?'unsupported' FROM configuration.advertising_geographic_status WHERE original_change_id=$2`, scope.TenantID, parent.ChangeID).Scan(&current, &unsupported)
			_ = tx.Rollback(ctx)
			if err != nil || current || !unsupported {
				t.Fatal("unchanged amounts and microseconds hid changed signed bytes", field, current, unsupported, err)
			}
		}
	})
	t.Run("missing-fences-or-private-ledger-exposure-blocks-readiness", func(t *testing.T) {
		for _, tc := range []struct{ deny, restore string }{
			{`ALTER TABLE configuration.advertising_split_credit_adjustments DISABLE TRIGGER advertising_split_debit_immutable`, `ALTER TABLE configuration.advertising_split_credit_adjustments ENABLE TRIGGER advertising_split_debit_immutable`},
			{`ALTER TABLE configuration.advertising_split_credit_debit_claims DISABLE TRIGGER advertising_split_debit_claims_immutable`, `ALTER TABLE configuration.advertising_split_credit_debit_claims ENABLE TRIGGER advertising_split_debit_claims_immutable`},
			{`GRANT SELECT ON configuration.advertising_split_credit_debit_claims TO planext4u_admin_runtime`, `REVOKE SELECT ON configuration.advertising_split_credit_debit_claims FROM planext4u_admin_runtime`},
		} {
			if _, err := owner.Exec(ctx, tc.deny); err != nil {
				t.Fatal(err)
			}
			writeErr, readErr := service.ReadySplitCreditAdjustments(ctx), geo.ReadyRead(ctx)
			var current bool
			err := root.QueryRow(ctx, `SELECT cash_current FROM configuration.advertising_geographic_status WHERE original_change_id=$1`, parent.ChangeID).Scan(&current)
			if _, restoreErr := owner.Exec(ctx, tc.restore); restoreErr != nil {
				t.Fatal(restoreErr)
			}
			if !errors.Is(writeErr, adreconciliation.ErrForbidden) || !errors.Is(readErr, adgeography.ErrForbidden) || err != nil || current {
				t.Fatal("incomplete physical debit authority remained usable", writeErr, readErr, current, err)
			}
		}
		if err := service.ReadySplitCreditAdjustments(ctx); err != nil {
			t.Fatal("unchanged restored protections did not recover", err)
		}
		var ignored int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM configuration.advertising_split_credit_debit_claims`).Scan(&ignored); err == nil {
			t.Fatal("runtime could inspect owner-only child capacity")
		}
	})
	t.Run("immutable-rows-and-used-migration-cannot-be-erased", func(t *testing.T) {
		for _, sql := range []string{`UPDATE configuration.advertising_split_credit_adjustments SET amount_minor=1`, `DELETE FROM configuration.advertising_split_credit_debit_claims`, `TRUNCATE configuration.advertising_split_credit_adjustments`} {
			if _, err := owner.Exec(ctx, sql); err == nil {
				t.Fatal("physical debit history changed", sql)
			}
		}
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err = tx.Exec(ctx, migration.Down); err == nil {
			t.Fatal("used physical debit migration was removable")
		}
	})
}
