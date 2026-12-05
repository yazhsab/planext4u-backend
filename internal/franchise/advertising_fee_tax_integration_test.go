//go:build integration

package franchise

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
	"github.com/yazhsab/planext4u-backend/internal/adgeography"
	"github.com/yazhsab/planext4u-backend/internal/adreconciliation"
)

type franchiseFeeEvidence struct {
	*franchiseAdvertisingEvidence
	statement    adcashevidence.FeeTaxStatement
	confirmation adcashevidence.FeeTaxConfirmation
}

func (f franchiseFeeEvidence) ReadFeeTaxStatement(context.Context, adcashevidence.Lookup) (adcashevidence.FeeTaxStatement, error) {
	return f.statement, nil
}
func (f franchiseFeeEvidence) ReadFeeTaxConfirmation(context.Context, adcashevidence.Lookup) (adcashevidence.FeeTaxConfirmation, error) {
	return f.confirmation, nil
}

func testFeeFranchiseReapproval(t *testing.T, f *revenueFixture, proof *franchiseAdvertisingEvidence, req adreconciliation.ApplyRequest, original adreconciliation.Receipt,
	geo *adgeography.Service, allocation adgeography.Request, ids, micros []string, period Period, batch string, stored Statement) {
	t.Helper()
	guard := func(context.Context, pgx.Tx) error { return nil }
	pub, err := proof.ReadRemittance(f.ctx, adcashevidence.Lookup{Scope: proof.claims.Scope, Reference: req.RemittanceReference})
	if err != nil {
		t.Fatal(err)
	}
	bank, err := proof.ReadBankMovement(f.ctx, adcashevidence.Lookup{Scope: proof.claims.Scope, Reference: req.BankMovementReference})
	if err != nil {
		t.Fatal(err)
	}
	var unchanged string
	if err := f.pool.QueryRow(f.ctx, `SELECT to_jsonb(c)::text||':'||g.unadjusted_minor::text FROM configuration.advertising_cash_receipts c JOIN configuration.advertising_cash_change_claims g USING(change_id) WHERE change_id=$1`, original.ChangeID).Scan(&unchanged); err != nil {
		t.Fatal(err)
	}
	payable := func(want bool) {
		t.Helper()
		tx, err := f.restricted.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(f.ctx)
		err = ValidatePayableBatch(f.ctx, tx, f.a.TenantID, "IN", batch)
		if want && err != nil || !want && !errors.Is(err, ErrIncomplete) {
			t.Fatal("wrong current fee payout authority", want, err)
		}
	}
	var latest adreconciliation.FeeTaxReceipt
	for revision := int64(0); revision < 2; revision++ {
		t.Run(fmt.Sprintf("fee revision %d", revision+1), func(t *testing.T) {
			statement := adcashevidence.FeeTaxStatementClaims{Scope: proof.claims.Scope, AuthorityID: pub.AuthorityID, Reference: fmt.Sprintf("franchise-fee-statement-%d", revision+1), Currency: "INR",
				Original: adcashevidence.FeeTaxSource{Kind: "CASH_RECEIPT", PublisherAuthorityID: pub.AuthorityID, PublisherReference: pub.Reference, PublisherEvidenceSHA256: pub.EvidenceSHA256, AccountAuthorityID: bank.AuthorityID, AccountReference: bank.Reference, AccountEvidenceSHA256: bank.EvidenceSHA256,
					CashAmountMinor: original.AmountMinor, AccountingAmountMinor: original.AmountMinor, CreditCount: 1, PublisherFinalizedAt: pub.FinalizedAt, AccountFinalizedAt: bank.SettledAt},
				GrossAmountMinor: original.AmountMinor + 6360, FinalizedAt: proof.now.Add(-45 * time.Second).Add(time.Duration(revision) * time.Nanosecond), Charges: []adcashevidence.FeeTaxCharge{
					{Reference: "fee", Kind: "FEE", Treatment: "EXPENSE", DocumentReference: "fee-document", AmountMinor: 2000, AssessedAt: proof.now.Add(-50 * time.Second)},
					{Reference: "tax-expense", Kind: "TAX", Treatment: "EXPENSE", DocumentReference: "tax-document", TaxJurisdiction: "IN", AmountMinor: 360 + revision, AssessedAt: proof.now.Add(-50 * time.Second)},
					{Reference: "tax-asset", Kind: "TAX", Treatment: "RECOVERABLE_ASSET", DocumentReference: "asset-document", TaxJurisdiction: "IN", AmountMinor: 4000 - revision, AssessedAt: proof.now.Add(-50 * time.Second)}}}
			ph, _ := adcashevidence.FeeTaxStatementFingerprint(statement)
			confirmation := adcashevidence.FeeTaxConfirmationClaims{Scope: statement.Scope, AuthorityID: bank.AuthorityID, Reference: fmt.Sprintf("franchise-fee-confirmation-%d", revision+1), PublisherAuthorityID: pub.AuthorityID,
				StatementReference: statement.Reference, StatementEvidenceSHA256: ph, AccountingPolicyReference: "india-franchise-net-cash-policy", RecognitionBasis: adcashevidence.FeeTaxCashRecognitionBasis, Currency: "INR", ConfirmedAt: statement.FinalizedAt.Add(15 * time.Second)}
			ah, _ := adcashevidence.FeeTaxConfirmationFingerprint(confirmation)
			reader := franchiseFeeEvidence{franchiseAdvertisingEvidence: proof, statement: adcashevidence.FeeTaxStatement{FeeTaxStatementClaims: statement, ObservedAt: time.Now(), EvidenceSHA256: ph}, confirmation: adcashevidence.FeeTaxConfirmation{FeeTaxConfirmationClaims: confirmation, ObservedAt: time.Now(), EvidenceSHA256: ah}}
			latest, err = adreconciliation.NewService(f.restricted, reader).ApplyFeeTax(f.ctx, adreconciliation.FeeTaxRequest{ChangeID: advertisingChange(f.a.TenantID + statement.Reference), OriginalChangeID: original.ChangeID, TenantID: req.TenantID, CountryCode: req.CountryCode, Provider: req.Provider, PublisherID: req.PublisherID, SettlementAccountID: req.SettlementAccountID,
				RequestedBy: req.RequestedBy, ApprovedBy: req.ApprovedBy, Reason: req.Reason, StatementReference: statement.Reference, ConfirmationReference: confirmation.Reference, ExpectedRevision: revision}, guard, guard)
			if err != nil {
				t.Fatal(err)
			}
			payable(false)
			if _, err := rebuildRetainedStatement(f.ctx, f.restricted, f.a.TenantID, "IN", stored); !errors.Is(err, ErrIncomplete) {
				t.Fatal("retained payout ignored new fee authority", err)
			}
			var raw []byte
			if err := f.restricted.QueryRow(f.ctx, `SELECT configuration.advertising_fee_tax_facts($1,'IN',$2)`, req.TenantID, original.ChangeID).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var witness adcashevidence.GeographicFeeTax
			if err := json.Unmarshal(raw, &witness); err != nil {
				t.Fatal(err)
			}
			proof.claims.FeeTax = &witness
			proof.claims.Reference = fmt.Sprintf("fee-allocation-%d", revision+1)
			proof.claims.FinalizedAt = witness.ConfirmedAt.Add(10 * time.Nanosecond)
			allocation.ChangeID, allocation.Reference, allocation.ExpectedRevision = advertisingChange(f.a.TenantID+proof.claims.Reference), proof.claims.Reference, revision+1
			if _, err := geo.Apply(f.ctx, allocation, guard, guard); err != nil {
				t.Fatal(err)
			}
			payable(false)
			// The posted period must be reversed before a replacement can close.
			rawPeriod, _ := json.Marshal(period)
			attempt := f.a
			attempt.ChangeID = uuid.NewString()
			if err := f.service.Apply(f.ctx, attempt, PostDistribution, uuid.NewString(), rawPeriod); !errors.Is(err, ErrConflict) {
				t.Fatal("posted period was replaced", err)
			}
			var priorSnapshot string
			if err := f.restricted.QueryRow(f.ctx, `SELECT snapshot::text FROM fulfillment.franchise_batches WHERE id=$1`, batch).Scan(&priorSnapshot); err != nil {
				t.Fatal(err)
			}
			f.apply(ReverseDistribution, batch, map[string]string{"batch_id": batch})
			f.rejected(PostDistribution, uuid.NewString(), period)
			for i, id := range ids {
				f.apply(AmendProfit, id, CostAmendment{ProfitRecord: ProfitRecord{SourceKind: SourceAdvertising, SourceID: id, MicroCenterID: micros[i], Costs: Costs{OperatingExpensesMinor: 5000000}, EvidenceReference: "additional-costs-excluding-source-withholding"}, ExpectedRevision: revision + 1})
				if i == 0 {
					f.rejected(PostDistribution, uuid.NewString(), period)
				}
			}
			var after string
			if err := f.restricted.QueryRow(f.ctx, `SELECT snapshot::text FROM fulfillment.franchise_batches WHERE id=$1`, batch).Scan(&after); err != nil || after != priorSnapshot {
				t.Fatal("fee reapproval rewrote posted history", err)
			}
			batch = uuid.NewString()
			f.apply(PostDistribution, batch, period)
			if err := f.restricted.QueryRow(f.ctx, `SELECT snapshot FROM fulfillment.franchise_batches WHERE id=$1`, batch).Scan(&raw); err != nil || json.Unmarshal(raw, &stored) != nil {
				t.Fatal(err)
			}
			if stored.NetProfitMinor != 10000000 || stored.PlatformRetainedMinor != 7600000 {
				t.Fatal("withheld costs were deducted again or a tax asset became cash", stored)
			}
			pools := map[string]int64{}
			for _, pool := range stored.Pools {
				pools[pool.Pool.Tier] += pool.Pool.AmountMinor
			}
			if pools["MICRO"] != 800000 || pools["MINI"] != 900000 || pools["MASTER"] != 700000 {
				t.Fatal("PRD pools changed", pools)
			}
			payable(true)
			if _, err := rebuildRetainedStatement(f.ctx, f.restricted, f.a.TenantID, "IN", stored); err != nil {
				t.Fatal("current retained fee authority", err)
			}
		})
	}
	t.Run("missing private fee lineage blocks payable and retained paths", func(t *testing.T) {
		tx, err := f.pool.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(f.ctx)
		if _, err = tx.Exec(f.ctx, `SET LOCAL session_replication_role=replica`); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(f.ctx, `DELETE FROM configuration.advertising_fee_tax_proof_claims WHERE change_id=$1`, latest.ChangeID); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(f.ctx, `SET LOCAL session_replication_role=origin;SET LOCAL ROLE planext4u_admin_runtime`); err != nil {
			t.Fatal(err)
		}
		if err := ValidatePayableBatch(f.ctx, tx, f.a.TenantID, "IN", batch); !errors.Is(err, ErrIncomplete) {
			t.Fatal("missing fee proof restored payable cash", err)
		}
		if _, err := rebuildRetainedStatement(f.ctx, tx, f.a.TenantID, "IN", stored); !errors.Is(err, ErrIncomplete) {
			t.Fatal("retained payout lost fee lineage", err)
		}
	})
	var after string
	if err := f.pool.QueryRow(f.ctx, `SELECT to_jsonb(c)::text||':'||g.unadjusted_minor::text FROM configuration.advertising_cash_receipts c JOIN configuration.advertising_cash_change_claims g USING(change_id) WHERE change_id=$1`, original.ChangeID).Scan(&after); err != nil || unchanged != after {
		t.Fatal("fee approvals changed original cash", err)
	}
}
