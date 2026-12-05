//go:build integration

package adgeography_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strconv"
	"strings"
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

type geographicSplitEvidenceFixture struct {
	evidenceFixture
	publisher adcashevidence.SplitRemittanceClaims
	account   adcashevidence.SplitCreditConfirmationClaims
}

func (f geographicSplitEvidenceFixture) ReadSplitRemittance(_ context.Context, _ adcashevidence.Lookup) (adcashevidence.SplitRemittance, error) {
	digest, err := adcashevidence.SplitRemittanceFingerprint(f.publisher)
	return adcashevidence.SplitRemittance{SplitRemittanceClaims: f.publisher, ObservedAt: time.Now(), EvidenceSHA256: digest}, err
}
func (f geographicSplitEvidenceFixture) ReadSplitCreditConfirmation(_ context.Context, _ adcashevidence.Lookup) (adcashevidence.SplitCreditConfirmation, error) {
	digest, err := adcashevidence.SplitCreditConfirmationFingerprint(f.account)
	return adcashevidence.SplitCreditConfirmation{SplitCreditConfirmationClaims: f.account, ObservedAt: time.Now(), EvidenceSHA256: digest}, err
}

// Witnesses come from the restricted reconciliation API. Reading SQL's expected
// geographic facts to build a proof would hide protocol or accounting defects.
func geographicSplitSource(r adreconciliation.SplitCreditReceipt) adcashevidence.SplitCreditSource {
	return adcashevidence.SplitCreditSource{Kind: "SPLIT_CREDIT_SETTLEMENT", PublisherAuthorityID: r.PublisherAuthorityID, PublisherRemittanceReference: r.PublisherRemittanceReference,
		AccountAuthorityID: r.AccountAuthorityID, AccountConfirmationReference: r.AccountConfirmationReference, PublisherEvidenceSHA256: r.PublisherEvidenceSHA256, AccountEvidenceSHA256: r.AccountEvidenceSHA256,
		CashAmountMinor: r.CashAmountMinor, GrossAmountMinor: r.GrossAmountMinor, CreditCount: int64(len(r.Credits)), PublisherFinalizedAtUS: r.PublisherFinalizedAt.UnixMicro(), AccountFinalizedAtUS: r.AccountFinalizedAt.UnixMicro()}
}
func geographicSplitRecoveries(r adreconciliation.SplitCreditReceipt) []adcashevidence.SplitCreditRecovery {
	result := []adcashevidence.SplitCreditRecovery{}
	for _, d := range r.Deductions {
		result = append(result, adcashevidence.SplitCreditRecovery{Settlement: geographicSplitSource(r), OriginalRemittanceReference: d.OriginalRemittanceReference, Reference: d.Reference, AmountMinor: d.AmountMinor, FinalizedAtUS: d.FinalizedAt.UnixMicro()})
	}
	return result
}

