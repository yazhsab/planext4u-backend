package adcashevidence

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/financial"
)

func splitGeographicFixture() GeographicAllocation {
	v := GeographicAllocation{GeographicClaims: validGeographic(wireRequest{Lookup: Lookup{testScope, "geo-split"}}).Receipt, ObservedAt: time.Now(), EvidenceSHA256: strings.Repeat("a", 64)}
	v.Original, v.Adjustments = CashSource{}, nil
	v.SplitCreditOriginal = &SplitCreditSource{Kind: "SPLIT_CREDIT_SETTLEMENT", PublisherAuthorityID: testRemittance.ID, PublisherRemittanceReference: "remittance-split-349",
		AccountAuthorityID: testBank.ID, AccountConfirmationReference: "confirmation-split-349", PublisherEvidenceSHA256: splitPublisherVector, AccountEvidenceSHA256: splitAccountVector,
		CashAmountMinor: 70000, GrossAmountMinor: 120000, CreditCount: 2, PublisherFinalizedAtUS: testFinalized.UnixMicro(), AccountFinalizedAtUS: testSettled.Add(time.Hour).UnixMicro()}
	v.SplitCreditRecoveries = &GeographicSplitCreditRecoveries{Incoming: []SplitCreditRecovery{
		{Settlement: *v.SplitCreditOriginal, OriginalRemittanceReference: "remittance-old-203", Reference: "correction-203", AmountMinor: 40000, FinalizedAtUS: testFinalized.Add(-time.Hour).UnixMicro()},
		{Settlement: *v.SplitCreditOriginal, OriginalRemittanceReference: "remittance-old-204", Reference: "correction-204", AmountMinor: 10000, FinalizedAtUS: testFinalized.Add(-time.Hour).UnixMicro()},
	}, Outgoing: []SplitCreditRecovery{}}
	v.NetAmountMinor = 120000
	v.Lines[0].AmountMinor, v.Lines[1].AmountMinor = 70000, 50000
	v.FinalizedAt = testSettled.Add(2 * time.Hour)
	return v
}

func TestGeographicSplitCreditsBindCompleteCreditInventoryAndPreserveLegacyEvidence(t *testing.T) {
	v := splitGeographicFixture()
	lookup := Lookup{testScope, v.Reference}
	if !v.ValidFor(lookup) {
		t.Fatal("complete split-credit geographic proof was rejected")
	}
	digest, err := GeographicFingerprint(v.GeographicClaims)
	if err != nil || digest != "5ce088a12d332172fc26c42844ae64e82d68e3b07cecb34304c193cc2221b5a5" {
		t.Fatal("split geographic evidence differs from the independent Python vector", digest, err)
	}
	var calls int
	c := geographyClient(t, func(w http.ResponseWriter, _ *http.Request, r wireRequest, proof string) {
		claims := v.CanonicalClaims()
		claims.Scope, claims.Reference = r.Scope, r.Reference
		calls++
		if calls == 2 {
			claims.SplitCreditRecoveries.Incoming[0], claims.SplitCreditRecoveries.Incoming[1] = claims.SplitCreditRecoveries.Incoming[1], claims.SplitCreditRecoveries.Incoming[0]
			claims.Lines[0], claims.Lines[1] = claims.Lines[1], claims.Lines[0]
			claims.FinalizedAt = claims.FinalizedAt.In(time.FixedZone("IST", 19800))
		}
		signedReply(w, testGeography.Key, proof, 200, marshal(wireResponse[GeographicClaims]{Status: geographyFinal, ObservedAt: time.Now(), Receipt: claims}))
	})
	first, err := c.ReadGeographicAllocation(t.Context(), lookup)
	if err != nil || first.SplitCreditOriginal == nil || first.EvidenceSHA256 != digest {
		t.Fatal("signed split evidence did not retain its complete credit-set identity", first, err)
	}
	second, err := c.ReadGeographicAllocation(t.Context(), lookup)
	if err != nil || second.EvidenceSHA256 != digest {
		t.Fatal("source ordering or India timezone changed geographic evidence", err)
	}
	copy := first.CanonicalClaims()
	copy.SplitCreditOriginal.AccountEvidenceSHA256 = strings.Repeat("f", 64)
	copy.SplitCreditRecoveries.Incoming[0].AmountMinor--
	if first.SplitCreditOriginal.AccountEvidenceSHA256 != splitAccountVector || first.SplitCreditRecoveries.Incoming[0].AmountMinor != 40000 {
		t.Fatal("canonical split witnesses expose retained pointers or slices")
	}
	changed, _ := GeographicFingerprint(copy)
	if changed == digest {
		t.Fatal("changed credit inventory identity reused geographic evidence")
	}
	legacy := validGeographic(wireRequest{Lookup: Lookup{testScope, "geo-legacy"}}).Receipt
	legacyDigest, _ := GeographicFingerprint(legacy)
	if legacyDigest != "e0ea0547800820c412f69b52bee0b90431b1dac9cd57dcdf6dab634e8954730c" {
		t.Fatal("legacy evidence changed after optional split witnesses were added", legacyDigest)
	}
	raw, _ := json.Marshal(canonicalGeographicClaims(legacy))
	if strings.Contains(string(raw), `"split_credit_`) {
		t.Fatal("legacy evidence acquired an empty split witness")
	}
}

