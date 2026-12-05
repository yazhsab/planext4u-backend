package adreconciliation

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
)

func feeOriginalFixture(t *testing.T, kind string) (feeTaxOriginal, adcashevidence.FeeTaxStatementClaims) {
	t.Helper()
	scope := adcashevidence.Scope{TenantID: "11111111-1111-4111-8111-111111111111", CountryCode: "IN", Provider: "ADMOB", PublisherID: "publisher-original", SettlementAccountID: "account-original"}
	pubTime := time.Date(2026, 11, 1, 6, 0, 0, 789, time.UTC)
	accountTime := time.Date(2026, 11, 1, 7, 0, 0, 321, time.UTC)
	s := adcashevidence.FeeTaxSource{Kind: kind, PublisherAuthorityID: "publisher-source", PublisherReference: "publisher-" + strings.ToLower(kind),
		AccountAuthorityID: "bank-source", AccountReference: "account-" + strings.ToLower(kind), CashAmountMinor: 100000, AccountingAmountMinor: 100000, CreditCount: 1,
		PublisherFinalizedAt: pubTime, AccountFinalizedAt: accountTime}
	o := feeTaxOriginal{scope: scope, currency: "INR", recordedAt: accountTime.Add(time.Hour)}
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

func TestFeeTaxExactOriginalEvidence(t *testing.T) {
	for _, kind := range []string{"CASH_RECEIPT", "NETTED_DEPOSIT", "ZERO_CASH_SETTLEMENT", "SPLIT_CREDIT_SETTLEMENT"} {
		t.Run(kind, func(t *testing.T) {
			o, statement := feeOriginalFixture(t, kind)
			if !o.matches(statement) {
				t.Fatal("complete original was rejected")
			}
			t.Run("equivalent IST source timestamps", func(t *testing.T) {
				ist := time.FixedZone("IST", 19800)
				statement.Original.PublisherFinalizedAt = statement.Original.PublisherFinalizedAt.In(ist)
				statement.Original.AccountFinalizedAt = statement.Original.AccountFinalizedAt.In(ist)
				if !o.matches(statement) {
					t.Fatal("same source instants in IST rejected")
				}
			})
			for _, tc := range []struct {
				name string
				edit func(*feeTaxOriginal, *adcashevidence.FeeTaxStatementClaims)
			}{
				{"tenant", func(_ *feeTaxOriginal, s *adcashevidence.FeeTaxStatementClaims) {
					s.Scope.TenantID = "22222222-2222-4222-8222-222222222222"
				}},
				{"country", func(_ *feeTaxOriginal, s *adcashevidence.FeeTaxStatementClaims) { s.Scope.CountryCode = "NG" }},
				{"provider", func(_ *feeTaxOriginal, s *adcashevidence.FeeTaxStatementClaims) { s.Scope.Provider = "OTHER" }},
				{"publisher scope", func(_ *feeTaxOriginal, s *adcashevidence.FeeTaxStatementClaims) {
					s.Scope.PublisherID = "publisher-other"
				}},
				{"account scope", func(_ *feeTaxOriginal, s *adcashevidence.FeeTaxStatementClaims) {
					s.Scope.SettlementAccountID = "account-other"
				}},
				{"foreign currency", func(_ *feeTaxOriginal, s *adcashevidence.FeeTaxStatementClaims) { s.Currency = "NGN" }},
				{"stored currency", func(o *feeTaxOriginal, _ *adcashevidence.FeeTaxStatementClaims) { o.currency = "USD" }},
				{"publisher authority", func(_ *feeTaxOriginal, s *adcashevidence.FeeTaxStatementClaims) {
					s.Original.PublisherAuthorityID = "publisher-other"
					s.AuthorityID = "publisher-other"
				}},
				{"account authority", func(_ *feeTaxOriginal, s *adcashevidence.FeeTaxStatementClaims) {
					s.Original.AccountAuthorityID = "bank-other"
				}},
				{"publisher reference", func(_ *feeTaxOriginal, s *adcashevidence.FeeTaxStatementClaims) {
					s.Original.PublisherReference = "publisher-other"
				}},
				{"account reference", func(_ *feeTaxOriginal, s *adcashevidence.FeeTaxStatementClaims) {
					s.Original.AccountReference = "account-other"
				}},
				{"publisher hash", func(_ *feeTaxOriginal, s *adcashevidence.FeeTaxStatementClaims) {
					s.Original.PublisherEvidenceSHA256 = strings.Repeat("a", 64)
				}},
				{"account hash", func(_ *feeTaxOriginal, s *adcashevidence.FeeTaxStatementClaims) {
					s.Original.AccountEvidenceSHA256 = strings.Repeat("b", 64)
				}},
				{"cash amount", func(_ *feeTaxOriginal, s *adcashevidence.FeeTaxStatementClaims) { s.Original.CashAmountMinor++ }},
				{"accounting amount", func(_ *feeTaxOriginal, s *adcashevidence.FeeTaxStatementClaims) {
					s.Original.AccountingAmountMinor++
					s.GrossAmountMinor++
				}},
				{"credit count", func(_ *feeTaxOriginal, s *adcashevidence.FeeTaxStatementClaims) { s.Original.CreditCount++ }},
				{"kind", func(_ *feeTaxOriginal, s *adcashevidence.FeeTaxStatementClaims) { s.Original.Kind = "UNSUPPORTED" }},
				{"publisher nanosecond", func(_ *feeTaxOriginal, s *adcashevidence.FeeTaxStatementClaims) {
					s.Original.PublisherFinalizedAt = s.Original.PublisherFinalizedAt.Add(-time.Nanosecond)
				}},
				{"account nanosecond", func(_ *feeTaxOriginal, s *adcashevidence.FeeTaxStatementClaims) {
					s.Original.AccountFinalizedAt = s.Original.AccountFinalizedAt.Add(-time.Nanosecond)
				}},
				{"publisher truncated", func(_ *feeTaxOriginal, s *adcashevidence.FeeTaxStatementClaims) {
					s.Original.PublisherFinalizedAt = s.Original.PublisherFinalizedAt.Truncate(time.Microsecond)
				}},
				{"account truncated", func(_ *feeTaxOriginal, s *adcashevidence.FeeTaxStatementClaims) {
					s.Original.AccountFinalizedAt = s.Original.AccountFinalizedAt.Truncate(time.Microsecond)
				}},
				{"stored publisher metadata", func(o *feeTaxOriginal, _ *adcashevidence.FeeTaxStatementClaims) {
					o.source.PublisherFinalizedAt = o.source.PublisherFinalizedAt.Add(time.Microsecond)
				}},
				{"stored account metadata", func(o *feeTaxOriginal, _ *adcashevidence.FeeTaxStatementClaims) {
					o.source.AccountFinalizedAt = o.source.AccountFinalizedAt.Add(time.Microsecond)
				}},
				{"recorded before source", func(o *feeTaxOriginal, _ *adcashevidence.FeeTaxStatementClaims) {
					o.recordedAt = o.source.AccountFinalizedAt
				}},
				{"missing recorded time", func(o *feeTaxOriginal, _ *adcashevidence.FeeTaxStatementClaims) { o.recordedAt = time.Time{} }},
				{"extra original claim", func(o *feeTaxOriginal, _ *adcashevidence.FeeTaxStatementClaims) {
					if len(o.publisherRaw) == 0 {
						o.publisherRaw = []byte(`{"extra":true}`)
					} else {
						o.publisherRaw = append([]byte(`{"extra":true,`), o.publisherRaw[1:]...)
					}
				}},
				{"extra account claim", func(o *feeTaxOriginal, _ *adcashevidence.FeeTaxStatementClaims) {
					if len(o.accountRaw) == 0 {
						o.accountRaw = []byte(`{"extra":true}`)
					} else {
						o.accountRaw = append([]byte(`{"extra":true,`), o.accountRaw[1:]...)
					}
				}},
				{"corrupt original JSON", func(o *feeTaxOriginal, _ *adcashevidence.FeeTaxStatementClaims) { o.publisherRaw = []byte(`{"broken"`) }},
				{"corrupt account JSON", func(o *feeTaxOriginal, _ *adcashevidence.FeeTaxStatementClaims) { o.accountRaw = []byte(`{"broken"`) }},
				{"substituted netting marker", func(o *feeTaxOriginal, _ *adcashevidence.FeeTaxStatementClaims) {
					h := strings.Repeat("c", 64)
					o.nettingSHA256 = &h
				}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					o, s := feeOriginalFixture(t, kind)
					tc.edit(&o, &s)
					if o.matches(s) {
						t.Fatal("substituted original accepted")
					}
				})
			}
			if kind != "CASH_RECEIPT" {
				for _, raw := range []string{"null", "{}", "[]", "", string(o.publisherRaw) + " {}"} {
					t.Run("incomplete original/"+raw[:min(len(raw), 8)], func(t *testing.T) {
						o, s := feeOriginalFixture(t, kind)
						o.publisherRaw = []byte(raw)
						if o.matches(s) {
							t.Fatal("incomplete original accepted")
						}
					})
				}
			}
		})
	}
}
