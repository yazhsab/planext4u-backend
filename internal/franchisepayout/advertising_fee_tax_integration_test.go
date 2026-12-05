//go:build integration

package franchisepayout

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
	"github.com/yazhsab/planext4u-backend/internal/adreconciliation"
)

type payoutFeeEvidence struct {
	*advertisingPayoutEvidence
	statement    adcashevidence.FeeTaxStatement
	confirmation adcashevidence.FeeTaxConfirmation
}

func (f payoutFeeEvidence) ReadFeeTaxStatement(context.Context, adcashevidence.Lookup) (adcashevidence.FeeTaxStatement, error) {
	return f.statement, nil
}
func (f payoutFeeEvidence) ReadFeeTaxConfirmation(context.Context, adcashevidence.Lookup) (adcashevidence.FeeTaxConfirmation, error) {
	return f.confirmation, nil
}

func approveFeePayoutEvidence(t *testing.T, ctx context.Context, pool *pgxpool.Pool, proof *advertisingPayoutEvidence, r adreconciliation.ApplyRequest, original adreconciliation.Receipt) *adcashevidence.GeographicFeeTax {
	t.Helper()
	p, err := proof.ReadRemittance(ctx, adcashevidence.Lookup{Scope: proof.claims.Scope, Reference: r.RemittanceReference})
	if err != nil {
		t.Fatal(err)
	}
	b, err := proof.ReadBankMovement(ctx, adcashevidence.Lookup{Scope: proof.claims.Scope, Reference: r.BankMovementReference})
	if err != nil {
		t.Fatal(err)
	}
	pc := adcashevidence.FeeTaxStatementClaims{Scope: p.Scope, AuthorityID: p.AuthorityID, Reference: "payout-fee-statement", Currency: "INR", GrossAmountMinor: original.AmountMinor + 6360, FinalizedAt: proof.now.Add(-45 * time.Second),
		Original: adcashevidence.FeeTaxSource{Kind: "CASH_RECEIPT", PublisherAuthorityID: p.AuthorityID, PublisherReference: p.Reference, PublisherEvidenceSHA256: p.EvidenceSHA256, AccountAuthorityID: b.AuthorityID, AccountReference: b.Reference, AccountEvidenceSHA256: b.EvidenceSHA256,
			CashAmountMinor: original.AmountMinor, AccountingAmountMinor: original.AmountMinor, CreditCount: 1, PublisherFinalizedAt: p.FinalizedAt, AccountFinalizedAt: b.SettledAt}, Charges: []adcashevidence.FeeTaxCharge{
			{Reference: "fee", Kind: "FEE", Treatment: "EXPENSE", DocumentReference: "payout-fee-document", AmountMinor: 2000, AssessedAt: proof.now.Add(-50 * time.Second)},
			{Reference: "tax-expense", Kind: "TAX", Treatment: "EXPENSE", DocumentReference: "payout-tax-document", TaxJurisdiction: "IN", AmountMinor: 360, AssessedAt: proof.now.Add(-50 * time.Second)},
			{Reference: "tax-asset", Kind: "TAX", Treatment: "RECOVERABLE_ASSET", DocumentReference: "payout-asset-document", TaxJurisdiction: "IN", AmountMinor: 4000, AssessedAt: proof.now.Add(-50 * time.Second)}}}
	ph, _ := adcashevidence.FeeTaxStatementFingerprint(pc)
	ac := adcashevidence.FeeTaxConfirmationClaims{Scope: p.Scope, AuthorityID: b.AuthorityID, Reference: "payout-fee-confirmation", PublisherAuthorityID: p.AuthorityID, StatementReference: pc.Reference, StatementEvidenceSHA256: ph, AccountingPolicyReference: "india-payout-net-settled-policy", RecognitionBasis: adcashevidence.FeeTaxCashRecognitionBasis, Currency: "INR", ConfirmedAt: pc.FinalizedAt.Add(15 * time.Second)}
	ah, _ := adcashevidence.FeeTaxConfirmationFingerprint(ac)
	reader := payoutFeeEvidence{advertisingPayoutEvidence: proof, statement: adcashevidence.FeeTaxStatement{FeeTaxStatementClaims: pc, ObservedAt: time.Now(), EvidenceSHA256: ph}, confirmation: adcashevidence.FeeTaxConfirmation{FeeTaxConfirmationClaims: ac, ObservedAt: time.Now(), EvidenceSHA256: ah}}
	guard := func(context.Context, pgx.Tx) error { return nil }
	sum := sha256.Sum256([]byte("fee-tax/" + r.ChangeID))
	change := "change-" + hex.EncodeToString(sum[:])
	if _, err := adreconciliation.NewService(pool, reader).ApplyFeeTax(ctx, adreconciliation.FeeTaxRequest{ChangeID: change, OriginalChangeID: original.ChangeID, TenantID: r.TenantID, CountryCode: r.CountryCode, Provider: r.Provider, PublisherID: r.PublisherID, SettlementAccountID: r.SettlementAccountID, RequestedBy: r.RequestedBy, ApprovedBy: r.ApprovedBy, Reason: r.Reason, StatementReference: pc.Reference, ConfirmationReference: ac.Reference}, guard, guard); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := pool.QueryRow(ctx, `SELECT configuration.advertising_fee_tax_facts($1,'IN',$2)`, r.TenantID, original.ChangeID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var witness adcashevidence.GeographicFeeTax
	if err := json.Unmarshal(raw, &witness); err != nil {
		t.Fatal(err)
	}
	return &witness
}
