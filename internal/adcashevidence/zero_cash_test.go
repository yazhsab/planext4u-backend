package adcashevidence

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func validZeroCash(request wireRequest) wireResponse[ZeroCashClaims] {
	value := validNettedRemittance(request)
	value.Receipt.AmountMinor, value.Receipt.GrossAmountMinor = 0, 50000
	return wireResponse[ZeroCashClaims]{Status: zeroCashPublisherFinal, ObservedAt: value.ObservedAt, Receipt: ZeroCashClaims(value.Receipt)}
}

func validNonCash(request wireRequest) wireResponse[NonCashConfirmationClaims] {
	return wireResponse[NonCashConfirmationClaims]{Status: zeroCashAccountFinal, ObservedAt: time.Now(), Receipt: NonCashConfirmationClaims{
		Scope: request.Scope, AuthorityID: testBank.ID, Reference: request.Reference, Basis: zeroCashBasis,
		PublisherAuthorityID: testRemittance.ID, PublisherSettlementReference: "zero-settlement-205",
		PublisherEvidenceSHA256: "9712ece7331fdd4d2860d20288d67778fdd8204fff665ec9e0800a944e5102b8",
		Currency:                "INR", CashAmountMinor: 0, FinalizedAt: testSettled,
	}}
}

func TestZeroCashRequiresExplicitIndependentNonCashConfirmation(t *testing.T) {
	c := newTestClient(t,
		checkedHandler(t, testRemittance, zeroCashPublisherPath, func(w http.ResponseWriter, _ *http.Request, r wireRequest, p string) {
			signedReply(w, testRemittance.Key, p, 200, marshal(validZeroCash(r)))
		}),
		checkedHandler(t, testBank, zeroCashAccountPath, func(w http.ResponseWriter, _ *http.Request, r wireRequest, p string) {
			signedReply(w, testBank.Key, p, 200, marshal(validNonCash(r)))
		}))
	p, a := Lookup{testScope, "zero-settlement-205"}, Lookup{testScope, "non-cash-205"}
	pub, err := c.ReadZeroCashSettlement(t.Context(), p)
	if err != nil || pub.AmountMinor != 0 || pub.GrossAmountMinor != 50000 || pub.EvidenceSHA256 != validNonCash(wireRequest{}).Receipt.PublisherEvidenceSHA256 {
		t.Fatal(pub, err)
	}
	account, err := c.ReadNonCashConfirmation(t.Context(), a)
	if err != nil || !(ConfirmedZeroCashSettlement{pub, account}).ValidFor(p, a) {
		t.Fatal("independent zero-cash sources did not correlate", account, err)
	}
	claims := pub.CanonicalClaims()
	claims.Deductions[0].AmountMinor--
	if pub.Deductions[0].AmountMinor != 40000 {
		t.Fatal("canonical claims alias retained corrections")
	}
	claims = pub.CanonicalClaims()
	claims.FinalizedAt = claims.FinalizedAt.In(time.FixedZone("IST", 19800))
	claims.Deductions[0], claims.Deductions[1] = claims.Deductions[1], claims.Deductions[0]
	if digest, err := ZeroCashFingerprint(claims); err != nil || digest != pub.EvidenceSHA256 {
		t.Fatal("source ordering or India timezone changed zero-cash proof", digest, err)
	}
	oldDigest, _ := NettedRemittanceFingerprint(NettedRemittanceClaims(claims))
	if oldDigest == pub.EvidenceSHA256 {
		t.Fatal("zero-cash settlement can masquerade as a cash remittance")
	}
	if (NettedDeposit{Remittance: NettedRemittance{NettedRemittanceClaims: NettedRemittanceClaims(pub.ZeroCashClaims), ObservedAt: pub.ObservedAt, EvidenceSHA256: pub.EvidenceSHA256}}).ValidFor(p, a) {
		t.Fatal("non-cash evidence became bank cash")
	}
}

