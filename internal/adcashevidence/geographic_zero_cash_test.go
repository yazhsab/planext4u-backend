package adcashevidence

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func zeroGeographicFixture() GeographicAllocation {
	v := GeographicAllocation{GeographicClaims: validGeographic(wireRequest{Lookup: Lookup{testScope, "geo-zero"}}).Receipt, ObservedAt: time.Now(), EvidenceSHA256: strings.Repeat("a", 64)}
	v.Original = CashSource{}
	v.Adjustments = nil
	v.ZeroCashOriginal = &ZeroCashSource{Kind: "ZERO_CASH_SETTLEMENT", PublisherAuthorityID: testRemittance.ID, PublisherSettlementReference: "zero-205", AccountAuthorityID: testBank.ID, AccountConfirmationReference: "zero-confirmation-205",
		PublisherEvidenceSHA256: strings.Repeat("b", 64), AccountEvidenceSHA256: strings.Repeat("c", 64), GrossAmountMinor: 500, PublisherFinalizedAtUS: testFinalized.UnixMicro(), AccountFinalizedAtUS: testSettled.UnixMicro()}
	v.ZeroCashRecoveries = &GeographicZeroCashRecoveries{Incoming: []ZeroCashRecovery{{Settlement: *v.ZeroCashOriginal, OriginalRemittanceReference: "earlier-bank-receipt", Reference: "zero-earlier-correction", AmountMinor: 500, FinalizedAtUS: testFinalized.Add(-time.Hour).UnixMicro()}}, Outgoing: []ZeroCashRecovery{}}
	v.NetAmountMinor = 500
	v.Lines[0].AmountMinor, v.Lines[1].AmountMinor = 300, 200
	return v
}

func TestGeographicZeroCashSourcePreservesCompleteRecoveryAndSignedIdentity(t *testing.T) {
	v := zeroGeographicFixture()
	lookup := Lookup{testScope, v.Reference}
	if !v.ValidFor(lookup) {
		t.Fatal("complete non-cash geographic proof was refused")
	}
	c := geographyClient(t, func(w http.ResponseWriter, _ *http.Request, r wireRequest, p string) {
		claims := v.GeographicClaims
		claims.Scope, claims.Reference = r.Scope, r.Reference
		signedReply(w, testGeography.Key, p, 200, marshal(wireResponse[GeographicClaims]{Status: geographyFinal, ObservedAt: time.Now(), Receipt: claims}))
	})
	if got, err := c.ReadGeographicAllocation(t.Context(), lookup); err != nil || got.ZeroCashOriginal == nil || got.NetAmountMinor != 500 {
		t.Fatal("signed non-cash geography was lost", got, err)
	}
	copy := v.CanonicalClaims()
	copy.ZeroCashOriginal.GrossAmountMinor++
	copy.ZeroCashRecoveries.Incoming[0].AmountMinor++
	if v.ZeroCashOriginal.GrossAmountMinor != 500 || v.ZeroCashRecoveries.Incoming[0].AmountMinor != 500 {
		t.Fatal("canonical zero-cash witness aliases retained evidence")
	}
	before, _ := GeographicFingerprint(v.GeographicClaims)
	after, _ := GeographicFingerprint(copy)
	if before == after {
		t.Fatal("changed no-transfer settlement did not change geographic evidence")
	}
	// Both later positive-bank and zero-transfer settlements can recover earnings
	// from this non-cash source. They retain their different evidence types.
	later := *v.ZeroCashOriginal
	later.PublisherSettlementReference, later.AccountConfirmationReference = "zero-206", "zero-confirmation-206"
	later.GrossAmountMinor, later.PublisherFinalizedAtUS, later.AccountFinalizedAtUS = 100, testSettled.Add(15*time.Minute).UnixMicro(), testSettled.Add(30*time.Minute).UnixMicro()
	v.ZeroCashRecoveries.Outgoing = []ZeroCashRecovery{{Settlement: later, OriginalRemittanceReference: v.ZeroCashOriginal.PublisherSettlementReference, Reference: "zero-later-correction", AmountMinor: 100, FinalizedAtUS: testSettled.UnixMicro()}}
	v.Netting = &GeographicNetting{Incoming: []NettingRecovery{}, Outgoing: []NettingRecovery{{Deposit: CashSource{testRemittance.ID, "positive-later", testBank.ID, "positive-bank-later", 300}, RemittanceEvidenceSHA256: strings.Repeat("d", 64), BankEvidenceSHA256: strings.Repeat("e", 64), OriginalRemittanceReference: v.ZeroCashOriginal.PublisherSettlementReference, Reference: "cash-later-correction", AmountMinor: 200, FinalizedAtUS: testSettled.UnixMicro(), DepositFinalizedAtUS: testSettled.Add(30 * time.Minute).UnixMicro(), DepositSettledAtUS: testSettled.Add(45 * time.Minute).UnixMicro()}}}
	v.NetAmountMinor, v.Lines[0].AmountMinor, v.Lines[1].AmountMinor = 200, 100, 100
	if !v.ValidFor(lookup) {
		t.Fatal("mixed later recoveries from non-cash earnings were not conserved")
	}
}

