package adcashevidence

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestSplitDebitCanonicalClaimsPreserveIndependentAndLegacyEvidence(t *testing.T) {
	raw, err := os.ReadFile("testdata/split_debit_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Publisher    PublisherAdjustmentClaims `json:"publisher_claims"`
		PublisherSHA string                    `json:"publisher_sha256"`
		Bank         BankDebitClaims           `json:"bank_claims"`
		BankSHA      string                    `json:"bank_sha256"`
	}
	if err = json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if got, err := PublisherAdjustmentFingerprint(v.Publisher); err != nil || got != v.PublisherSHA {
		t.Fatal("publisher differs from independent Python", got, err)
	}
	if got, err := BankDebitFingerprint(v.Bank); err != nil || got != v.BankSHA {
		t.Fatal("bank differs from independent Python", got, err)
	}
	p := PublisherAdjustment{Remittance: Remittance{Scope: v.Publisher.Scope, AuthorityID: v.Publisher.AuthorityID, Reference: v.Publisher.Reference, Currency: v.Publisher.Currency, AmountMinor: v.Publisher.AmountMinor, FinalizedAt: v.Publisher.FinalizedAt.In(time.FixedZone("IST", 19800))}, OriginalRemittanceReference: v.Publisher.OriginalRemittanceReference}
	b := BankDebit{BankMovement: BankMovement{Scope: v.Bank.Scope, AuthorityID: v.Bank.AuthorityID, Reference: v.Bank.Reference, Currency: v.Bank.Currency, AmountMinor: v.Bank.AmountMinor, RemittanceAuthorityID: v.Bank.RemittanceAuthorityID, RemittanceReference: v.Bank.RemittanceReference, SettledAt: v.Bank.SettledAt.In(time.FixedZone("IST", 19800))}, OriginalBankMovementReference: v.Bank.OriginalBankMovementReference}
	if got, err := PublisherAdjustmentFingerprint(p.CanonicalClaims()); err != nil || got != v.PublisherSHA {
		t.Fatal("IST changed publisher canonical bytes", got, err)
	}
	if got, err := BankDebitFingerprint(b.CanonicalClaims()); err != nil || got != v.BankSHA {
		t.Fatal("IST changed bank canonical bytes", got, err)
	}
}

func splitDebitGeographicFixture() GeographicAllocation {
	v := splitGeographicFixture()
	v.SplitCreditDebits = []SplitCreditDebit{{Debit: CashSource{RemittanceAuthorityID: v.SplitCreditOriginal.PublisherAuthorityID, RemittanceReference: "physical-split-adjustment", BankAuthorityID: v.SplitCreditOriginal.AccountAuthorityID, BankMovementReference: "physical-split-debit", AmountMinor: 5000},
		OriginalTransferReference: "original-transfer-a", OriginalBankMovementReference: "original-bank-credit-a", PublisherEvidenceSHA256: strings.Repeat("c", 64), BankEvidenceSHA256: strings.Repeat("d", 64), PublisherFinalizedAtUS: v.SplitCreditOriginal.PublisherFinalizedAtUS + 1, BankSettledAtUS: v.SplitCreditOriginal.AccountFinalizedAtUS + 1}}
	v.NetAmountMinor = 115000
	v.Lines[0].AmountMinor = 65000
	return v
}