func TestGeographicSplitCreditsConserveMixedLaterRecoveries(t *testing.T) {
	v := splitGeographicFixture()
	parent := *v.SplitCreditOriginal
	later := parent
	later.PublisherRemittanceReference, later.AccountConfirmationReference = "split-later", "split-confirmation-later"
	later.CashAmountMinor, later.GrossAmountMinor = 2000, 2100
	v.SplitCreditRecoveries.Outgoing = []SplitCreditRecovery{{Settlement: later, OriginalRemittanceReference: parent.PublisherRemittanceReference, Reference: "split-later-correction", AmountMinor: 100, FinalizedAtUS: testFinalized.UnixMicro()}}
	v.Netting = &GeographicNetting{Incoming: []NettingRecovery{}, Outgoing: []NettingRecovery{{Deposit: CashSource{testRemittance.ID, "cash-later", testBank.ID, "credit-later", 1000}, RemittanceEvidenceSHA256: strings.Repeat("c", 64), BankEvidenceSHA256: strings.Repeat("d", 64),
		OriginalRemittanceReference: parent.PublisherRemittanceReference, Reference: "cash-later-correction", AmountMinor: 200, FinalizedAtUS: testFinalized.UnixMicro(), DepositFinalizedAtUS: testFinalized.UnixMicro(), DepositSettledAtUS: testSettled.UnixMicro()}}}
	v.ZeroCashRecoveries = &GeographicZeroCashRecoveries{Incoming: []ZeroCashRecovery{}, Outgoing: []ZeroCashRecovery{{Settlement: ZeroCashSource{Kind: "ZERO_CASH_SETTLEMENT", PublisherAuthorityID: testRemittance.ID, PublisherSettlementReference: "zero-later", AccountAuthorityID: testBank.ID,
		AccountConfirmationReference: "zero-later-confirmation", PublisherEvidenceSHA256: strings.Repeat("e", 64), AccountEvidenceSHA256: strings.Repeat("f", 64), GrossAmountMinor: 300, PublisherFinalizedAtUS: testFinalized.UnixMicro(), AccountFinalizedAtUS: testSettled.UnixMicro()},
		OriginalRemittanceReference: parent.PublisherRemittanceReference, Reference: "zero-later-correction", AmountMinor: 300, FinalizedAtUS: testFinalized.UnixMicro()}}}
	v.NetAmountMinor, v.Lines[0].AmountMinor, v.Lines[1].AmountMinor = 119400, 69400, 50000
	if !v.ValidFor(Lookup{testScope, v.Reference}) {
		t.Fatal("cash, zero-transfer and split later recoveries did not conserve the original split earnings")
	}
	v.SplitCreditRecoveries.Outgoing[0].Reference = v.ZeroCashRecoveries.Outgoing[0].Reference
	if v.ValidFor(Lookup{testScope, v.Reference}) {
		t.Fatal("one correction was reused across split and zero-transfer formats")
	}
	// A split payment without earlier corrections is still one earning with
	// multiple real credits, and has no fabricated empty recovery inventory.
	unadjusted := splitGeographicFixture()
	unadjusted.SplitCreditOriginal.GrossAmountMinor = unadjusted.SplitCreditOriginal.CashAmountMinor
	unadjusted.SplitCreditRecoveries = nil
	unadjusted.NetAmountMinor, unadjusted.Lines = 70000, []GeographicLine{{"600001", 70000}}
	if !unadjusted.ValidFor(Lookup{testScope, unadjusted.Reference}) {
		t.Fatal("unadjusted split payment was mistaken for missing recovery evidence")
	}
}