func TestZeroCashRejectsUnexplainedMoneyAndImplicitZero(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*wireResponse[ZeroCashClaims])
		raw    func([]byte) []byte
	}{
		{"positive cash", func(v *wireResponse[ZeroCashClaims]) { v.Receipt.AmountMinor = 1 }, nil},
		{"negative cash", func(v *wireResponse[ZeroCashClaims]) { v.Receipt.AmountMinor = -1 }, nil},
		{"ordinary cash status", func(v *wireResponse[ZeroCashClaims]) { v.Status = nettedRemittanceFinal }, nil},
		{"incomplete corrections", func(v *wireResponse[ZeroCashClaims]) { v.Receipt.Deductions[0].AmountMinor-- }, nil},
		{"over recovery", func(v *wireResponse[ZeroCashClaims]) { v.Receipt.Deductions[0].AmountMinor++ }, nil},
		{"duplicate recovery", func(v *wireResponse[ZeroCashClaims]) {
			v.Receipt.Deductions[1].Reference = v.Receipt.Deductions[0].Reference
		}, nil},
		{"foreign country", func(v *wireResponse[ZeroCashClaims]) { v.Receipt.Scope.CountryCode = "NG" }, nil},
		{"foreign currency", func(v *wireResponse[ZeroCashClaims]) { v.Receipt.Currency = "USD" }, nil},
		{"future source", func(v *wireResponse[ZeroCashClaims]) { v.Receipt.FinalizedAt = v.ObservedAt.Add(time.Hour) }, nil},
		{"missing zero", nil, func(b []byte) []byte { return []byte(strings.Replace(string(b), `"amount_minor":0,`, "", 1)) }},
		{"null zero", nil, func(b []byte) []byte {
			return []byte(strings.Replace(string(b), `"amount_minor":0`, `"amount_minor":null`, 1))
		}},
		{"unknown field", nil, func(b []byte) []byte {
			return []byte(strings.Replace(string(b), `"amount_minor":0`, `"amount_minor":0,"bank_movement_reference":"fabricated"`, 1))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, checkedHandler(t, testRemittance, zeroCashPublisherPath, func(w http.ResponseWriter, _ *http.Request, r wireRequest, p string) {
				v := validZeroCash(r)
				if tc.change != nil {
					tc.change(&v)
				}
				b := marshal(v)
				if tc.raw != nil {
					b = tc.raw(b)
				}
				signedReply(w, testRemittance.Key, p, 200, b)
			}), nil)
			if v, err := c.ReadZeroCashSettlement(t.Context(), Lookup{testScope, "zero-settlement-205"}); !errors.Is(err, ErrUnavailable) || v.Reference != "" {
				t.Fatal("invalid zero settlement escaped verification", v, err)
			}
		})
	}
}

func TestNonCashConfirmationRejectsAbsenceAndUnrelatedSettlement(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*wireResponse[NonCashConfirmationClaims])
		raw    func([]byte) []byte
		status int
	}{
		{"statement absence", nil, nil, 404},
		{"source outage", nil, nil, 503},
		{"bank credit status", func(v *wireResponse[NonCashConfirmationClaims]) { v.Status = bankCredit }, nil, 200},
		{"missing disposition", func(v *wireResponse[NonCashConfirmationClaims]) { v.Receipt.Basis = "" }, nil, 200},
		{"positive transfer", func(v *wireResponse[NonCashConfirmationClaims]) { v.Receipt.CashAmountMinor = 1 }, nil, 200},
		{"self attestation", func(v *wireResponse[NonCashConfirmationClaims]) { v.Receipt.AuthorityID = testRemittance.ID }, nil, 200},
		{"other publisher authority", func(v *wireResponse[NonCashConfirmationClaims]) { v.Receipt.PublisherAuthorityID = "unrelated" }, nil, 200},
		{"missing zero", nil, func(b []byte) []byte { return []byte(strings.Replace(string(b), `"cash_amount_minor":0,`, "", 1)) }, 200},
		{"null zero", nil, func(b []byte) []byte {
			return []byte(strings.Replace(string(b), `"cash_amount_minor":0`, `"cash_amount_minor":null`, 1))
		}, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, nil, checkedHandler(t, testBank, zeroCashAccountPath, func(w http.ResponseWriter, _ *http.Request, r wireRequest, p string) {
				v := validNonCash(r)
				if tc.change != nil {
					tc.change(&v)
				}
				b := marshal(v)
				if tc.raw != nil {
					b = tc.raw(b)
				}
				if tc.status != 200 {
					b = nil
				}
				signedReply(w, testBank.Key, p, tc.status, b)
			}))
			if v, err := c.ReadNonCashConfirmation(t.Context(), Lookup{testScope, "non-cash-205"}); err == nil || v.Reference != "" {
				t.Fatal("unverified absence or disposition escaped", v, err)
			}
		})
	}
	pub := ZeroCashSettlement{ZeroCashClaims: validZeroCash(wireRequest{Scope: testScope, Reference: "zero-settlement-205"}).Receipt, ObservedAt: time.Now(), EvidenceSHA256: strings.Repeat("a", 64)}
	base := validNonCash(wireRequest{Scope: testScope, Reference: "non-cash-205"}).Receipt
	base.PublisherEvidenceSHA256 = pub.EvidenceSHA256
	for _, mutate := range []func(*NonCashConfirmationClaims){
		func(v *NonCashConfirmationClaims) { v.PublisherSettlementReference = "other-settlement" },
		func(v *NonCashConfirmationClaims) { v.PublisherEvidenceSHA256 = strings.Repeat("b", 64) },
		func(v *NonCashConfirmationClaims) { v.FinalizedAt = pub.FinalizedAt.Add(-time.Second) },
	} {
		v := base
		mutate(&v)
		account := NonCashConfirmation{v, time.Now(), strings.Repeat("c", 64)}
		if (ConfirmedZeroCashSettlement{pub, account}).ValidFor(Lookup{testScope, pub.Reference}, Lookup{testScope, account.Reference}) {
			t.Fatal("non-cash confirmation authorized a different final settlement")
		}
	}
}
