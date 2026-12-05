package adcashevidence

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func feeTaxGeographicVector(t *testing.T) (GeographicAllocation, string, string) {
	t.Helper()
	raw, err := os.ReadFile("testdata/geographic_fee_tax_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Geography  GeographicClaims `json:"geography"`
		Hash       string           `json:"geography_sha256"`
		LegacyHash string           `json:"legacy_without_fee_tax_sha256"`
	}
	if err = json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return GeographicAllocation{GeographicClaims: v.Geography, ObservedAt: time.Now(), EvidenceSHA256: v.Hash}, v.Hash, v.LegacyHash
}

func TestGeographicFeeTaxCanonicalAuthority(t *testing.T) {
	t.Run("later physical debit preserves original fee basis", func(t *testing.T) {
		v, _, _ := feeTaxGeographicVector(t)
		v.Adjustments = []CashSource{{RemittanceAuthorityID: v.Original.RemittanceAuthorityID, RemittanceReference: "later-correction", BankAuthorityID: v.Original.BankAuthorityID, BankMovementReference: "later-bank-debit", AmountMinor: 100000}}
		v.NetAmountMinor = 900000
		v.Lines[0].AmountMinor = 500000
		if !v.ValidFor(Lookup{Scope: v.Scope, Reference: v.Reference}) {
			t.Fatal("original disclosure was confused with corrected remaining cash")
		}
		v.FeeTax.AccountingAmountMinor = v.NetAmountMinor
		if v.ValidFor(Lookup{Scope: v.Scope, Reference: v.Reference}) {
			t.Fatal("remaining cash substituted for original accounting basis")
		}
	})
	t.Run("verified zero charges retain an explicit witness", func(t *testing.T) {
		v, _, _ := feeTaxGeographicVector(t)
		v.FeeTax.GrossAmountMinor = v.FeeTax.AccountingAmountMinor
		v.FeeTax.FeeExpenseMinor, v.FeeTax.TaxExpenseMinor, v.FeeTax.TaxReceivableMinor = 0, 0, 0
		if !v.ValidFor(Lookup{Scope: v.Scope, Reference: v.Reference}) {
			t.Fatal("explicit confirmed zero charges rejected")
		}
	})
	a, expected, legacy := feeTaxGeographicVector(t)
	lookup := Lookup{Scope: a.Scope, Reference: a.Reference}
	if h, err := GeographicFingerprint(a.GeographicClaims); err != nil || h != expected || !a.ValidFor(lookup) {
		t.Fatal("independent fee/tax geographic vector mismatch", h, err)
	}
	copy := a.CanonicalClaims()
	copy.FeeTax.Revision++
	if a.FeeTax.Revision != 1 {
		t.Fatal("canonical claims alias owner witness")
	}
	ist := time.FixedZone("IST", 19800)
	a.FeeTax.StatementFinalizedAt = a.FeeTax.StatementFinalizedAt.In(ist)
	a.FeeTax.ConfirmedAt = a.FeeTax.ConfirmedAt.In(ist)
	a.FinalizedAt = a.FinalizedAt.In(ist)
	if h, err := GeographicFingerprint(a.GeographicClaims); err != nil || h != expected || !a.ValidFor(lookup) {
		t.Fatal("IST changed geographic authority", h, err)
	}
	a.FeeTax = nil
	if h, err := GeographicFingerprint(a.GeographicClaims); err != nil || h != legacy || h == expected {
		t.Fatal("legacy geographic fingerprint changed", h, err)
	}
	for _, tc := range []struct {
		name string
		edit func(*GeographicFeeTax)
	}{
		{"revision", func(w *GeographicFeeTax) { w.Revision++ }}, {"statement", func(w *GeographicFeeTax) { w.StatementReference += "-revision" }},
		{"statement hash", func(w *GeographicFeeTax) { w.StatementEvidenceSHA256 = strings.Repeat("d", 64) }}, {"confirmation hash", func(w *GeographicFeeTax) { w.ConfirmationEvidenceSHA256 = strings.Repeat("d", 64) }},
		{"policy", func(w *GeographicFeeTax) { w.AccountingPolicyReference += "-revision" }}, {"classification", func(w *GeographicFeeTax) { w.TaxExpenseMinor--; w.TaxReceivableMinor++ }},
		{"statement nanosecond", func(w *GeographicFeeTax) { w.StatementFinalizedAt = w.StatementFinalizedAt.Add(time.Nanosecond) }}, {"confirmation nanosecond", func(w *GeographicFeeTax) { w.ConfirmedAt = w.ConfirmedAt.Add(time.Nanosecond) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, _, _ := feeTaxGeographicVector(t)
			tc.edit(v.FeeTax)
			h, err := GeographicFingerprint(v.GeographicClaims)
			if err != nil || h == expected {
				t.Fatal("changed fee authority reused geographic fingerprint", err)
			}
		})
	}
}