func TestGeographicSplitDebitBindsPhysicalCreditAndExactSignedEvidence(t *testing.T) {
	v := splitDebitGeographicFixture()
	lookup := Lookup{Scope: v.Scope, Reference: v.Reference}
	if !v.ValidFor(lookup) {
		t.Fatal("valid physical split debit rejected")
	}
	before, err := GeographicFingerprint(v.GeographicClaims)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*GeographicAllocation)
	}{
		{"ordinary adjustment on split", func(v *GeographicAllocation) {
			v.Adjustments = []CashSource{v.SplitCreditDebits[0].Debit}
			v.SplitCreditDebits = nil
		}},
		{"missing original", func(v *GeographicAllocation) { v.SplitCreditOriginal = nil }},
		{"unbound publisher", func(v *GeographicAllocation) { v.SplitCreditDebits[0].Debit.RemittanceAuthorityID = "other-publisher" }},
		{"unbound bank", func(v *GeographicAllocation) { v.SplitCreditDebits[0].Debit.BankAuthorityID = "other-bank" }},
		{"bundle as actual credit", func(v *GeographicAllocation) {
			v.SplitCreditDebits[0].OriginalBankMovementReference = v.SplitCreditOriginal.AccountConfirmationReference
		}},
		{"debit as original credit", func(v *GeographicAllocation) {
			v.SplitCreditDebits[0].OriginalBankMovementReference = v.SplitCreditDebits[0].Debit.BankMovementReference
		}},
		{"missing credit", func(v *GeographicAllocation) { v.SplitCreditDebits[0].OriginalBankMovementReference = "" }},
		{"missing transfer", func(v *GeographicAllocation) { v.SplitCreditDebits[0].OriginalTransferReference = "" }},
		{"publisher as transfer", func(v *GeographicAllocation) {
			v.SplitCreditDebits[0].OriginalTransferReference = v.SplitCreditOriginal.PublisherRemittanceReference
		}},
		{"missing publisher hash", func(v *GeographicAllocation) { v.SplitCreditDebits[0].PublisherEvidenceSHA256 = "" }},
		{"missing bank hash", func(v *GeographicAllocation) { v.SplitCreditDebits[0].BankEvidenceSHA256 = "" }},
		{"publisher precedes original", func(v *GeographicAllocation) {
			v.SplitCreditDebits[0].PublisherFinalizedAtUS = v.SplitCreditOriginal.PublisherFinalizedAtUS - 1
		}},
		{"future debit", func(v *GeographicAllocation) { v.SplitCreditDebits[0].BankSettledAtUS = v.FinalizedAt.UnixMicro() + 1 }},
		{"duplicate debit", func(v *GeographicAllocation) {
			v.SplitCreditDebits = append(v.SplitCreditDebits, v.SplitCreditDebits[0])
		}},
		{"wrong remaining money", func(v *GeographicAllocation) { v.NetAmountMinor++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copy := GeographicAllocation{GeographicClaims: v.CanonicalClaims(), ObservedAt: v.ObservedAt, EvidenceSHA256: v.EvidenceSHA256}
			tc.change(&copy)
			if copy.ValidFor(lookup) {
				t.Fatal("incomplete or substituted physical-debit proof accepted")
			}
		})
	}
	for _, change := range []func(*SplitCreditDebit){func(d *SplitCreditDebit) { d.BankEvidenceSHA256 = strings.Repeat("e", 64) }, func(d *SplitCreditDebit) { d.PublisherEvidenceSHA256 = strings.Repeat("f", 64) }, func(d *SplitCreditDebit) { d.OriginalTransferReference = "different-original-transfer" }, func(d *SplitCreditDebit) { d.OriginalBankMovementReference = "different-original-credit" }} {
		copy := v.CanonicalClaims()
		change(&copy.SplitCreditDebits[0])
		got, err := GeographicFingerprint(copy)
		if err != nil || got == before {
			t.Fatal("same-money substitution did not change the geographic fingerprint", got, err)
		}
	}
	copy := v.CanonicalClaims()
	copy.SplitCreditDebits[0].BankEvidenceSHA256 = "changed"
	if v.SplitCreditDebits[0].BankEvidenceSHA256 == "changed" {
		t.Fatal("canonical claims aliased caller evidence")
	}
	legacy := splitGeographicFixture()
	raw, err := json.Marshal(legacy.CanonicalClaims())
	if err != nil || strings.Contains(string(raw), "split_credit_debits") {
		t.Fatal("unused optional debit changed legacy bytes", err)
	}
}
