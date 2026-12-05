package adcashevidence

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func nettingGeographicFixture() GeographicAllocation {
	reply := validGeographic(wireRequest{Lookup: Lookup{testScope, "geo-netting"}})
	v := GeographicAllocation{GeographicClaims: reply.Receipt, ObservedAt: time.Now(), EvidenceSHA256: strings.Repeat("a", 64)}
	v.Netting = &GeographicNetting{Incoming: []NettingRecovery{}, Outgoing: []NettingRecovery{{
		Deposit:                  CashSource{testRemittance.ID, "later-remittance", testBank.ID, "later-bank-credit", 700},
		RemittanceEvidenceSHA256: strings.Repeat("b", 64), BankEvidenceSHA256: strings.Repeat("c", 64),
		OriginalRemittanceReference: v.Original.RemittanceReference, Reference: "recovery-1", AmountMinor: 200,
		FinalizedAtUS: testSettled.UnixMicro(), DepositFinalizedAtUS: testSettled.Add(15 * time.Minute).UnixMicro(),
		DepositSettledAtUS: testSettled.Add(30 * time.Minute).UnixMicro(),
	}}}
	v.NetAmountMinor, v.Lines[1].AmountMinor = 700, 200
	return v
}

func TestGeographicNettingPreservesLegacyAndConservesReclassifiedCash(t *testing.T) {
	v := nettingGeographicFixture()
	lookup := Lookup{testScope, v.Reference}
	if !v.ValidFor(lookup) {
		t.Fatal("exact later-deposit recovery rejected")
	}
	// A netted receipt's gross accounting basis may exceed its actual bank cash.
	// A separately settled later debit can therefore exceed just that bank cash.
	v.Netting.Outgoing = nil
	v.Netting.Incoming = []NettingRecovery{{Deposit: v.Original,
		RemittanceEvidenceSHA256: strings.Repeat("b", 64), BankEvidenceSHA256: strings.Repeat("c", 64),
		OriginalRemittanceReference: "earlier-original", Reference: "recovery-2", AmountMinor: 500,
		FinalizedAtUS: testFinalized.Add(-time.Hour).UnixMicro(), DepositFinalizedAtUS: testFinalized.UnixMicro(), DepositSettledAtUS: testSettled.UnixMicro(),
	}}
	v.Adjustments[0].AmountMinor, v.NetAmountMinor = 1200, 300
	v.Lines[0].AmountMinor, v.Lines[1].AmountMinor = 100, 200
	if !v.ValidFor(lookup) {
		t.Fatal("gross accounting capacity was mistaken for bank cash")
	}
	before, _ := GeographicFingerprint(v.GeographicClaims)
	copy := v.CanonicalClaims()
	copy.Netting.Incoming[0].AmountMinor++
	if v.Netting.Incoming[0].AmountMinor != 500 {
		t.Fatal("canonical claims mutate retained netting evidence")
	}
	after, _ := GeographicFingerprint(copy)
	if before == after {
		t.Fatal("changed netting fact did not change retained geographic evidence")
	}
	legacy := validGeographic(wireRequest{Lookup: lookup}).Receipt
	raw, err := json.Marshal(canonicalGeographicClaims(legacy))
	if err != nil || strings.Contains(string(raw), "netting") {
		// The lookup reference includes the word netting; inspect the property.
		if err != nil || strings.Contains(string(raw), `"netting":`) {
			t.Fatal("legacy geographic claims gained a new field", err)
		}
	}
}

func TestGeographicNettingRejectsUnboundOrRepeatedRecoveries(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*GeographicAllocation)
	}{
		{"missing recovery", func(v *GeographicAllocation) { v.Netting = nil }},
		{"empty descriptor", func(v *GeographicAllocation) { v.Netting = &GeographicNetting{} }},
		{"other original", func(v *GeographicAllocation) { v.Netting.Outgoing[0].OriginalRemittanceReference = "other" }},
		{"self deposit", func(v *GeographicAllocation) { v.Netting.Outgoing[0].Deposit = v.Original }},
		{"bank identity", func(v *GeographicAllocation) { v.Netting.Outgoing[0].Deposit.BankAuthorityID = "other" }},
		{"publisher identity", func(v *GeographicAllocation) { v.Netting.Outgoing[0].Deposit.RemittanceAuthorityID = "other" }},
		{"missing signed publisher digest", func(v *GeographicAllocation) { v.Netting.Outgoing[0].RemittanceEvidenceSHA256 = "" }},
		{"missing signed bank digest", func(v *GeographicAllocation) { v.Netting.Outgoing[0].BankEvidenceSHA256 = "" }},
		{"unexplained amount", func(v *GeographicAllocation) { v.Netting.Outgoing[0].AmountMinor++ }},
		{"zero correction", func(v *GeographicAllocation) { v.Netting.Outgoing[0].AmountMinor = 0 }},
		{"overdraw", func(v *GeographicAllocation) { v.Netting.Outgoing[0].AmountMinor = 1001 }},
		{"future bank settlement", func(v *GeographicAllocation) {
			v.Netting.Outgoing[0].DepositSettledAtUS = v.FinalizedAt.Add(time.Hour).UnixMicro()
		}},
		{"correction after remittance", func(v *GeographicAllocation) {
			v.Netting.Outgoing[0].FinalizedAtUS = v.Netting.Outgoing[0].DepositFinalizedAtUS + 1
		}},
		{"zero finalization", func(v *GeographicAllocation) { v.Netting.Outgoing[0].FinalizedAtUS = 0 }},
		{"duplicate correction", func(v *GeographicAllocation) {
			v.Netting.Outgoing = append(v.Netting.Outgoing, v.Netting.Outgoing[0])
			v.NetAmountMinor = 500
			v.Lines[1].AmountMinor = 0
		}},
		{"settled debit reference reused", func(v *GeographicAllocation) { v.Netting.Outgoing[0].Reference = v.Adjustments[0].RemittanceReference }},
	} {
		t.Run(test.name, func(t *testing.T) {
			v := nettingGeographicFixture()
			test.change(&v)
			if v.ValidFor(Lookup{testScope, v.Reference}) {
				t.Fatal("unverifiable recovery accepted")
			}
		})
	}
}
