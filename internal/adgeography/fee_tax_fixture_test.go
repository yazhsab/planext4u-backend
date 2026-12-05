//go:build integration

package adgeography_test

import (
	"context"
	"encoding/json"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
	"strings"
	"testing"
	"time"
)

// Authentic canonical original claims shared by the fee/geographic owner test.
type feeGeoOriginalSnapshot struct {
	scope                    adcashevidence.Scope
	currency                 string
	source                   adcashevidence.FeeTaxSource
	recordedAt               time.Time
	publisherRaw, accountRaw []byte
	nettingSHA256            *string
}

func feeGeoDecode(raw []byte, target any) bool { return json.Unmarshal(raw, target) == nil }

func feeGeoOriginalFixture(t *testing.T, kind string) (feeGeoOriginalSnapshot, adcashevidence.FeeTaxStatementClaims) {
	t.Helper()
	scope := adcashevidence.Scope{TenantID: "11111111-1111-4111-8111-111111111111", CountryCode: "IN", Provider: "ADMOB", PublisherID: "publisher-original", SettlementAccountID: "account-original"}
	pubTime := time.Date(2026, 11, 1, 6, 0, 0, 789, time.UTC)
	accountTime := time.Date(2026, 11, 1, 7, 0, 0, 321, time.UTC)
	s := adcashevidence.FeeTaxSource{Kind: kind, PublisherAuthorityID: "publisher-source", PublisherReference: "publisher-" + strings.ToLower(kind),
		AccountAuthorityID: "bank-source", AccountReference: "account-" + strings.ToLower(kind), CashAmountMinor: 100000, AccountingAmountMinor: 100000, CreditCount: 1,
		PublisherFinalizedAt: pubTime, AccountFinalizedAt: accountTime}
	o := feeGeoOriginalSnapshot{scope: scope, currency: "INR", recordedAt: accountTime.Add(time.Hour)}
	deductions := []adcashevidence.NettingDeduction{{OriginalRemittanceReference: "previous-original", Reference: "correction-" + strings.ToLower(kind), AmountMinor: 20000, FinalizedAt: pubTime.Add(-time.Hour)}}
	marshal := func(v any) []byte {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	fingerprint := func(h string, err error) string {
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	switch kind {
	case "CASH_RECEIPT":
		s.PublisherEvidenceSHA256 = fingerprint(adcashevidence.RemittanceFingerprint(adcashevidence.Remittance{Scope: scope, AuthorityID: s.PublisherAuthorityID, Reference: s.PublisherReference, Currency: "INR", AmountMinor: s.CashAmountMinor, FinalizedAt: pubTime}))
	case "NETTED_DEPOSIT":
		s.AccountingAmountMinor += 20000
		pc := adcashevidence.NettedRemittanceClaims{Scope: scope, AuthorityID: s.PublisherAuthorityID, Reference: s.PublisherReference, Currency: "INR", AmountMinor: s.CashAmountMinor, GrossAmountMinor: s.AccountingAmountMinor, Deductions: deductions, FinalizedAt: pubTime}
		s.PublisherEvidenceSHA256 = fingerprint(adcashevidence.NettedRemittanceFingerprint(pc))
		o.publisherRaw = marshal(pc)
		h := s.PublisherEvidenceSHA256
		o.nettingSHA256 = &h
	case "ZERO_CASH_SETTLEMENT":
		s.AccountingAmountMinor, s.CashAmountMinor, s.CreditCount = 20000, 0, 0
		pc := adcashevidence.ZeroCashClaims{Scope: scope, AuthorityID: s.PublisherAuthorityID, Reference: s.PublisherReference, Currency: "INR", AmountMinor: 0, GrossAmountMinor: s.AccountingAmountMinor, Deductions: deductions, FinalizedAt: pubTime}
		s.PublisherEvidenceSHA256 = fingerprint(adcashevidence.ZeroCashFingerprint(pc))
		ac := adcashevidence.NonCashConfirmationClaims{Scope: scope, AuthorityID: s.AccountAuthorityID, Reference: s.AccountReference, Basis: "FULLY_OFFSET_NO_TRANSFER", PublisherAuthorityID: s.PublisherAuthorityID, PublisherSettlementReference: s.PublisherReference, PublisherEvidenceSHA256: s.PublisherEvidenceSHA256, Currency: "INR", CashAmountMinor: 0, FinalizedAt: accountTime}
		s.AccountEvidenceSHA256 = fingerprint(adcashevidence.NonCashConfirmationFingerprint(ac))
		o.publisherRaw, o.accountRaw = marshal(pc), marshal(ac)
	case "SPLIT_CREDIT_SETTLEMENT":
		s.AccountingAmountMinor += 20000
		s.CreditCount = 2
		pc := adcashevidence.SplitRemittanceClaims{Scope: scope, AuthorityID: s.PublisherAuthorityID, Reference: s.PublisherReference, Currency: "INR", AmountMinor: s.CashAmountMinor, GrossAmountMinor: s.AccountingAmountMinor, Deductions: deductions,
			Transfers: []adcashevidence.SplitTransfer{{Reference: "transfer-a", AmountMinor: 40000, IssuedAt: pubTime.Add(-time.Minute)}, {Reference: "transfer-b", AmountMinor: 60000, IssuedAt: pubTime.Add(-time.Minute)}}, FinalizedAt: pubTime}
		s.PublisherEvidenceSHA256 = fingerprint(adcashevidence.SplitRemittanceFingerprint(pc))
		ac := adcashevidence.SplitCreditConfirmationClaims{Scope: scope, AuthorityID: s.AccountAuthorityID, Reference: s.AccountReference, PublisherAuthorityID: s.PublisherAuthorityID, PublisherRemittanceReference: s.PublisherReference, PublisherEvidenceSHA256: s.PublisherEvidenceSHA256, Currency: "INR", AmountMinor: s.CashAmountMinor,
			Credits: []adcashevidence.SplitCredit{{TransferReference: "transfer-a", BankMovementReference: "movement-a", AmountMinor: 40000, SettledAt: accountTime.Add(-time.Minute)}, {TransferReference: "transfer-b", BankMovementReference: "movement-b", AmountMinor: 60000, SettledAt: accountTime.Add(-time.Minute)}}, FinalizedAt: accountTime}
		s.AccountEvidenceSHA256 = fingerprint(adcashevidence.SplitCreditConfirmationFingerprint(ac))
		o.publisherRaw, o.accountRaw = marshal(pc), marshal(ac)
	default:
		t.Fatal("unknown fixture kind", kind)
	}
	if s.AccountEvidenceSHA256 == "" {
		s.AccountEvidenceSHA256 = fingerprint(adcashevidence.BankMovementFingerprint(adcashevidence.BankMovement{Scope: scope, AuthorityID: s.AccountAuthorityID, Reference: s.AccountReference, RemittanceAuthorityID: s.PublisherAuthorityID, RemittanceReference: s.PublisherReference, Currency: "INR", AmountMinor: s.CashAmountMinor, SettledAt: accountTime}))
	}
	o.source = s
	o.source.PublisherFinalizedAt, o.source.AccountFinalizedAt = pubTime.Truncate(time.Microsecond), accountTime.Truncate(time.Microsecond)
	statement := adcashevidence.FeeTaxStatementClaims{Scope: scope, AuthorityID: s.PublisherAuthorityID, Reference: "statement-original", Currency: "INR", Original: s, GrossAmountMinor: s.AccountingAmountMinor + 2180, FinalizedAt: accountTime.Add(2 * time.Hour),
		Charges: []adcashevidence.FeeTaxCharge{
			{Reference: "fee-original", Kind: "FEE", Treatment: "EXPENSE", DocumentReference: "fee-document", AmountMinor: 1000, AssessedAt: pubTime},
			{Reference: "tax-expense", Kind: "TAX", Treatment: "EXPENSE", DocumentReference: "tax-document", TaxJurisdiction: "IN", AmountMinor: 180, AssessedAt: pubTime},
			{Reference: "tax-asset", Kind: "TAX", Treatment: "RECOVERABLE_ASSET", DocumentReference: "asset-document", TaxJurisdiction: "IN", AmountMinor: 1000, AssessedAt: pubTime},
		}}
	return o, statement
}

type feeGeoSourceReader struct {
	original feeGeoOriginalSnapshot
	claims   adcashevidence.FeeTaxStatementClaims
}

func (f feeGeoSourceReader) ReadRemittance(_ context.Context, l adcashevidence.Lookup) (adcashevidence.Remittance, error) {
	s := f.claims.Original
	return adcashevidence.Remittance{Scope: l.Scope, AuthorityID: s.PublisherAuthorityID, Reference: l.Reference, Currency: "INR", AmountMinor: s.CashAmountMinor,
		FinalizedAt: s.PublisherFinalizedAt, ObservedAt: f.original.recordedAt, EvidenceSHA256: s.PublisherEvidenceSHA256}, nil
}
func (f feeGeoSourceReader) ReadBankMovement(_ context.Context, l adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
	s := f.claims.Original
	return adcashevidence.BankMovement{Scope: l.Scope, AuthorityID: s.AccountAuthorityID, Reference: l.Reference, Currency: "INR", AmountMinor: s.CashAmountMinor,
		RemittanceAuthorityID: s.PublisherAuthorityID, RemittanceReference: s.PublisherReference, SettledAt: s.AccountFinalizedAt, ObservedAt: f.original.recordedAt, EvidenceSHA256: s.AccountEvidenceSHA256}, nil
}
func (f feeGeoSourceReader) ReadNettedRemittance(context.Context, adcashevidence.Lookup) (adcashevidence.NettedRemittance, error) {
	var c adcashevidence.NettedRemittanceClaims
	if !feeGeoDecode(f.original.publisherRaw, &c) {
		return adcashevidence.NettedRemittance{}, adcashevidence.ErrUnavailable
	}
	return adcashevidence.NettedRemittance{NettedRemittanceClaims: c, ObservedAt: f.original.recordedAt, EvidenceSHA256: f.claims.Original.PublisherEvidenceSHA256}, nil
}
func (f feeGeoSourceReader) ReadZeroCashSettlement(context.Context, adcashevidence.Lookup) (adcashevidence.ZeroCashSettlement, error) {
	var c adcashevidence.ZeroCashClaims
	if !feeGeoDecode(f.original.publisherRaw, &c) {
		return adcashevidence.ZeroCashSettlement{}, adcashevidence.ErrUnavailable
	}
	return adcashevidence.ZeroCashSettlement{ZeroCashClaims: c, ObservedAt: f.original.recordedAt, EvidenceSHA256: f.claims.Original.PublisherEvidenceSHA256}, nil
}
func (f feeGeoSourceReader) ReadNonCashConfirmation(context.Context, adcashevidence.Lookup) (adcashevidence.NonCashConfirmation, error) {
	var c adcashevidence.NonCashConfirmationClaims
	if !feeGeoDecode(f.original.accountRaw, &c) {
		return adcashevidence.NonCashConfirmation{}, adcashevidence.ErrUnavailable
	}
	return adcashevidence.NonCashConfirmation{NonCashConfirmationClaims: c, ObservedAt: f.original.recordedAt, EvidenceSHA256: f.claims.Original.AccountEvidenceSHA256}, nil
}
func (f feeGeoSourceReader) ReadSplitRemittance(context.Context, adcashevidence.Lookup) (adcashevidence.SplitRemittance, error) {
	var c adcashevidence.SplitRemittanceClaims
	if !feeGeoDecode(f.original.publisherRaw, &c) {
		return adcashevidence.SplitRemittance{}, adcashevidence.ErrUnavailable
	}
	return adcashevidence.SplitRemittance{SplitRemittanceClaims: c, ObservedAt: f.original.recordedAt, EvidenceSHA256: f.claims.Original.PublisherEvidenceSHA256}, nil
}
func (f feeGeoSourceReader) ReadSplitCreditConfirmation(context.Context, adcashevidence.Lookup) (adcashevidence.SplitCreditConfirmation, error) {
	var c adcashevidence.SplitCreditConfirmationClaims
	if !feeGeoDecode(f.original.accountRaw, &c) {
		return adcashevidence.SplitCreditConfirmation{}, adcashevidence.ErrUnavailable
	}
	return adcashevidence.SplitCreditConfirmation{SplitCreditConfirmationClaims: c, ObservedAt: f.original.recordedAt, EvidenceSHA256: f.claims.Original.AccountEvidenceSHA256}, nil
}

type feeGeoTaxReader struct {
	feeGeoSourceReader
	statement    func(context.Context, adcashevidence.Lookup) (adcashevidence.FeeTaxStatement, error)
	confirmation func(context.Context, adcashevidence.Lookup) (adcashevidence.FeeTaxConfirmation, error)
}

func (f feeGeoTaxReader) ReadFeeTaxStatement(c context.Context, l adcashevidence.Lookup) (adcashevidence.FeeTaxStatement, error) {
	return f.statement(c, l)
}
func (f feeGeoTaxReader) ReadFeeTaxConfirmation(c context.Context, l adcashevidence.Lookup) (adcashevidence.FeeTaxConfirmation, error) {
	return f.confirmation(c, l)
}