func TestGeographicFeeTaxRejectsInvalidComponents(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*GeographicAllocation)
	}{
		{"country", func(a *GeographicAllocation) { a.Scope.CountryCode = "NG" }}, {"currency", func(a *GeographicAllocation) { a.Currency = "NGN" }},
		{"change", func(a *GeographicAllocation) { a.FeeTax.ChangeID = "not-a-change" }}, {"zero revision", func(a *GeographicAllocation) { a.FeeTax.Revision = 0 }}, {"unbounded revision", func(a *GeographicAllocation) { a.FeeTax.Revision = 10001 }},
		{"publisher", func(a *GeographicAllocation) { a.FeeTax.StatementAuthorityID = "other-publisher" }}, {"account", func(a *GeographicAllocation) { a.FeeTax.ConfirmationAuthorityID = "other-account" }},
		{"statement ref", func(a *GeographicAllocation) { a.FeeTax.StatementReference = "" }}, {"confirmation ref", func(a *GeographicAllocation) { a.FeeTax.ConfirmationReference = "https://bank.test/document" }},
		{"statement hash", func(a *GeographicAllocation) { a.FeeTax.StatementEvidenceSHA256 = "unverified" }}, {"confirmation hash", func(a *GeographicAllocation) { a.FeeTax.ConfirmationEvidenceSHA256 = "" }},
		{"policy", func(a *GeographicAllocation) { a.FeeTax.AccountingPolicyReference = "" }}, {"basis", func(a *GeographicAllocation) { a.FeeTax.RecognitionBasis = "GROSS_EARNINGS" }},
		{"cash", func(a *GeographicAllocation) { a.FeeTax.CashAmountMinor++ }}, {"basis amount", func(a *GeographicAllocation) { a.FeeTax.AccountingAmountMinor++ }},
		{"gross", func(a *GeographicAllocation) { a.FeeTax.GrossAmountMinor++ }}, {"unsafe gross", func(a *GeographicAllocation) { a.FeeTax.GrossAmountMinor = 1 << 62 }},
		{"negative fee", func(a *GeographicAllocation) { a.FeeTax.FeeExpenseMinor = -1 }}, {"negative tax", func(a *GeographicAllocation) { a.FeeTax.TaxExpenseMinor = -1 }}, {"negative asset", func(a *GeographicAllocation) { a.FeeTax.TaxReceivableMinor = -1 }},
		{"fee overflow", func(a *GeographicAllocation) { a.FeeTax.FeeExpenseMinor = 1 << 62 }}, {"missing asset", func(a *GeographicAllocation) { a.FeeTax.TaxReceivableMinor = 0 }},
		{"statement time", func(a *GeographicAllocation) { a.FeeTax.StatementFinalizedAt = time.Time{} }}, {"confirmation time", func(a *GeographicAllocation) { a.FeeTax.ConfirmedAt = time.Time{} }},
		{"confirmation precedes statement", func(a *GeographicAllocation) {
			a.FeeTax.ConfirmedAt = a.FeeTax.StatementFinalizedAt.Add(-time.Nanosecond)
		}},
		{"geography one nanosecond early", func(a *GeographicAllocation) { a.FinalizedAt = a.FeeTax.ConfirmedAt.Add(-time.Nanosecond) }},
		{"asset promoted to cash", func(a *GeographicAllocation) {
			a.NetAmountMinor += a.FeeTax.TaxReceivableMinor
			a.Lines[0].AmountMinor += a.FeeTax.TaxReceivableMinor
		}},
		{"fees deducted twice", func(a *GeographicAllocation) {
			a.NetAmountMinor -= a.FeeTax.FeeExpenseMinor
			a.Lines[0].AmountMinor -= a.FeeTax.FeeExpenseMinor
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := feeTaxGeographicVector(t)
			tc.edit(&a)
			if a.ValidFor(Lookup{Scope: a.Scope, Reference: a.Reference}) {
				t.Fatal("invalid financial fee authority accepted")
			}
		})
	}
}

func TestSignedGeographicFeeTaxWitness(t *testing.T) {
	a, expected, _ := feeTaxGeographicVector(t)
	c := geographyClient(t, func(w http.ResponseWriter, r *http.Request, request wireRequest, proof string) {
		signedReply(w, testGeography.Key, proof, http.StatusOK, marshal(wireResponse[GeographicClaims]{Status: geographyFinal, ObservedAt: time.Now(), Receipt: a.GeographicClaims}))
	})
	v, err := c.ReadGeographicAllocation(t.Context(), Lookup{Scope: testScope, Reference: a.Reference})
	if err != nil || v.FeeTax == nil || v.EvidenceSHA256 != expected {
		t.Fatal("signed geographic fee evidence rejected", v, err)
	}
}
