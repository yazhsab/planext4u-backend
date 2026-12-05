package adcashevidence

import (
	"encoding/json"
	"net/http"
	"os"
	"testing"
	"time"
)

type originalReceiptVectors struct {
	Publisher       remittanceClaims   `json:"publisher_claims"`
	Bank            bankMovementClaims `json:"bank_claims"`
	PublisherSHA256 string             `json:"publisher_sha256"`
	BankSHA256      string             `json:"bank_sha256"`
}

func readOriginalReceiptVectors(t *testing.T) originalReceiptVectors {
	t.Helper()
	raw, err := os.ReadFile("testdata/original_receipt_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v originalReceiptVectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestOriginalReceiptFingerprintVectors(t *testing.T) {
	v := readOriginalReceiptVectors(t)
	p := Remittance{Scope: v.Publisher.Scope, AuthorityID: v.Publisher.AuthorityID, Reference: v.Publisher.Reference, Currency: v.Publisher.Currency,
		AmountMinor: v.Publisher.AmountMinor, FinalizedAt: v.Publisher.FinalizedAt}
	b := BankMovement{Scope: v.Bank.Scope, AuthorityID: v.Bank.AuthorityID, Reference: v.Bank.Reference, Currency: v.Bank.Currency,
		AmountMinor: v.Bank.AmountMinor, RemittanceAuthorityID: v.Bank.RemittanceAuthorityID, RemittanceReference: v.Bank.RemittanceReference, SettledAt: v.Bank.SettledAt}
	check := func(t *testing.T) {
		t.Helper()
		ph, pe := RemittanceFingerprint(p)
		bh, be := BankMovementFingerprint(b)
		if pe != nil || be != nil || ph != v.PublisherSHA256 || bh != v.BankSHA256 || ph == bh {
			t.Fatal("original Python fingerprint mismatch", ph, bh, pe, be)
		}
	}
	t.Run("independent Python", check)
	t.Run("IST and new observation", func(t *testing.T) {
		ist := time.FixedZone("IST", 19800)
		p.FinalizedAt, b.SettledAt = p.FinalizedAt.In(ist), b.SettledAt.In(ist)
		p.ObservedAt, b.ObservedAt = time.Now(), time.Now()
		p.EvidenceSHA256, b.EvidenceSHA256 = "not-part-of-claims", "not-part-of-claims"
		check(t)
	})
	t.Run("nanoseconds retained", func(t *testing.T) {
		p.FinalizedAt = p.FinalizedAt.Add(-time.Nanosecond)
		b.SettledAt = b.SettledAt.Add(-time.Nanosecond)
		ph, _ := RemittanceFingerprint(p)
		bh, _ := BankMovementFingerprint(b)
		if ph == v.PublisherSHA256 || bh == v.BankSHA256 {
			t.Fatal("lost nanoseconds reused accepted fingerprint")
		}
	})
}

func TestOriginalReceiptFingerprintsMatchAuthenticatedTransport(t *testing.T) {
	v := readOriginalReceiptVectors(t)
	c := newTestClient(t,
		checkedHandler(t, testRemittance, remittancePath, func(w http.ResponseWriter, r *http.Request, req wireRequest, proof string) {
			signedReply(w, testRemittance.Key, proof, http.StatusOK, marshal(wireResponse[remittanceClaims]{Status: remittanceFinal, ObservedAt: time.Now(), Receipt: v.Publisher}))
		}),
		checkedHandler(t, testBank, bankMovementPath, func(w http.ResponseWriter, r *http.Request, req wireRequest, proof string) {
			signedReply(w, testBank.Key, proof, http.StatusOK, marshal(wireResponse[bankMovementClaims]{Status: bankCredit, ObservedAt: time.Now(), Receipt: v.Bank}))
		}))
	p, err := c.ReadRemittance(t.Context(), Lookup{Scope: testScope, Reference: v.Publisher.Reference})
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.ReadBankMovement(t.Context(), Lookup{Scope: testScope, Reference: v.Bank.Reference})
	if err != nil {
		t.Fatal(err)
	}
	ph, pe := RemittanceFingerprint(p)
	bh, be := BankMovementFingerprint(b)
	if pe != nil || be != nil || ph != p.EvidenceSHA256 || bh != b.EvidenceSHA256 || ph != v.PublisherSHA256 || bh != v.BankSHA256 {
		t.Fatal("reconstruction changed authenticated original identity")
	}
}