func TestGeographicSplitCreditRejectsIncompleteOrSubstitutedSources(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*GeographicAllocation)
	}{
		{"missing original", func(v *GeographicAllocation) { v.SplitCreditOriginal = nil }},
		{"fabricated aggregate bank movement", func(v *GeographicAllocation) {
			v.Original = CashSource{testRemittance.ID, "fake", testBank.ID, "fake-credit", 70000}
		}},
		{"multiple original kinds", func(v *GeographicAllocation) { v.ZeroCashOriginal = zeroGeographicFixture().ZeroCashOriginal }},
		{"missing recoveries", func(v *GeographicAllocation) { v.SplitCreditRecoveries = nil }},
		{"empty recoveries", func(v *GeographicAllocation) { v.SplitCreditRecoveries = &GeographicSplitCreditRecoveries{} }},
		{"unexplained gross", func(v *GeographicAllocation) { v.SplitCreditOriginal.GrossAmountMinor++ }},
		{"unknown kind", func(v *GeographicAllocation) { v.SplitCreditOriginal.Kind = "CASH_CREDIT" }},
		{"foreign country", func(v *GeographicAllocation) { v.Scope.CountryCode = "NG" }},
		{"foreign currency", func(v *GeographicAllocation) { v.Currency = "USD" }},
		{"one credit", func(v *GeographicAllocation) { v.SplitCreditOriginal.CreditCount = 1 }},
		{"too many credits", func(v *GeographicAllocation) { v.SplitCreditOriginal.CreditCount = 51 }},
		{"less cash than positive credits", func(v *GeographicAllocation) { v.SplitCreditOriginal.CashAmountMinor = 1 }},
		{"missing actual cash", func(v *GeographicAllocation) { v.SplitCreditOriginal.CashAmountMinor = 0 }},
		{"negative actual cash", func(v *GeographicAllocation) { v.SplitCreditOriginal.CashAmountMinor = -1 }},
		{"gross below actual cash", func(v *GeographicAllocation) { v.SplitCreditOriginal.GrossAmountMinor = 69999 }},
		{"unsafe gross", func(v *GeographicAllocation) { v.SplitCreditOriginal.GrossAmountMinor = financial.MaxSafeMinor + 1 }},
		{"missing publisher hash", func(v *GeographicAllocation) { v.SplitCreditOriginal.PublisherEvidenceSHA256 = "" }},
		{"missing account hash", func(v *GeographicAllocation) { v.SplitCreditOriginal.AccountEvidenceSHA256 = "" }},
		{"same authorities", func(v *GeographicAllocation) {
			v.SplitCreditOriginal.AccountAuthorityID = v.SplitCreditOriginal.PublisherAuthorityID
		}},
		{"unknown original publisher", func(v *GeographicAllocation) { v.SplitCreditOriginal.PublisherRemittanceReference = "" }},
		{"unknown confirmation", func(v *GeographicAllocation) { v.SplitCreditOriginal.AccountConfirmationReference = "" }},
		{"undated publisher", func(v *GeographicAllocation) { v.SplitCreditOriginal.PublisherFinalizedAtUS = 0 }},
		{"confirmation before publisher", func(v *GeographicAllocation) {
			v.SplitCreditOriginal.AccountFinalizedAtUS = v.SplitCreditOriginal.PublisherFinalizedAtUS - 1
		}},
		{"future confirmation", func(v *GeographicAllocation) {
			v.SplitCreditOriginal.AccountFinalizedAtUS = v.FinalizedAt.Add(time.Hour).UnixMicro()
		}},
		{"different incoming confirmation", func(v *GeographicAllocation) {
			v.SplitCreditRecoveries.Incoming[0].Settlement.AccountConfirmationReference = "other"
		}},
		{"different incoming publisher proof", func(v *GeographicAllocation) {
			v.SplitCreditRecoveries.Incoming[0].Settlement.PublisherEvidenceSHA256 = strings.Repeat("f", 64)
		}},
		{"different incoming account proof", func(v *GeographicAllocation) {
			v.SplitCreditRecoveries.Incoming[0].Settlement.AccountEvidenceSHA256 = strings.Repeat("f", 64)
		}},
		{"foreign recovery issuer", func(v *GeographicAllocation) {
			v.SplitCreditRecoveries.Incoming[0].Settlement.PublisherAuthorityID = "other"
		}},
		{"foreign recovery account", func(v *GeographicAllocation) {
			v.SplitCreditRecoveries.Incoming[0].Settlement.AccountAuthorityID = "other"
		}},
		{"self correction", func(v *GeographicAllocation) {
			v.SplitCreditRecoveries.Incoming[0].OriginalRemittanceReference = v.SplitCreditOriginal.PublisherRemittanceReference
		}},
		{"correction reuses original", func(v *GeographicAllocation) {
			v.SplitCreditRecoveries.Incoming[0].Reference = v.SplitCreditOriginal.PublisherRemittanceReference
		}},
		{"duplicate correction", func(v *GeographicAllocation) {
			v.SplitCreditRecoveries.Incoming[1].Reference = v.SplitCreditRecoveries.Incoming[0].Reference
		}},
		{"zero recovery", func(v *GeographicAllocation) { v.SplitCreditRecoveries.Incoming[0].AmountMinor = 0 }},
		{"negative recovery", func(v *GeographicAllocation) { v.SplitCreditRecoveries.Incoming[0].AmountMinor = -1 }},
		{"unsafe recovery", func(v *GeographicAllocation) {
			v.SplitCreditRecoveries.Incoming[0].AmountMinor = financial.MaxSafeMinor + 1
		}},
		{"missing correction date", func(v *GeographicAllocation) { v.SplitCreditRecoveries.Incoming[0].FinalizedAtUS = 0 }},
		{"later correction", func(v *GeographicAllocation) {
			v.SplitCreditRecoveries.Incoming[0].FinalizedAtUS = v.SplitCreditOriginal.PublisherFinalizedAtUS + 1
		}},
		{"positive credit recoveries used as split incoming", func(v *GeographicAllocation) {
			v.Netting = nettingGeographicFixture().Netting
			v.Netting.Incoming = v.Netting.Outgoing
			v.Netting.Outgoing = nil
		}},
		{"zero cash recoveries used as split incoming", func(v *GeographicAllocation) { v.ZeroCashRecoveries = zeroGeographicFixture().ZeroCashRecoveries }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := splitGeographicFixture()
			tc.edit(&v)
			if v.ValidFor(Lookup{v.Scope, v.Reference}) {
				t.Fatal("unverifiable split geographic witness accepted")
			}
		})
	}
}