func TestGeographicZeroCashRejectsIncompleteOrFabricatedBankEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*GeographicAllocation)
	}{
		{"missing source", func(v *GeographicAllocation) { v.ZeroCashOriginal = nil }},
		{"fake bank origin", func(v *GeographicAllocation) {
			v.Original = CashSource{testRemittance.ID, "fake", testBank.ID, "fake-bank", 500}
		}},
		{"missing recovery history", func(v *GeographicAllocation) { v.ZeroCashRecoveries = nil }},
		{"empty recovery history", func(v *GeographicAllocation) { v.ZeroCashRecoveries.Incoming = nil }},
		{"unexplained gross", func(v *GeographicAllocation) { v.ZeroCashOriginal.GrossAmountMinor++ }},
		{"other confirmation", func(v *GeographicAllocation) {
			v.ZeroCashRecoveries.Incoming[0].Settlement.AccountConfirmationReference = "unrelated"
		}},
		{"other publisher proof", func(v *GeographicAllocation) {
			v.ZeroCashRecoveries.Incoming[0].Settlement.PublisherEvidenceSHA256 = strings.Repeat("f", 64)
		}},
		{"missing account proof", func(v *GeographicAllocation) { v.ZeroCashOriginal.AccountEvidenceSHA256 = "" }},
		{"unknown source kind", func(v *GeographicAllocation) { v.ZeroCashOriginal.Kind = "BANK_CREDIT" }},
		{"confirmation before settlement", func(v *GeographicAllocation) {
			v.ZeroCashOriginal.AccountFinalizedAtUS = v.ZeroCashOriginal.PublisherFinalizedAtUS - 1
		}},
		{"future confirmation", func(v *GeographicAllocation) {
			v.ZeroCashOriginal.AccountFinalizedAtUS = v.FinalizedAt.Add(time.Hour).UnixMicro()
		}},
		{"zero recovery", func(v *GeographicAllocation) { v.ZeroCashRecoveries.Incoming[0].AmountMinor = 0 }},
		{"self correction", func(v *GeographicAllocation) {
			v.ZeroCashRecoveries.Incoming[0].OriginalRemittanceReference = v.ZeroCashOriginal.PublisherSettlementReference
		}},
		{"duplicate correction", func(v *GeographicAllocation) {
			v.ZeroCashRecoveries.Incoming = append(v.ZeroCashRecoveries.Incoming, v.ZeroCashRecoveries.Incoming[0])
		}},
		{"bank debit against no-transfer record", func(v *GeographicAllocation) {
			v.Adjustments = []CashSource{{testRemittance.ID, "debit", testBank.ID, "debit-bank", 1}}
		}},
		{"foreign currency", func(v *GeographicAllocation) { v.Currency = "USD" }},
		{"foreign country", func(v *GeographicAllocation) { v.Scope.CountryCode = "NG" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := zeroGeographicFixture()
			tc.change(&v)
			if v.ValidFor(Lookup{v.Scope, v.Reference}) {
				t.Fatal("invalid non-cash geographic authority accepted")
			}
		})
	}
}
