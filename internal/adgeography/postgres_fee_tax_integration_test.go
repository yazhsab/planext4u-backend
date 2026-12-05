//go:build integration

package adgeography_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
	"github.com/yazhsab/planext4u-backend/internal/adgeography"
	"github.com/yazhsab/planext4u-backend/internal/adreconciliation"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

type feeTaxGeoReader struct {
	claims adcashevidence.GeographicClaims
	hook   func()
	outage bool
	calls  int
}

func (f *feeTaxGeoReader) ReadGeographicAllocation(context.Context, adcashevidence.Lookup) (adcashevidence.GeographicAllocation, error) {
	f.calls++
	if f.outage {
		return adcashevidence.GeographicAllocation{}, adcashevidence.ErrUnavailable
	}
	if f.hook != nil {
		hook := f.hook
		f.hook = nil
		hook()
	}
	h, err := adcashevidence.GeographicFingerprint(f.claims)
	return adcashevidence.GeographicAllocation{GeographicClaims: f.claims, ObservedAt: time.Now(), EvidenceSHA256: h}, err
}

func TestPostgresFeeTaxGeographicAuthorityTracksExactCurrentRevision(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "ADVERTISING_FEE_TAX_GEOGRAPHY_DATABASE_TEST_URL")
	basePool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	cfg := basePool.Config()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	guard := func(context.Context, pgx.Tx) error { return nil }
	newID := func() string { return "change-" + strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "") }
	o, pc := feeGeoOriginalFixture(t, "CASH_RECEIPT")
	base := adreconciliation.ApplyRequest{TenantID: pc.Scope.TenantID, CountryCode: "IN", Provider: pc.Scope.Provider, PublisherID: pc.Scope.PublisherID, SettlementAccountID: pc.Scope.SettlementAccountID, RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Verify exact geographic fee and tax approval"}
	previous := pc
	previous.Original.PublisherReference, previous.Original.AccountReference = "previous-original", "previous-bank"
	previous.Original.PublisherFinalizedAt = previous.Original.PublisherFinalizedAt.Add(-3 * time.Hour)
	previous.Original.AccountFinalizedAt = previous.Original.AccountFinalizedAt.Add(-3 * time.Hour)
	prevReader := feeGeoSourceReader{original: o, claims: previous}
	p, _ := prevReader.ReadRemittance(ctx, adcashevidence.Lookup{Scope: pc.Scope, Reference: "previous-original"})
	b, _ := prevReader.ReadBankMovement(ctx, adcashevidence.Lookup{Scope: pc.Scope, Reference: "previous-bank"})
	previous.Original.PublisherEvidenceSHA256, _ = adcashevidence.RemittanceFingerprint(p)
	previous.Original.AccountEvidenceSHA256, _ = adcashevidence.BankMovementFingerprint(b)
	prev := base
	prev.ChangeID, prev.RemittanceReference, prev.BankMovementReference = newID(), "previous-original", "previous-bank"
	if _, err := adreconciliation.NewService(pool, feeGeoSourceReader{original: o, claims: previous}).Apply(ctx, prev, guard, guard); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"CASH_RECEIPT", "NETTED_DEPOSIT", "ZERO_CASH_SETTLEMENT", "SPLIT_CREDIT_SETTLEMENT"} {
		t.Run(kind, func(t *testing.T) {
			o, pc := feeGeoOriginalFixture(t, kind)
			r := base
			r.ChangeID, r.RemittanceReference, r.BankMovementReference = newID(), pc.Original.PublisherReference, pc.Original.AccountReference
			cash := adreconciliation.NewService(pool, feeGeoSourceReader{original: o, claims: pc})
			var err error
			switch kind {
			case "CASH_RECEIPT":
				_, err = cash.Apply(ctx, r, guard, guard)
			case "NETTED_DEPOSIT":
				_, err = cash.ApplyNettedDeposit(ctx, r, guard, guard)
			case "ZERO_CASH_SETTLEMENT":
				_, err = cash.ApplyZeroCash(ctx, adreconciliation.ZeroCashRequest{ChangeID: r.ChangeID, TenantID: r.TenantID, CountryCode: r.CountryCode, Provider: r.Provider, PublisherID: r.PublisherID, SettlementAccountID: r.SettlementAccountID, RequestedBy: r.RequestedBy, ApprovedBy: r.ApprovedBy, Reason: r.Reason, PublisherSettlementReference: r.RemittanceReference, AccountConfirmationReference: r.BankMovementReference}, guard, guard)
			case "SPLIT_CREDIT_SETTLEMENT":
				_, err = cash.ApplySplitCredits(ctx, adreconciliation.SplitCreditRequest{ChangeID: r.ChangeID, TenantID: r.TenantID, CountryCode: r.CountryCode, Provider: r.Provider, PublisherID: r.PublisherID, SettlementAccountID: r.SettlementAccountID, RequestedBy: r.RequestedBy, ApprovedBy: r.ApprovedBy, Reason: r.Reason, PublisherRemittanceReference: r.RemittanceReference, AccountConfirmationReference: r.BankMovementReference}, guard, guard)
			}
			if err != nil {
				t.Fatal("source original", err)
			}
			var claims adcashevidence.GeographicClaims
			claims.Scope, claims.AuthorityID, claims.Basis, claims.BasisReference, claims.Currency = pc.Scope, "fee-geography", "VERIFIED_GEOGRAPHIC_REVENUE", "independent-fee-attribution", "INR"
			claims.NetAmountMinor, claims.Adjustments = pc.Original.AccountingAmountMinor, []adcashevidence.CashSource{}
			claims.Original = adcashevidence.CashSource{RemittanceAuthorityID: pc.Original.PublisherAuthorityID, RemittanceReference: pc.Original.PublisherReference, BankAuthorityID: pc.Original.AccountAuthorityID, BankMovementReference: pc.Original.AccountReference, AmountMinor: pc.Original.CashAmountMinor}
			// The owner supplies existing complete recovery and original witnesses;
			// this test does not construct substitute cash for non-cash settlements.
			var recovery, zero, split []byte
			if err := pool.QueryRow(ctx, `SELECT configuration.advertising_recovery_facts($1,'IN',$2),configuration.advertising_zero_cash_source($2),configuration.advertising_split_credit_source($2)`, r.TenantID, r.ChangeID).Scan(&recovery, &zero, &split); err != nil {
				t.Fatal(err)
			}
			var facts map[string]json.RawMessage
			if err := json.Unmarshal(recovery, &facts); err != nil {
				t.Fatal(err)
			}
			if raw := facts["cash"]; len(raw) > 0 && string(raw) != "null" {
				if err := json.Unmarshal(raw, &claims.Netting); err != nil {
					t.Fatal(err)
				}
			}
			if raw := facts["zero"]; len(raw) > 0 && string(raw) != "null" {
				if err := json.Unmarshal(raw, &claims.ZeroCashRecoveries); err != nil {
					t.Fatal(err)
				}
			}
			if raw := facts["split"]; len(raw) > 0 && string(raw) != "null" {
				if err := json.Unmarshal(raw, &claims.SplitCreditRecoveries); err != nil {
					t.Fatal(err)
				}
			}
			if len(zero) > 0 {
				if err := json.Unmarshal(zero, &claims.ZeroCashOriginal); err != nil {
					t.Fatal(err)
				}
				claims.Original = adcashevidence.CashSource{}
			}
			if len(split) > 0 {
				if err := json.Unmarshal(split, &claims.SplitCreditOriginal); err != nil {
					t.Fatal(err)
				}
				claims.Original = adcashevidence.CashSource{}
			}
			claims.Lines = []adcashevidence.GeographicLine{{PostalCode: "600001", AmountMinor: claims.NetAmountMinor * 3 / 5}, {PostalCode: "600002", AmountMinor: claims.NetAmountMinor - claims.NetAmountMinor*3/5}}
			claims.FinalizedAt = pc.FinalizedAt.Add(2 * time.Hour)
			geoReader := &feeTaxGeoReader{claims: claims}
			geo, err := adgeography.NewService(pool, geoReader, "fee-geography")
			if err != nil {
				t.Fatal(err)
			}
			if err = geo.Ready(ctx); err != nil {
				t.Fatal(err)
			}
			sequence := 0
			request := func(revision int64) adgeography.Request {
				sequence++
				geoReader.claims.Reference = fmt.Sprintf("geography-%s-%d", kind, sequence)
				return adgeography.Request{TenantID: r.TenantID, Country: "IN", ChangeID: newID(), OriginalChangeID: r.ChangeID, RequestedBy: r.RequestedBy, ApprovedBy: r.ApprovedBy, Reason: r.Reason, AuthorityID: "fee-geography", Reference: geoReader.claims.Reference, ExpectedRevision: revision}
			}
			first := request(0)
			if _, err := geo.Apply(ctx, first, guard, guard); err != nil {
				t.Fatal("legacy geographic allocation", err)
			}
			current := func(want bool) {
				t.Helper()
				var got bool
				if err := pool.QueryRow(ctx, `SELECT cash_current FROM configuration.advertising_geographic_status WHERE original_change_id=$1`, r.ChangeID).Scan(&got); err != nil || got != want {
					t.Fatal("wrong geographic currentness", got, want, err)
				}
			}
			lineIDs := func() string {
				t.Helper()
				var v string
				if err := pool.QueryRow(ctx, `SELECT jsonb_agg(jsonb_build_array(postal_code,id) ORDER BY postal_code)::text FROM configuration.advertising_geographic_revenue_sources WHERE authority->>'original_change_id'=$1`, r.ChangeID).Scan(&v); err != nil {
					t.Fatal(err)
				}
				return v
			}
			originalIDs := lineIDs()
			current(true)
			approve := func(revision int64) adcashevidence.GeographicFeeTax {
				t.Helper()
				f := adreconciliation.FeeTaxRequest{ChangeID: newID(), OriginalChangeID: r.ChangeID, TenantID: r.TenantID, CountryCode: r.CountryCode, Provider: r.Provider, PublisherID: r.PublisherID, SettlementAccountID: r.SettlementAccountID, RequestedBy: r.RequestedBy, ApprovedBy: r.ApprovedBy, Reason: r.Reason, ExpectedRevision: revision, StatementReference: fmt.Sprintf("fee-%s-%d", kind, revision+1), ConfirmationReference: fmt.Sprintf("confirm-%s-%d", kind, revision+1)}
				statement := pc
				statement.Reference = f.StatementReference
				statement.FinalizedAt = statement.FinalizedAt.Add(time.Duration(revision) * time.Nanosecond)
				statement.Charges = append([]adcashevidence.FeeTaxCharge(nil), statement.Charges...)
				statement.Charges[1].AmountMinor += revision
				statement.Charges[2].AmountMinor -= revision
				ph, _ := adcashevidence.FeeTaxStatementFingerprint(statement)
				ac := adcashevidence.FeeTaxConfirmationClaims{Scope: statement.Scope, AuthorityID: statement.Original.AccountAuthorityID, Reference: f.ConfirmationReference, PublisherAuthorityID: statement.AuthorityID, StatementReference: statement.Reference, StatementEvidenceSHA256: ph, AccountingPolicyReference: "india-net-settled-policy", RecognitionBasis: adcashevidence.FeeTaxCashRecognitionBasis, Currency: "INR", ConfirmedAt: statement.FinalizedAt.Add(time.Hour)}
				ah, _ := adcashevidence.FeeTaxConfirmationFingerprint(ac)
				e := feeGeoTaxReader{feeGeoSourceReader: feeGeoSourceReader{original: o, claims: statement}, statement: func(context.Context, adcashevidence.Lookup) (adcashevidence.FeeTaxStatement, error) {
					return adcashevidence.FeeTaxStatement{FeeTaxStatementClaims: statement, ObservedAt: time.Now(), EvidenceSHA256: ph}, nil
				}, confirmation: func(context.Context, adcashevidence.Lookup) (adcashevidence.FeeTaxConfirmation, error) {
					return adcashevidence.FeeTaxConfirmation{FeeTaxConfirmationClaims: ac, ObservedAt: time.Now(), EvidenceSHA256: ah}, nil
				}}
				if _, err := adreconciliation.NewService(pool, e).ApplyFeeTax(ctx, f, guard, guard); err != nil {
					t.Fatal("approve fee revision", err)
				}
				var raw []byte
				if err := pool.QueryRow(ctx, `SELECT configuration.advertising_fee_tax_facts($1,'IN',$2)`, r.TenantID, r.ChangeID).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				var w adcashevidence.GeographicFeeTax
				if err := json.Unmarshal(raw, &w); err != nil {
					t.Fatal(err)
				}
				return w
			}
			fee := approve(0)
			current(false)
			if originalIDs != lineIDs() {
				t.Fatal("fee disclosure changed postal identities")
			}
			t.Run("missing witness rejected", func(t *testing.T) {
				q := request(1)
				if _, err := geo.Apply(ctx, q, guard, guard); !errors.Is(err, adgeography.ErrEvidence) {
					t.Fatal("missing fee witness accepted", err)
				}
			})
			geoReader.claims.FeeTax = &fee
			geoReader.claims.FinalizedAt = fee.ConfirmedAt.Add(10 * time.Nanosecond)
			for _, tc := range []struct {
				name string
				edit func(*adcashevidence.GeographicFeeTax)
			}{
				{"change", func(w *adcashevidence.GeographicFeeTax) { w.ChangeID = newID() }}, {"revision", func(w *adcashevidence.GeographicFeeTax) { w.Revision++ }},
				{"statement reference", func(w *adcashevidence.GeographicFeeTax) { w.StatementReference += "-other" }}, {"confirmation reference", func(w *adcashevidence.GeographicFeeTax) { w.ConfirmationReference += "-other" }},
				{"statement digest", func(w *adcashevidence.GeographicFeeTax) { w.StatementEvidenceSHA256 = strings.Repeat("a", 64) }}, {"confirmation digest", func(w *adcashevidence.GeographicFeeTax) { w.ConfirmationEvidenceSHA256 = strings.Repeat("b", 64) }},
				{"policy", func(w *adcashevidence.GeographicFeeTax) { w.AccountingPolicyReference += "-other" }}, {"tax classification", func(w *adcashevidence.GeographicFeeTax) { w.TaxExpenseMinor++; w.TaxReceivableMinor-- }},
				{"statement nanosecond", func(w *adcashevidence.GeographicFeeTax) {
					w.StatementFinalizedAt = w.StatementFinalizedAt.Add(time.Nanosecond)
				}}, {"confirmation nanosecond", func(w *adcashevidence.GeographicFeeTax) { w.ConfirmedAt = w.ConfirmedAt.Add(time.Nanosecond) }},
			} {
				t.Run("substitution/"+tc.name, func(t *testing.T) {
					copy := fee
					tc.edit(&copy)
					geoReader.claims.FeeTax = &copy
					q := request(1)
					if _, err := geo.Apply(ctx, q, guard, guard); !errors.Is(err, adgeography.ErrEvidence) {
						t.Fatal("unrelated fee authority accepted", err)
					}
					geoReader.claims.FeeTax = &fee
				})
			}
			t.Run("owner rejects one nanosecond early direct write", func(t *testing.T) {
				q := request(1)
				proof := geoReader.claims
				proof.FinalizedAt = fee.ConfirmedAt.Add(-time.Nanosecond)
				raw, _ := json.Marshal(proof)
				h, _ := adcashevidence.GeographicFingerprint(proof)
				tx, err := pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback(ctx)
				_, err = tx.Exec(ctx, `INSERT INTO configuration.advertising_geographic_allocations(change_id,original_change_id,tenant_id,country_code,revision,requested_by,approved_by,request_sha256,authority_id,reference,evidence_sha256,claims) VALUES($1,$2,$3,'IN',2,$4,$5,$6,$7,$8,$9,$10)`, q.ChangeID, r.ChangeID, r.TenantID, r.RequestedBy, r.ApprovedBy, strings.Repeat("a", 64), q.AuthorityID, q.Reference, h, raw)
				var p *pgconn.PgError
				if !errors.As(err, &p) || p.Code != "23514" {
					t.Fatal("early direct evidence accepted", err)
				}
			})
			second := request(1)
			if _, err := geo.Apply(ctx, second, guard, guard); err != nil {
				t.Fatal("exact fee geographic approval", err)
			}
			current(true)
			if originalIDs != lineIDs() {
				t.Fatal("geographic revision changed stable PIN IDs")
			}
			secondFee := approve(1)
			current(false)
			t.Run("same net amount requires current fee revision", func(t *testing.T) {
				q := request(2)
				if _, err := geo.Apply(ctx, q, guard, guard); !errors.Is(err, adgeography.ErrEvidence) {
					t.Fatal("same net stale witness accepted", err)
				}
			})
			geoReader.claims.FeeTax = &secondFee
			geoReader.claims.FinalizedAt = secondFee.ConfirmedAt.Add(10 * time.Nanosecond)
			third := request(2)
			if _, err := geo.Apply(ctx, third, guard, guard); err != nil {
				t.Fatal(err)
			}
			current(true)
			var thirdFee adcashevidence.GeographicFeeTax
			t.Run("fee revision during lookup defeats stale allocation", func(t *testing.T) {
				geoReader.hook = func() { thirdFee = approve(2) }
				q := request(3)
				if _, err := geo.Apply(ctx, q, guard, guard); !errors.Is(err, adgeography.ErrEvidence) {
					t.Fatal("fee race accepted stale allocation", err)
				}
				current(false)
			})
			geoReader.claims.FeeTax = &thirdFee
			geoReader.claims.FinalizedAt = thirdFee.ConfirmedAt.Add(10 * time.Nanosecond)
			fourth := request(3)
			if _, err := geo.Apply(ctx, fourth, guard, guard); err != nil {
				t.Fatal(err)
			}
			current(true)
			if originalIDs != lineIDs() {
				t.Fatal("fee race changed original PIN IDs")
			}
			t.Run("historical exact replay during source outage", func(t *testing.T) {
				geoReader.outage = true
				defer func() { geoReader.outage = false }()
				before := geoReader.calls
				v, err := geo.Apply(ctx, first, guard, guard)
				if err != nil || v.Revision != 1 || geoReader.calls != before {
					t.Fatal("historical replay repeated source lookup", v, err)
				}
				current(true)
			})
			for _, table := range []string{"advertising_fee_tax_statements", "advertising_fee_tax_claims", "advertising_fee_tax_proof_claims"} {
				t.Run("damaged owner history/"+table, func(t *testing.T) {
					tx, err := root.Begin(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer tx.Rollback(ctx)
					if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
						t.Fatal(err)
					}
					if _, err = tx.Exec(ctx, `DELETE FROM configuration.`+pgx.Identifier{table}.Sanitize()+` WHERE change_id=$1`, thirdFee.ChangeID); err != nil {
						t.Fatal(err)
					}
					if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role=origin;SET LOCAL ROLE planext4u_admin_runtime`); err != nil {
						t.Fatal(err)
					}
					var current, unsupported bool
					if err := tx.QueryRow(ctx, `SELECT cash_current,configuration.advertising_fee_tax_facts($1,'IN',$2)?'unsupported' FROM configuration.advertising_geographic_status WHERE original_change_id=$2`, r.TenantID, r.ChangeID).Scan(&current, &unsupported); err != nil || current || !unsupported {
						t.Fatal("lost lineage restored earnings", current, unsupported, err)
					}
				})
			}
			if kind == "CASH_RECEIPT" {
				t.Run("maximum geographic line set evaluates fee authority once per parent", func(t *testing.T) {
					geoReader.claims.Lines = make([]adcashevidence.GeographicLine, 100000)
					for i := range 99998 {
						geoReader.claims.Lines[i] = adcashevidence.GeographicLine{PostalCode: fmt.Sprint(100000 + i), AmountMinor: 1}
					}
					geoReader.claims.Lines[99998], geoReader.claims.Lines[99999] = adcashevidence.GeographicLine{PostalCode: "600001", AmountMinor: 1}, adcashevidence.GeographicLine{PostalCode: "600002", AmountMinor: 1}
					q := request(4)
					bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
					defer cancel()
					if _, err := geo.Apply(bounded, q, guard, guard); err != nil {
						t.Fatal("bounded maximum-line allocation", err)
					}
					var count int
					var total int64
					var eligible bool
					if err := pool.QueryRow(bounded, `SELECT count(*),sum(revenue_minor),bool_and(eligible) FROM configuration.advertising_geographic_revenue_sources WHERE authority->>'original_change_id'=$1`, r.ChangeID).Scan(&count, &total, &eligible); err != nil || count != 100000 || total != 100000 || !eligible {
						t.Fatal("maximum-line current fee authority", count, total, eligible, err)
					}
				})
			}
			var actual, remaining int64
			if err := pool.QueryRow(ctx, `SELECT r.cash_amount_minor,b.remaining_minor FROM configuration.advertising_accounting_receipts r JOIN configuration.advertising_cash_receipt_balances b ON b.original_change_id=r.change_id WHERE r.change_id=$1`, r.ChangeID).Scan(&actual, &remaining); err != nil || actual != pc.Original.CashAmountMinor || remaining != pc.Original.AccountingAmountMinor {
				t.Fatal("fee cost disclosure changed cash or accounting basis", actual, remaining, err)
			}
		})
	}
}