func TestPostgresAdvertisingSplitCreditGeographyIsCompleteAndScoped(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "ADVERTISING_SPLIT_GEOGRAPHY_DATABASE_TEST_URL")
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
	scope := adcashevidence.Scope{TenantID: uuid.NewString(), CountryCode: "IN", Provider: "ADMOB", PublisherID: "india-split-publisher", SettlementAccountID: "india-split-account"}
	requester, approver := uuid.NewString(), uuid.NewString()
	changeID := func() string { return "change-" + strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "") }
	guard := func(context.Context, pgx.Tx) error { return nil }
	newCashRequest := func(ref string) adreconciliation.ApplyRequest {
		return adreconciliation.ApplyRequest{ChangeID: changeID(), TenantID: scope.TenantID, CountryCode: "IN", Provider: scope.Provider, PublisherID: scope.PublisherID, SettlementAccountID: scope.SettlementAccountID,
			RequestedBy: requester, ApprovedBy: approver, Reason: "Verify complete India advertising settlement attribution", RemittanceReference: ref, BankMovementReference: "bank:" + ref}
	}
	originals := map[string]adreconciliation.Receipt{}
	for _, seed := range []struct {
		ref    string
		amount int64
	}{{"india-original-a", 100000}, {"india-original-b", 50000}} {
		r := newCashRequest(seed.ref)
		f := newEvidence(seed.ref)
		p, b := f.remittance, f.movement
		f.remittance = func(l adcashevidence.Lookup) (adcashevidence.Remittance, error) {
			v, e := p(l)
			v.AmountMinor, v.FinalizedAt = seed.amount, now.Add(-12*time.Hour)
			return v, e
		}
		f.movement = func(c context.Context, l adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
			v, e := b(c, l)
			v.AmountMinor, v.SettledAt = seed.amount, now.Add(-11*time.Hour)
			return v, e
		}
		v, e := adreconciliation.NewService(pool, f).Apply(ctx, r, guard, guard)
		if e != nil {
			t.Fatal(e)
		}
		originals[seed.ref] = v
	}
	makeSplit := func(ref string, cash, gross int64, finalized time.Time, deductions []adcashevidence.NettingDeduction) adreconciliation.SplitCreditReceipt {
		t.Helper()
		r := adreconciliation.SplitCreditRequest{ChangeID: changeID(), TenantID: scope.TenantID, CountryCode: "IN", Provider: scope.Provider, PublisherID: scope.PublisherID, SettlementAccountID: scope.SettlementAccountID,
			RequestedBy: requester, ApprovedBy: approver, Reason: "Verify complete India split advertising receipts", PublisherRemittanceReference: ref, AccountConfirmationReference: "confirmation:" + ref}
		p := adcashevidence.SplitRemittanceClaims{Scope: scope, AuthorityID: "publisher-source", Reference: ref, Currency: "INR", AmountMinor: cash, GrossAmountMinor: gross, FinalizedAt: finalized,
			Transfers: []adcashevidence.SplitTransfer{{Reference: ref + ":transfer-a", AmountMinor: cash * 3 / 5, IssuedAt: finalized.Add(-time.Minute)}, {Reference: ref + ":transfer-b", AmountMinor: cash - cash*3/5, IssuedAt: finalized}}, Deductions: deductions}
		digest, e := adcashevidence.SplitRemittanceFingerprint(p)
		if e != nil {
			t.Fatal(e)
		}
		a := adcashevidence.SplitCreditConfirmationClaims{Scope: scope, AuthorityID: "bank-source", Reference: r.AccountConfirmationReference, PublisherAuthorityID: p.AuthorityID, PublisherRemittanceReference: ref, PublisherEvidenceSHA256: digest,
			Currency: "INR", AmountMinor: cash, FinalizedAt: finalized.Add(time.Hour), Credits: []adcashevidence.SplitCredit{{TransferReference: p.Transfers[0].Reference, BankMovementReference: ref + ":credit-a", AmountMinor: p.Transfers[0].AmountMinor, SettledAt: finalized.Add(20 * time.Minute)},
				{TransferReference: p.Transfers[1].Reference, BankMovementReference: ref + ":credit-b", AmountMinor: p.Transfers[1].AmountMinor, SettledAt: finalized.Add(40 * time.Minute)}}}
		f := geographicSplitEvidenceFixture{evidenceFixture: newEvidence("unused"), publisher: p, account: a}
		v, e := adreconciliation.NewService(pool, f).ApplySplitCredits(ctx, r, guard, guard)
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	first := makeSplit("india-split-one", 70000, 120000, now.Add(-6*time.Hour).Add(789*time.Nanosecond), []adcashevidence.NettingDeduction{
		{OriginalRemittanceReference: "india-original-a", Reference: "india-recovery-a", AmountMinor: 40000, FinalizedAt: now.Add(-8 * time.Hour)},
		{OriginalRemittanceReference: "india-original-b", Reference: "india-recovery-b", AmountMinor: 10000, FinalizedAt: now.Add(-8 * time.Hour)}})
	proofReader := &zeroCashGeographicFixture{}
	geography, err := adgeography.NewService(pool, proofReader, "india-geographic-authority")
	if err != nil {
		t.Fatal(err)
	}
	if err = geography.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	read, err := adgeography.NewReadService(pool)
	if err != nil {
		t.Fatal(err)
	}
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
		if m.Service == "configuration" && m.Version == 32 {
			migration = m
		}
		if m.Service == "configuration" && m.Version > 32 {
			later = append(later, m)
		}
	}
	if migration.Up == "" {
		t.Fatal("split-credit geography migration missing")
	}
	state := func() string {
		t.Helper()
		var s string
		if err := root.QueryRow(ctx, `SELECT jsonb_build_array(
 (SELECT jsonb_agg(to_jsonb(r) ORDER BY change_id) FROM configuration.advertising_accounting_receipts r),
 (SELECT jsonb_agg(to_jsonb(r) ORDER BY original_change_id) FROM configuration.advertising_cash_receipt_balances r),
 (SELECT jsonb_agg(to_jsonb(r) ORDER BY settlement_change_id,transfer_reference) FROM configuration.advertising_split_bank_credits r),
 (SELECT jsonb_agg(to_jsonb(r) ORDER BY original_change_id) FROM configuration.advertising_geographic_roots r))::text`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	t.Run("independent-python-vectors-bind-order-empty-deductions-and-nanoseconds", func(t *testing.T) {
		raw, err := os.ReadFile("../adcashevidence/testdata/split_credit_vectors.json")
		if err != nil {
			t.Fatal(err)
		}
		var data struct {
			Vectors []struct {
				Name         string          `json:"name"`
				Publisher    json.RawMessage `json:"publisher_claims"`
				Account      json.RawMessage `json:"account_claims"`
				PublisherSHA string          `json:"publisher_sha256"`
				AccountSHA   string          `json:"account_sha256"`
			} `json:"vectors"`
		}
		if err = json.Unmarshal(raw, &data); err != nil {
			t.Fatal(err)
		}
		if len(data.Vectors) != 3 {
			t.Fatal("independent vector inventory", len(data.Vectors))
		}
		for _, v := range data.Vectors {
			for _, account := range []bool{false, true} {
				body, want := v.Publisher, v.PublisherSHA
				if account {
					body, want = v.Account, v.AccountSHA
				}
				var got string
				if err := owner.QueryRow(ctx, `SELECT configuration.advertising_split_claims_sha256($1::jsonb,$2)`, body, account).Scan(&got); err != nil || got != want {
					t.Fatal(v.Name, account, got, want, err)
				}
				var reordered map[string]json.RawMessage
				if err := json.Unmarshal(body, &reordered); err != nil {
					t.Fatal(err)
				}
				for _, key := range []string{"transfers", "deductions", "credits"} {
					if raw, ok := reordered[key]; ok {
						var items []json.RawMessage
						if err := json.Unmarshal(raw, &items); err != nil {
							t.Fatal(err)
						}
						for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
							items[i], items[j] = items[j], items[i]
						}
						reordered[key], err = json.Marshal(items)
						if err != nil {
							t.Fatal(err)
						}
					}
				}
				changed, err := json.Marshal(reordered)
				if err != nil {
					t.Fatal(err)
				}
				if err := owner.QueryRow(ctx, `SELECT configuration.advertising_split_claims_sha256($1::jsonb,$2)`, changed, account).Scan(&got); err != nil || got != want {
					t.Fatal("claim array order changed the evidence identity", v.Name, account, got, want, err)
				}
			}
		}
	})
	t.Run("unused-geography-rollback-preserves-existing-credit-and-recovery-ledgers", func(t *testing.T) {
		before := state()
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
		var unsupported bool
		if err = tx.QueryRow(ctx, `SELECT configuration.advertising_recovery_facts($1,'IN',$2)?'unsupported'`, scope.TenantID, first.ChangeID).Scan(&unsupported); err != nil || !unsupported {
			t.Fatal("predecessor must explicitly refuse split attribution", unsupported, err)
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
		if after := state(); after != before {
			t.Fatal("unused roundtrip changed existing accounting")
		}
		if err = geography.Ready(ctx); err != nil {
			t.Fatal(err)
		}
	})
	if t.Failed() {
		return
	}
	revisions := map[string]int64{}
	prepare := func(proof adcashevidence.GeographicClaims) adcashevidence.GeographicClaims {
		proof.Scope, proof.AuthorityID, proof.Reference = scope, "india-geographic-authority", "geo-"+uuid.NewString()
		proof.Basis, proof.BasisReference, proof.Currency, proof.FinalizedAt = "VERIFIED_GEOGRAPHIC_REVENUE", "independent-india-postal-ledger", "INR", now.Add(-time.Minute)
		proof.Adjustments = []adcashevidence.CashSource{}
		proof.Lines = []adcashevidence.GeographicLine{{PostalCode: "600001", AmountMinor: proof.NetAmountMinor * 3 / 5}, {PostalCode: "600002", AmountMinor: proof.NetAmountMinor - proof.NetAmountMinor*3/5}}
		return proof
	}
	apply := func(id string, proof adcashevidence.GeographicClaims, finalize adgeography.Guard) (adgeography.Receipt, adgeography.Request, error) {
		proof = prepare(proof)
		proofReader.claims = proof
		r := adgeography.Request{ChangeID: changeID(), TenantID: scope.TenantID, Country: "IN", OriginalChangeID: id, ExpectedRevision: revisions[id], RequestedBy: requester, ApprovedBy: approver, Reason: "Approve independently verified India PIN code attribution", AuthorityID: proof.AuthorityID, Reference: proof.Reference}
		v, e := geography.Apply(ctx, r, guard, finalize)
		if e == nil {
			revisions[id] = v.Revision
		}
		return v, r, e
	}
	firstSource := geographicSplitSource(first)
	firstProof := adcashevidence.GeographicClaims{SplitCreditOriginal: &firstSource, SplitCreditRecoveries: &adcashevidence.GeographicSplitCreditRecoveries{Incoming: geographicSplitRecoveries(first), Outgoing: []adcashevidence.SplitCreditRecovery{}}, NetAmountMinor: 120000}
	t.Run("complete-split-credit-set-authorizes-exact-indian-postal-earnings", func(t *testing.T) {
		for _, ref := range []string{"india-original-a", "india-original-b"} {
			v := originals[ref]
			outgoing := []adcashevidence.SplitCreditRecovery{}
			net := v.AmountMinor
			for _, r := range geographicSplitRecoveries(first) {
				if r.OriginalRemittanceReference == ref {
					outgoing = append(outgoing, r)
					net -= r.AmountMinor
				}
			}
			p := adcashevidence.GeographicClaims{Original: adcashevidence.CashSource{RemittanceAuthorityID: v.RemittanceAuthorityID, RemittanceReference: v.RemittanceReference, BankAuthorityID: v.BankAuthorityID, BankMovementReference: v.BankMovementReference, AmountMinor: v.AmountMinor}, NetAmountMinor: net, SplitCreditRecoveries: &adcashevidence.GeographicSplitCreditRecoveries{Incoming: []adcashevidence.SplitCreditRecovery{}, Outgoing: outgoing}}
			if _, _, err := apply(v.ChangeID, p, guard); err != nil {
				t.Fatal(ref, err)
			}
		}
		if v, _, err := apply(first.ChangeID, firstProof, guard); err != nil || v.NetAmountMinor != 120000 || v.Currency != "INR" {
			t.Fatal(v, err)
		}
		var total int64
		var incomplete int
		if err := pool.QueryRow(ctx, `SELECT sum(revenue_minor),count(*) FILTER(WHERE NOT eligible) FROM configuration.advertising_geographic_revenue_sources WHERE tenant_id=$1`, scope.TenantID).Scan(&total, &incomplete); err != nil || total != 220000 || incomplete != 0 {
			t.Fatal("actual cash counted twice or valid attribution omitted", total, incomplete, err)
		}
	})
	if t.Failed() {
		return
	}
	// Lines requires an immutable allocation ID, obtained from the scoped history.
	status, history, err := read.List(ctx, scope.TenantID, "IN", first.ChangeID, "", 1, guard)
	if err != nil || len(history) != 1 || !status.CashCurrent {
		t.Fatal(status, history, err)
	}
	firstLines, err := read.Lines(ctx, scope.TenantID, "IN", first.ChangeID, history[0].ChangeID, "", 100, guard)
	if err != nil || len(firstLines) != 2 {
		t.Fatal(firstLines, err)
	}
	t.Run("missing-fence-or-reader-authority-fails-readiness-and-current-eligibility", func(t *testing.T) {
		for _, tc := range []struct{ name, deny, restore string }{
			{"credit immutability", `ALTER TABLE configuration.advertising_split_bank_credits DISABLE TRIGGER advertising_split_bank_immutable`, `ALTER TABLE configuration.advertising_split_bank_credits ENABLE TRIGGER advertising_split_bank_immutable`},
			{"geographic fence", `ALTER TABLE configuration.advertising_split_credit_settlements DISABLE TRIGGER advertising_split_credit_geographic_fence`, `ALTER TABLE configuration.advertising_split_credit_settlements ENABLE TRIGGER advertising_split_credit_geographic_fence`},
			{"current source authority", `REVOKE EXECUTE ON FUNCTION configuration.advertising_split_credit_source(text) FROM planext4u_admin_runtime`, `GRANT EXECUTE ON FUNCTION configuration.advertising_split_credit_source(text) TO planext4u_admin_runtime`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := owner.Exec(ctx, tc.deny); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if _, err := owner.Exec(ctx, tc.restore); err != nil {
						t.Error(err)
					}
				}()
				if err := geography.Ready(ctx); !errors.Is(err, adgeography.ErrForbidden) {
					t.Fatal("write readiness accepted missing protection", err)
				}
				if err := read.ReadyRead(ctx); !errors.Is(err, adgeography.ErrForbidden) {
					t.Fatal("read readiness accepted missing protection", err)
				}
				var current bool
				if err := root.QueryRow(ctx, `SELECT cash_current FROM configuration.advertising_geographic_status WHERE original_change_id=$1`, first.ChangeID).Scan(&current); err != nil || current {
					t.Fatal("incomplete authority retained eligible earnings", current, err)
				}
			})
			if err := geography.Ready(ctx); err != nil {
				t.Fatal("protection did not recover unchanged", tc.name, err)
			}
		}
		var leaked bool
		if err := root.QueryRow(ctx, `SELECT has_function_privilege('planext4u_transaction_runtime','configuration.advertising_split_credit_source(text)','EXECUTE')
 OR has_function_privilege('planext4u_fulfillment_runtime','configuration.advertising_split_credit_source(text)','EXECUTE')
 OR has_function_privilege('planext4u_admin_runtime','configuration.advertising_split_credit_evidence_valid(text)','EXECUTE')
 OR has_function_privilege('planext4u_admin_runtime','configuration.advertising_split_claims_sha256(jsonb,boolean)','EXECUTE')`).Scan(&leaked); err != nil || leaked {
			t.Fatal("private evidence authority leaked", leaked, err)
		}
	})
	t.Run("same-amount-with-substituted-complete-credit-hash-is-rejected", func(t *testing.T) {
		p := (adcashevidence.GeographicAllocation{GeographicClaims: firstProof}).CanonicalClaims()
		p.SplitCreditOriginal.AccountEvidenceSHA256 = strings.Repeat("e", 64)
		for i := range p.SplitCreditRecoveries.Incoming {
			p.SplitCreditRecoveries.Incoming[i].Settlement = *p.SplitCreditOriginal
		}
		if _, _, err := apply(first.ChangeID, p, guard); !errors.Is(err, adgeography.ErrEvidence) {
			t.Fatal("unrelated account bundle accepted", err)
		}
	})
	t.Run("missing-derived-credit-invalidates-original-and-dependent-earnings", func(t *testing.T) {
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err = tx.Exec(ctx, `ALTER TABLE configuration.advertising_split_bank_credits DISABLE TRIGGER USER; DELETE FROM configuration.advertising_split_bank_credits WHERE settlement_change_id='`+first.ChangeID+`' AND transfer_reference='india-split-one:transfer-a'; ALTER TABLE configuration.advertising_split_bank_credits ENABLE TRIGGER USER`); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{first.ChangeID, originals["india-original-a"].ChangeID} {
			var current, unsupported bool
			if err = tx.QueryRow(ctx, `SELECT cash_current,configuration.advertising_recovery_facts($1,'IN',$2)?'unsupported' FROM configuration.advertising_geographic_status WHERE original_change_id=$2`, scope.TenantID, id).Scan(&current, &unsupported); err != nil || current || !unsupported {
				t.Fatal(id, current, unsupported, err)
			}
		}
	})
	t.Run("coherent-credit-row-and-global-claim-tampering-still-fails-signed-hash", func(t *testing.T) {
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err = tx.Exec(ctx, `ALTER TABLE configuration.advertising_split_credit_settlements DISABLE TRIGGER USER; ALTER TABLE configuration.advertising_split_bank_credits DISABLE TRIGGER USER`); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `UPDATE configuration.advertising_split_credit_settlements SET account_claims=jsonb_set(account_claims,'{credits,0,bank_movement_reference}','"substituted-credit"') WHERE change_id=$1`, first.ChangeID); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `UPDATE configuration.advertising_split_bank_credits SET bank_movement_reference='substituted-credit' WHERE settlement_change_id=$1 AND transfer_reference='india-split-one:transfer-a'`, first.ChangeID); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `INSERT INTO configuration.advertising_cash_source_claims(authority_id,reference) VALUES('bank-source','substituted-credit')`); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `ALTER TABLE configuration.advertising_split_credit_settlements ENABLE TRIGGER USER; ALTER TABLE configuration.advertising_split_bank_credits ENABLE TRIGGER USER`); err != nil {
			t.Fatal(err)
		}
		var current, valid bool
		if err = tx.QueryRow(ctx, `SELECT cash_current,configuration.advertising_split_credit_evidence_valid($1) FROM configuration.advertising_geographic_status WHERE original_change_id=$1`, first.ChangeID).Scan(&current, &valid); err != nil || current || valid {
			t.Fatal("coherent unsigned substitution remained spendable", current, valid, err)
		}
	})
	second := makeSplit("india-split-two", 30000, 50000, now.Add(-3*time.Hour), []adcashevidence.NettingDeduction{{OriginalRemittanceReference: first.PublisherRemittanceReference, Reference: "india-recovery-first-split", AmountMinor: 20000, FinalizedAt: now.Add(-4 * time.Hour)}})
	firstProof.SplitCreditRecoveries.Outgoing = geographicSplitRecoveries(second)
	firstProof.NetAmountMinor = 100000
	t.Run("later-split-recovery-fences-old-attribution-and-rollback-keeps-it-stale", func(t *testing.T) {
		s, _, err := read.List(ctx, scope.TenantID, "IN", first.ChangeID, "", 1, guard)
		if err != nil || s.CashCurrent || s.NetMinor != 100000 {
			t.Fatal(s, err)
		}
		failure := errors.New("synthetic independent audit finalizer outage")
		if _, _, err = apply(first.ChangeID, firstProof, func(context.Context, pgx.Tx) error { return failure }); !errors.Is(err, failure) {
			t.Fatal(err)
		}
		s, items, err := read.List(ctx, scope.TenantID, "IN", first.ChangeID, "", 100, guard)
		if err != nil || s.CashCurrent || s.Revision != 1 || len(items) != 1 {
			t.Fatal(s, items, err)
		}
	})
	t.Run("reapproval-preserves-postal-source-identities-and-exact-outage-replay", func(t *testing.T) {
		v, r, err := apply(first.ChangeID, firstProof, guard)
		if err != nil {
			t.Fatal(err)
		}
		lines, err := read.Lines(ctx, scope.TenantID, "IN", first.ChangeID, v.ChangeID, "", 100, guard)
		if err != nil || len(lines) != 2 {
			t.Fatal(lines, err)
		}
		for i := range lines {
			if lines[i].SourceID != firstLines[i].SourceID || lines[i].PostalCode != firstLines[i].PostalCode {
				t.Fatal("postal earnings identity changed", lines, firstLines)
			}
		}
		proofReader.claims = adcashevidence.GeographicClaims{}
		got, err := geography.Apply(ctx, r, guard, func(context.Context, pgx.Tx) error { t.Error("replay finalized again"); return nil })
		if err != nil || !reflect.DeepEqual(got, v) {
			t.Fatal("exact accepted command required new source evidence", got, v, err)
		}
	})
	if t.Failed() {
		return
	}
	secondSource := geographicSplitSource(second)
	secondProof := adcashevidence.GeographicClaims{SplitCreditOriginal: &secondSource, SplitCreditRecoveries: &adcashevidence.GeographicSplitCreditRecoveries{Incoming: geographicSplitRecoveries(second), Outgoing: []adcashevidence.SplitCreditRecovery{}}, NetAmountMinor: 50000}
	if _, _, err = apply(second.ChangeID, secondProof, guard); err != nil {
		t.Fatal(err)
	}
	t.Run("history-and-postal-pages-are-scoped-to-original-tenant-and-country", func(t *testing.T) {
		s, items, err := read.List(ctx, scope.TenantID, "IN", first.ChangeID, "", 1, guard)
		if err != nil || s.Revision != 2 || len(items) != 1 || !items[0].Current {
			t.Fatal(s, items, err)
		}
		_, older, err := read.List(ctx, scope.TenantID, "IN", first.ChangeID, items[0].ChangeID, 1, guard)
		if err != nil || len(older) != 1 || older[0].Current || older[0].NetAmountMinor != 120000 {
			t.Fatal(older, err)
		}
		page, err := read.Lines(ctx, scope.TenantID, "IN", first.ChangeID, items[0].ChangeID, "600001", 1, guard)
		if err != nil || len(page) != 1 || page[0].PostalCode != "600002" {
			t.Fatal(page, err)
		}
		for _, foreign := range []struct{ tenant, country string }{{uuid.NewString(), "IN"}, {scope.TenantID, "NG"}} {
			if _, _, err := read.List(ctx, foreign.tenant, foreign.country, first.ChangeID, "", 1, guard); !errors.Is(err, adreconciliation.ErrNotFound) {
				t.Fatal("foreign original readable", err)
			}
		}
		if _, _, err = read.List(ctx, scope.TenantID, "IN", second.ChangeID, items[0].ChangeID, 1, guard); !errors.Is(err, adgeography.ErrInvalid) {
			t.Fatal("foreign cursor accepted", err)
		}
	})
	zeroRequest := adreconciliation.ZeroCashRequest{ChangeID: changeID(), TenantID: scope.TenantID, CountryCode: "IN", Provider: scope.Provider, PublisherID: scope.PublisherID, SettlementAccountID: scope.SettlementAccountID, RequestedBy: requester, ApprovedBy: approver,
		Reason: "Verify non-cash recovery of prior India split earnings", PublisherSettlementReference: "india-zero-three", AccountConfirmationReference: "india-zero-confirmation-three"}
	zclaims := adcashevidence.ZeroCashClaims{Scope: scope, AuthorityID: "publisher-source", Reference: zeroRequest.PublisherSettlementReference, Currency: "INR", GrossAmountMinor: 10000, FinalizedAt: now.Add(-90 * time.Minute),
		Deductions: []adcashevidence.NettingDeduction{{OriginalRemittanceReference: second.PublisherRemittanceReference, Reference: "india-zero-recovers-split", AmountMinor: 10000, FinalizedAt: now.Add(-150 * time.Minute)}}}
	zreader := zeroCashEvidenceFixture{nettingEvidenceFixture: nettingEvidenceFixture{evidenceFixture: newEvidence("unused")}}
	zreader.publisher = func(context.Context, adcashevidence.Lookup) (adcashevidence.ZeroCashSettlement, error) {
		h, e := adcashevidence.ZeroCashFingerprint(zclaims)
		return adcashevidence.ZeroCashSettlement{ZeroCashClaims: zclaims, ObservedAt: time.Now(), EvidenceSHA256: h}, e
	}
	zreader.account = func(_ context.Context, l adcashevidence.Lookup) (adcashevidence.NonCashConfirmation, error) {
		h, _ := adcashevidence.ZeroCashFingerprint(zclaims)
		v := adcashevidence.NonCashConfirmationClaims{Scope: scope, AuthorityID: "bank-source", Reference: l.Reference, Basis: "FULLY_OFFSET_NO_TRANSFER", PublisherAuthorityID: "publisher-source", PublisherSettlementReference: zclaims.Reference, PublisherEvidenceSHA256: h, Currency: "INR", FinalizedAt: now.Add(-time.Hour)}
		h, e := adcashevidence.NonCashConfirmationFingerprint(v)
		return adcashevidence.NonCashConfirmation{NonCashConfirmationClaims: v, ObservedAt: time.Now(), EvidenceSHA256: h}, e
	}
	zero, err := adreconciliation.NewService(pool, zreader).ApplyZeroCash(ctx, zeroRequest, guard, guard)
	if err != nil {
		t.Fatal(err)
	}
	secondProof.ZeroCashRecoveries = &adcashevidence.GeographicZeroCashRecoveries{Incoming: []adcashevidence.ZeroCashRecovery{}, Outgoing: zeroCashRecoveries(zero)}
	secondProof.NetAmountMinor = 40000
	zeroSource := zeroCashSource(zero)
	zeroProof := adcashevidence.GeographicClaims{ZeroCashOriginal: &zeroSource, ZeroCashRecoveries: &adcashevidence.GeographicZeroCashRecoveries{Incoming: zeroCashRecoveries(zero), Outgoing: []adcashevidence.ZeroCashRecovery{}}, NetAmountMinor: 10000}
	t.Run("fully-offset-settlement-can-recover-prior-split-earnings", func(t *testing.T) {
		if _, _, err := apply(second.ChangeID, secondProof, guard); err != nil {
			t.Fatal(err)
		}
		if _, _, err := apply(zero.ChangeID, zeroProof, guard); err != nil {
			t.Fatal(err)
		}
		_, items, err := read.List(ctx, scope.TenantID, "IN", zero.ChangeID, "", 1, guard)
		if err != nil || len(items) != 1 {
			t.Fatal(items, err)
		}
		lines, err := read.Lines(ctx, scope.TenantID, "IN", zero.ChangeID, items[0].ChangeID, "", 100, guard)
		if err != nil || len(lines) != 2 || lines[0].AmountMinor+lines[1].AmountMinor != 10000 {
			t.Fatal("no-transfer postal history omitted", lines, err)
		}
	})
	if t.Failed() {
		return
	}
	cashRequest := newCashRequest("india-later-positive-cash")
	nreader := nettingEvidenceFixture{evidenceFixture: newEvidence(cashRequest.RemittanceReference)}
	nreader.netting = func(_ context.Context, l adcashevidence.Lookup) (adcashevidence.NettedRemittance, error) {
		v := adcashevidence.NettedRemittanceClaims{Scope: scope, AuthorityID: "publisher-source", Reference: l.Reference, Currency: "INR", AmountMinor: 25000, GrossAmountMinor: 35000, FinalizedAt: now.Add(-30 * time.Minute), Deductions: []adcashevidence.NettingDeduction{{OriginalRemittanceReference: zero.PublisherSettlementReference, Reference: "india-cash-recovers-zero", AmountMinor: 10000, FinalizedAt: now.Add(-45 * time.Minute)}}}
		h, e := adcashevidence.NettedRemittanceFingerprint(v)
		return adcashevidence.NettedRemittance{NettedRemittanceClaims: v, ObservedAt: time.Now(), EvidenceSHA256: h}, e
	}
	nreader.movement = func(_ context.Context, l adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
		return adcashevidence.BankMovement{Scope: scope, AuthorityID: "bank-source", Reference: l.Reference, RemittanceAuthorityID: "publisher-source", RemittanceReference: cashRequest.RemittanceReference, Currency: "INR", AmountMinor: 25000, SettledAt: now.Add(-15 * time.Minute), ObservedAt: time.Now(), EvidenceSHA256: strings.Repeat("c", 64)}, nil
	}
	cash, err := adreconciliation.NewService(pool, nreader).ApplyNettedDeposit(ctx, cashRequest, guard, guard)
	if err != nil {
		t.Fatal(err)
	}
	cashSource := adcashevidence.CashSource{RemittanceAuthorityID: cash.RemittanceAuthorityID, RemittanceReference: cash.RemittanceReference, BankAuthorityID: cash.BankAuthorityID, BankMovementReference: cash.BankMovementReference, AmountMinor: cash.AmountMinor}
	d := cash.Deductions[0]
	recovery := adcashevidence.NettingRecovery{Deposit: cashSource, RemittanceEvidenceSHA256: cash.RemittanceEvidenceSHA256, BankEvidenceSHA256: cash.BankEvidenceSHA256, OriginalRemittanceReference: d.OriginalRemittanceReference, Reference: d.Reference, AmountMinor: d.AmountMinor, FinalizedAtUS: d.FinalizedAt.UnixMicro(), DepositFinalizedAtUS: cash.RemittanceFinalizedAt.UnixMicro(), DepositSettledAtUS: cash.BankSettledAt.UnixMicro()}
	zeroProof.NetAmountMinor = 0
	zeroProof.Netting = &adcashevidence.GeographicNetting{Incoming: []adcashevidence.NettingRecovery{}, Outgoing: []adcashevidence.NettingRecovery{recovery}}
	t.Run("mixed-cash-split-and-no-transfer-recovery-conserves-actual-inr", func(t *testing.T) {
		if _, _, err := apply(zero.ChangeID, zeroProof, guard); err != nil {
			t.Fatal(err)
		}
		cashProof := adcashevidence.GeographicClaims{Original: cashSource, NetAmountMinor: 35000, Netting: &adcashevidence.GeographicNetting{Incoming: []adcashevidence.NettingRecovery{recovery}, Outgoing: []adcashevidence.NettingRecovery{}}}
		if _, _, err := apply(cash.ChangeID, cashProof, guard); err != nil {
			t.Fatal(err)
		}
		var earned, actual, remaining int64
		var invalid, bankRows, splitRows int
		if err := pool.QueryRow(ctx, `SELECT
 (SELECT sum(revenue_minor) FROM configuration.advertising_geographic_revenue_sources WHERE tenant_id=$1),
 (SELECT COALESCE(sum(amount_minor),0) FROM configuration.advertising_cash_receipts WHERE tenant_id=$1)+(SELECT COALESCE(sum(cash_amount_minor),0) FROM configuration.advertising_split_credit_settlements WHERE tenant_id=$1),
 (SELECT sum(b.remaining_minor) FROM configuration.advertising_cash_receipt_balances b JOIN configuration.advertising_accounting_receipts r ON r.change_id=b.original_change_id WHERE r.tenant_id=$1),
 (SELECT count(*) FROM configuration.advertising_geographic_revenue_sources WHERE tenant_id=$1 AND NOT eligible),
 (SELECT count(*) FROM configuration.advertising_cash_receipts WHERE tenant_id=$1),
 (SELECT count(*) FROM configuration.advertising_split_bank_credits b JOIN configuration.advertising_split_credit_settlements s ON s.change_id=b.settlement_change_id WHERE s.tenant_id=$1)`, scope.TenantID).Scan(&earned, &actual, &remaining, &invalid, &bankRows, &splitRows); err != nil || earned != 275000 || actual != earned || remaining != earned || invalid != 0 || bankRows != 3 || splitRows != 4 {
			t.Fatal("mixed settlement conservation", earned, actual, remaining, invalid, bankRows, splitRows, err)
		}
	})
	t.Run("used-split-geographic-history-refuses-downgrade", func(t *testing.T) {
		before := state()
		tx, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(ctx, migration.Down)
		_ = tx.Rollback(ctx)
		var pgerr interface{ SQLState() string }
		if !errors.As(err, &pgerr) || pgerr.SQLState() != "23514" {
			t.Fatal("used split geography removed", err)
		}
		if after := state(); after != before {
			t.Fatal("failed downgrade changed accounting")
		}
	})
	t.Run("complete-national-sized-split-attribution-keeps-pages-bounded", func(t *testing.T) {
		// Synthetic six-digit codes exercise the protocol's national distribution
		// limit; they do not certify a real India postal attribution provider.
		large := makeSplit("india-national-sized-split", 100000, 100000, now.Add(-2*time.Hour), []adcashevidence.NettingDeduction{})
		source := geographicSplitSource(large)
		proof := prepare(adcashevidence.GeographicClaims{SplitCreditOriginal: &source, NetAmountMinor: 100000})
		proof.Lines = make([]adcashevidence.GeographicLine, 100000)
		for i := range proof.Lines {
			proof.Lines[i] = adcashevidence.GeographicLine{PostalCode: strconv.Itoa(100000 + i), AmountMinor: 1}
		}
		proofReader.claims = proof
		r := adgeography.Request{ChangeID: changeID(), TenantID: scope.TenantID, Country: "IN", OriginalChangeID: large.ChangeID, RequestedBy: requester, ApprovedBy: approver, Reason: "Verify bounded national-sized India attribution history", AuthorityID: proof.AuthorityID, Reference: proof.Reference}
		start := time.Now()
		if _, err := geography.Apply(ctx, r, guard, guard); err != nil {
			t.Fatal(err)
		}
		status, items, err := read.List(ctx, scope.TenantID, "IN", large.ChangeID, "", 1, guard)
		if err != nil || status.LineCount != 100000 || !status.CashCurrent || len(items) != 1 || items[0].LineCount != 100000 {
			t.Fatal(status, items, err)
		}
		lines, err := read.Lines(ctx, scope.TenantID, "IN", large.ChangeID, items[0].ChangeID, "", 51, guard)
		if err != nil || len(lines) != 51 || lines[0].PostalCode != "100000" || lines[50].PostalCode != "100050" {
			t.Fatal("unbounded or missing postal page", len(lines), err)
		}
		var count int
		var total int64
		if err := pool.QueryRow(ctx, `SELECT count(*),sum(revenue_minor) FROM configuration.advertising_geographic_revenue_sources WHERE tenant_id=$1 AND authority->>'original_change_id'=$2 AND eligible`, scope.TenantID, large.ChangeID).Scan(&count, &total); err != nil || count != 100000 || total != 100000 {
			t.Fatal("national-sized projection lost conservation", count, total, err)
		}
		t.Logf("100000-line split approval, current eligibility, summary and bounded page verified in %s", time.Since(start))
	})
}