func TestGeographicMixedRecoveryBoundCountsEverySettlementKind(t *testing.T) {
	v := splitGeographicFixture()
	v.SplitCreditOriginal = nil
	v.SplitCreditRecoveries = &GeographicSplitCreditRecoveries{Incoming: []SplitCreditRecovery{}, Outgoing: []SplitCreditRecovery{}}
	v.Original = CashSource{testRemittance.ID, "original", testBank.ID, "original-bank", 10000}
	v.NetAmountMinor = 0
	v.Lines = []GeographicLine{{"600001", 0}}
	for i := range 9998 {
		source := SplitCreditSource{Kind: "SPLIT_CREDIT_SETTLEMENT", PublisherAuthorityID: testRemittance.ID, PublisherRemittanceReference: fmt.Sprintf("later-split-%d", i), AccountAuthorityID: testBank.ID,
			AccountConfirmationReference: fmt.Sprintf("later-confirmation-%d", i), PublisherEvidenceSHA256: strings.Repeat("b", 64), AccountEvidenceSHA256: strings.Repeat("c", 64), CashAmountMinor: 2, GrossAmountMinor: 3, CreditCount: 2, PublisherFinalizedAtUS: testFinalized.UnixMicro(), AccountFinalizedAtUS: testSettled.UnixMicro()}
		v.SplitCreditRecoveries.Outgoing = append(v.SplitCreditRecoveries.Outgoing, SplitCreditRecovery{Settlement: source, OriginalRemittanceReference: "original", Reference: fmt.Sprintf("split-correction-%d", i), AmountMinor: 1, FinalizedAtUS: testFinalized.UnixMicro()})
	}
	v.Netting = &GeographicNetting{Incoming: []NettingRecovery{}, Outgoing: []NettingRecovery{{Deposit: CashSource{testRemittance.ID, "cash-later", testBank.ID, "cash-credit", 1}, RemittanceEvidenceSHA256: strings.Repeat("d", 64), BankEvidenceSHA256: strings.Repeat("e", 64), OriginalRemittanceReference: "original", Reference: "cash-correction", AmountMinor: 1, FinalizedAtUS: testFinalized.UnixMicro(), DepositFinalizedAtUS: testFinalized.UnixMicro(), DepositSettledAtUS: testSettled.UnixMicro()}}}
	v.ZeroCashRecoveries = &GeographicZeroCashRecoveries{Incoming: []ZeroCashRecovery{}, Outgoing: []ZeroCashRecovery{{Settlement: *zeroGeographicFixture().ZeroCashOriginal, OriginalRemittanceReference: "original", Reference: "zero-correction", AmountMinor: 1, FinalizedAtUS: testFinalized.UnixMicro()}}}
	if !v.ValidFor(Lookup{testScope, v.Reference}) {
		t.Fatal("complete bounded mixed recovery history was rejected")
	}
	v.SplitCreditRecoveries.Outgoing = append(v.SplitCreditRecoveries.Outgoing, v.SplitCreditRecoveries.Outgoing[0])
	if v.ValidFor(Lookup{testScope, v.Reference}) {
		t.Fatal("mixed recovery history exceeded the overall bound")
	}
}
