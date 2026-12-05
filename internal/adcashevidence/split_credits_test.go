package adcashevidence

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/financial"
)

// These vectors were computed independently with Python hashlib over the
// documented fixed-order UTF-8 JSON, not with this package's digest helper.
const (
	splitPublisherVector = "a3e8f0d1600f17b6cd88ec7fb542ec10b0054372bf371469559c1c1625148b04"
	splitAccountVector   = "72bb27f0fbd72b71bfc0a4895600da4fbd8a3a5ee3f7af514c9900019bd4582f"
)

func validSplitPublisher(request wireRequest) wireResponse[SplitRemittanceClaims] {
	return wireResponse[SplitRemittanceClaims]{Status: splitRemittanceFinal, ObservedAt: time.Now(), Receipt: SplitRemittanceClaims{
		Scope: request.Scope, AuthorityID: testRemittance.ID, Reference: request.Reference, Currency: "INR",
		AmountMinor: 70000, GrossAmountMinor: 120000, FinalizedAt: testFinalized,
		Transfers:  []SplitTransfer{{"transfer-a", 30000, testFinalized.Add(-time.Hour)}, {"transfer-b", 40000, testFinalized}},
		Deductions: []NettingDeduction{{"remittance-old-203", "correction-203", 40000, testFinalized.Add(-time.Hour)}, {"remittance-old-204", "correction-204", 10000, testFinalized.Add(-time.Hour)}},
	}}
}

func validSplitAccount(request wireRequest) wireResponse[SplitCreditConfirmationClaims] {
	return wireResponse[SplitCreditConfirmationClaims]{Status: splitCreditFinal, ObservedAt: time.Now(), Receipt: SplitCreditConfirmationClaims{
		Scope: request.Scope, AuthorityID: testBank.ID, Reference: request.Reference, Currency: "INR", AmountMinor: 70000,
		PublisherAuthorityID: testRemittance.ID, PublisherRemittanceReference: "remittance-split-349", PublisherEvidenceSHA256: splitPublisherVector,
		Credits:     []SplitCredit{{"transfer-a", "credit-split-a", 30000, testSettled}, {"transfer-b", "credit-split-b", 40000, testSettled.Add(time.Hour)}},
		FinalizedAt: testSettled.Add(time.Hour),
	}}
}

func TestSplitDepositPreservesOneEarningAndEveryIndependentBankCredit(t *testing.T) {
	var publisherCalls, accountCalls atomic.Int32
	publisher := checkedHandler(t, testRemittance, splitRemittancePath, func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
		reply := validSplitPublisher(request)
		if publisherCalls.Add(1) == 2 {
			r := &reply.Receipt
			r.Transfers[0], r.Transfers[1] = r.Transfers[1], r.Transfers[0]
			r.Deductions[0], r.Deductions[1] = r.Deductions[1], r.Deductions[0]
			r.FinalizedAt = r.FinalizedAt.In(time.FixedZone("IST", 19800))
			for i := range r.Transfers {
				r.Transfers[i].IssuedAt = r.Transfers[i].IssuedAt.In(time.FixedZone("IST", 19800))
			}
			for i := range r.Deductions {
				r.Deductions[i].FinalizedAt = r.Deductions[i].FinalizedAt.In(time.FixedZone("IST", 19800))
			}
		}
		signedReply(w, testRemittance.Key, proof, 200, marshal(reply))
	})
	account := checkedHandler(t, testBank, splitCreditPath, func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
		reply := validSplitAccount(request)
		if accountCalls.Add(1) == 2 {
			r := &reply.Receipt
			r.Credits[0], r.Credits[1] = r.Credits[1], r.Credits[0]
			r.FinalizedAt = r.FinalizedAt.In(time.FixedZone("IST", 19800))
			for i := range r.Credits {
				r.Credits[i].SettledAt = r.Credits[i].SettledAt.In(time.FixedZone("IST", 19800))
			}
		}
		signedReply(w, testBank.Key, proof, 200, marshal(reply))
	})
	ordinaryBank := checkedHandler(t, testBank, bankMovementPath, func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
		reply := validBankMovement(request)
		reply.Receipt.RemittanceReference = "remittance-split-349"
		switch request.Reference {
		case "credit-split-a":
			reply.Receipt.AmountMinor = 30000
		case "credit-split-b":
			reply.Receipt.AmountMinor = 40000
			reply.Receipt.SettledAt = testSettled.Add(time.Hour)
		default:
			t.Fatal("unexpected aggregate or unknown bank lookup")
		}
		signedReply(w, testBank.Key, proof, 200, marshal(reply))
	})
	c := newTestClient(t, publisher, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == splitCreditPath {
			account.ServeHTTP(w, r)
		} else {
			ordinaryBank.ServeHTTP(w, r)
		}
	}))
	if publisherCalls.Load() != 0 || accountCalls.Load() != 0 {
		t.Fatal("client construction contacted a financial authority")
	}
	pLookup, aLookup := Lookup{testScope, "remittance-split-349"}, Lookup{testScope, "confirmation-split-349"}
	first, err := c.ReadSplitDeposit(t.Context(), pLookup, aLookup)
	if err != nil || !first.ValidFor(pLookup, aLookup) || first.Publisher.AmountMinor != 70000 || first.Publisher.GrossAmountMinor != 120000 ||
		len(first.Account.Credits) != 2 || first.Publisher.EvidenceSHA256 != splitPublisherVector || first.Account.EvidenceSHA256 != splitAccountVector {
		t.Fatal("split cash and its single accounting basis did not match independent vectors", first, err)
	}
	second, err := c.ReadSplitDeposit(t.Context(), pLookup, aLookup)
	if err != nil || second.Publisher.EvidenceSHA256 != first.Publisher.EvidenceSHA256 || second.Account.EvidenceSHA256 != first.Account.EvidenceSHA256 || publisherCalls.Load() != 2 || accountCalls.Load() != 2 {
		t.Fatal("ordering, lookup nonces or India timezone changed retained financial evidence", err)
	}
	credits, err := first.Account.BankMovements()
	if err != nil || len(credits) != 2 {
		t.Fatal("individual settled credits were unavailable", err)
	}
	want := []string{"5ce38477c64db3bc7f00d2606c8bd91721a218328dda89e179fcf561abe4e3f2", "1dd0d06d16ad2b2dc0536ca80592958c3a042fe421396bc19f762bdec78cf6ef"}
	var total int64
	for i, credit := range credits {
		lookup := Lookup{testScope, credit.Reference}
		individual, readErr := c.ReadBankMovement(t.Context(), lookup)
		if readErr != nil || !credit.ValidFor(lookup) || credit.EvidenceSHA256 != want[i] || credit.EvidenceSHA256 != individual.EvidenceSHA256 || credit.AmountMinor == first.Publisher.AmountMinor {
			t.Fatal("bundle credit differs from independent bank vector or ordinary credit evidence", credit, individual, readErr)
		}
		total += credit.AmountMinor
	}
	if total != 70000 {
		t.Fatal("actual credit conservation failed", total)
	}
	pCopy, aCopy := second.Publisher.CanonicalClaims(), second.Account.CanonicalClaims()
	pCopy.Transfers[0].AmountMinor--
	pCopy.Deductions[0].AmountMinor--
	aCopy.Credits[0].AmountMinor--
	if second.Publisher.Transfers[0].AmountMinor != 30000 || second.Publisher.Deductions[0].AmountMinor != 40000 || second.Account.Credits[0].AmountMinor != 30000 {
		t.Fatal("canonical claim copies expose retained evidence slices")
	}
	changed, _ := SplitRemittanceFingerprint(pCopy)
	accountChanged, _ := SplitCreditConfirmationFingerprint(aCopy)
	if changed == splitPublisherVector || accountChanged == splitAccountVector {
		t.Fatal("changed retained financial facts reused their evidence identity")
	}
}

func TestSplitPublisherRejectsIncompleteOrInconsistentFinancialInventory(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*wireResponse[SplitRemittanceClaims])
	}{
		{"ordinary status", func(v *wireResponse[SplitRemittanceClaims]) { v.Status = remittanceFinal }},
		{"netting status", func(v *wireResponse[SplitRemittanceClaims]) { v.Status = nettedRemittanceFinal }},
		{"pending", func(v *wireResponse[SplitRemittanceClaims]) { v.Status = "PENDING" }},
		{"foreign authority", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.AuthorityID = "other" }},
		{"foreign tenant", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Scope.TenantID = "other" }},
		{"foreign country", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Scope.CountryCode = "NG" }},
		{"foreign publisher", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Scope.PublisherID = "other" }},
		{"foreign account", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Scope.SettlementAccountID = "other" }},
		{"foreign currency", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Currency = "USD" }},
		{"foreign reference", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Reference = "other" }},
		{"zero cash", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.AmountMinor = 0 }},
		{"negative cash", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.AmountMinor = -1 }},
		{"overflow cash", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.AmountMinor = math.MaxInt64 }},
		{"unsafe gross", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.GrossAmountMinor = financial.MaxSafeMinor + 1 }},
		{"gross below cash", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.GrossAmountMinor = 69999 }},
		{"missing inventory", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Transfers = nil }},
		{"single transfer", func(v *wireResponse[SplitRemittanceClaims]) {
			v.Receipt.Transfers = []SplitTransfer{{"transfer-a", 70000, testFinalized}}
		}},
		{"over transfer limit", func(v *wireResponse[SplitRemittanceClaims]) {
			for len(v.Receipt.Transfers) <= maxSplitCredits {
				v.Receipt.Transfers = append(v.Receipt.Transfers, v.Receipt.Transfers[0])
			}
		}},
		{"duplicate transfer", func(v *wireResponse[SplitRemittanceClaims]) {
			v.Receipt.Transfers[1].Reference = v.Receipt.Transfers[0].Reference
		}},
		{"transfer reuses remittance", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Transfers[0].Reference = v.Receipt.Reference }},
		{"transfer reuses original", func(v *wireResponse[SplitRemittanceClaims]) {
			v.Receipt.Transfers[0].Reference = v.Receipt.Deductions[0].OriginalRemittanceReference
		}},
		{"transfer missing identity", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Transfers[0].Reference = "" }},
		{"missing cash", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Transfers[0].AmountMinor-- }},
		{"excess cash", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Transfers[0].AmountMinor++ }},
		{"zero transfer", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Transfers[0].AmountMinor = 0 }},
		{"negative transfer", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Transfers[0].AmountMinor = -1 }},
		{"overflow transfer", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Transfers[0].AmountMinor = math.MaxInt64 }},
		{"unissued transfer", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Transfers[0].IssuedAt = time.Time{} }},
		{"late issued transfer", func(v *wireResponse[SplitRemittanceClaims]) {
			v.Receipt.Transfers[0].IssuedAt = testFinalized.Add(time.Second)
		}},
		{"unknown recovery inventory", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Deductions = nil }},
		{"missing recovery", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Deductions = []NettingDeduction{} }},
		{"over recovery limit", func(v *wireResponse[SplitRemittanceClaims]) {
			for len(v.Receipt.Deductions) <= maxNettingDeductions {
				v.Receipt.Deductions = append(v.Receipt.Deductions, v.Receipt.Deductions[0])
			}
		}},
		{"duplicate correction", func(v *wireResponse[SplitRemittanceClaims]) {
			v.Receipt.Deductions[1].Reference = v.Receipt.Deductions[0].Reference
		}},
		{"correction reuses transfer", func(v *wireResponse[SplitRemittanceClaims]) {
			v.Receipt.Deductions[0].Reference = v.Receipt.Transfers[0].Reference
		}},
		{"correction reuses original", func(v *wireResponse[SplitRemittanceClaims]) {
			v.Receipt.Deductions[0].Reference = v.Receipt.Deductions[1].OriginalRemittanceReference
		}},
		{"correction reuses parent", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Deductions[0].Reference = v.Receipt.Reference }},
		{"missing original", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Deductions[0].OriginalRemittanceReference = "" }},
		{"self correction", func(v *wireResponse[SplitRemittanceClaims]) {
			v.Receipt.Deductions[0].OriginalRemittanceReference = v.Receipt.Reference
		}},
		{"zero correction", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Deductions[0].AmountMinor = 0 }},
		{"overflow correction", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Deductions[0].AmountMinor = math.MaxInt64 }},
		{"under recovery", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Deductions[0].AmountMinor-- }},
		{"over recovery", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Deductions[0].AmountMinor++ }},
		{"undated correction", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.Deductions[0].FinalizedAt = time.Time{} }},
		{"later correction", func(v *wireResponse[SplitRemittanceClaims]) {
			v.Receipt.Deductions[0].FinalizedAt = testFinalized.Add(time.Second)
		}},
		{"undated remittance", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.FinalizedAt = time.Time{} }},
		{"future remittance", func(v *wireResponse[SplitRemittanceClaims]) { v.Receipt.FinalizedAt = time.Now().Add(time.Hour) }},
		{"stale observation", func(v *wireResponse[SplitRemittanceClaims]) { v.ObservedAt = time.Now().Add(-time.Minute) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, checkedHandler(t, testRemittance, splitRemittancePath, func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
				v := validSplitPublisher(request)
				tc.edit(&v)
				signedReply(w, testRemittance.Key, proof, 200, marshal(v))
			}), nil)
			got, err := c.ReadSplitRemittance(t.Context(), Lookup{testScope, "remittance-split-349"})
			if !errors.Is(err, ErrUnavailable) || got.Reference != "" || len(got.Transfers) != 0 {
				t.Fatal("invalid complete transfer inventory escaped verification", got, err)
			}
		})
	}
}

func TestSplitAccountRejectsUnsettledIncompleteOrReusedCredits(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*wireResponse[SplitCreditConfirmationClaims])
	}{
		{"ordinary status", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Status = bankCredit }},
		{"debit status", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Status = bankDebitSettled }},
		{"pending", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Status = "PENDING" }},
		{"foreign authority", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.AuthorityID = "other" }},
		{"foreign publisher authority", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.PublisherAuthorityID = "other" }},
		{"same authority", func(v *wireResponse[SplitCreditConfirmationClaims]) {
			v.Receipt.PublisherAuthorityID = v.Receipt.AuthorityID
		}},
		{"missing publisher", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.PublisherRemittanceReference = "" }},
		{"missing publisher hash", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.PublisherEvidenceSHA256 = "" }},
		{"foreign tenant", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.Scope.TenantID = "other" }},
		{"foreign country", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.Scope.CountryCode = "NG" }},
		{"foreign publisher", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.Scope.PublisherID = "other" }},
		{"foreign account", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.Scope.SettlementAccountID = "other" }},
		{"foreign currency", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.Currency = "USD" }},
		{"foreign reference", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.Reference = "other" }},
		{"zero cash", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.AmountMinor = 0 }},
		{"negative cash", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.AmountMinor = -1 }},
		{"unsafe cash", func(v *wireResponse[SplitCreditConfirmationClaims]) {
			v.Receipt.AmountMinor = financial.MaxSafeMinor + 1
		}},
		{"missing credits", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.Credits = nil }},
		{"one credit", func(v *wireResponse[SplitCreditConfirmationClaims]) {
			v.Receipt.Credits = []SplitCredit{{"transfer-a", "credit-a", 70000, testSettled}}
		}},
		{"too many credits", func(v *wireResponse[SplitCreditConfirmationClaims]) {
			for len(v.Receipt.Credits) <= maxSplitCredits {
				v.Receipt.Credits = append(v.Receipt.Credits, v.Receipt.Credits[0])
			}
		}},
		{"duplicate transfer", func(v *wireResponse[SplitCreditConfirmationClaims]) {
			v.Receipt.Credits[1].TransferReference = v.Receipt.Credits[0].TransferReference
		}},
		{"duplicate movement", func(v *wireResponse[SplitCreditConfirmationClaims]) {
			v.Receipt.Credits[1].BankMovementReference = v.Receipt.Credits[0].BankMovementReference
		}},
		{"movement reuses confirmation", func(v *wireResponse[SplitCreditConfirmationClaims]) {
			v.Receipt.Credits[0].BankMovementReference = v.Receipt.Reference
		}},
		{"transfer reuses remittance", func(v *wireResponse[SplitCreditConfirmationClaims]) {
			v.Receipt.Credits[0].TransferReference = v.Receipt.PublisherRemittanceReference
		}},
		{"missing transfer", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.Credits[0].TransferReference = "" }},
		{"missing movement", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.Credits[0].BankMovementReference = "" }},
		{"missing cash", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.Credits[0].AmountMinor-- }},
		{"excess cash", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.Credits[0].AmountMinor++ }},
		{"zero credit", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.Credits[0].AmountMinor = 0 }},
		{"negative credit", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.Credits[0].AmountMinor = -1 }},
		{"overflow credit", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.Credits[0].AmountMinor = math.MaxInt64 }},
		{"unsettled credit", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.Credits[0].SettledAt = time.Time{} }},
		{"late settlement", func(v *wireResponse[SplitCreditConfirmationClaims]) {
			v.Receipt.Credits[0].SettledAt = v.Receipt.FinalizedAt.Add(time.Second)
		}},
		{"undated confirmation", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.FinalizedAt = time.Time{} }},
		{"future confirmation", func(v *wireResponse[SplitCreditConfirmationClaims]) {
			v.Receipt.FinalizedAt = time.Now().Add(time.Hour)
		}},
		{"stale observation", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.ObservedAt = time.Now().Add(-time.Minute) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, nil, checkedHandler(t, testBank, splitCreditPath, func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
				v := validSplitAccount(request)
				tc.edit(&v)
				signedReply(w, testBank.Key, proof, 200, marshal(v))
			}))
			got, err := c.ReadSplitCreditConfirmation(t.Context(), Lookup{testScope, "confirmation-split-349"})
			if !errors.Is(err, ErrUnavailable) || got.Reference != "" || len(got.Credits) != 0 {
				t.Fatal("invalid bank credit inventory escaped verification", got, err)
			}
		})
	}
}

func TestSplitDepositRequiresExactBijectionAndPublisherEvidence(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*wireResponse[SplitCreditConfirmationClaims])
	}{
		{"different publisher hash", func(v *wireResponse[SplitCreditConfirmationClaims]) {
			v.Receipt.PublisherEvidenceSHA256 = strings.Repeat("0", 64)
		}},
		{"different publisher reference", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.PublisherRemittanceReference = "other" }},
		{"different transfer", func(v *wireResponse[SplitCreditConfirmationClaims]) { v.Receipt.Credits[0].TransferReference = "other" }},
		{"same total different split", func(v *wireResponse[SplitCreditConfirmationClaims]) {
			v.Receipt.Credits[0].AmountMinor++
			v.Receipt.Credits[1].AmountMinor--
		}},
		{"credit before transfer issuance", func(v *wireResponse[SplitCreditConfirmationClaims]) {
			v.Receipt.Credits[0].SettledAt = testFinalized.Add(-2 * time.Hour)
		}},
		{"confirmation before publisher finality", func(v *wireResponse[SplitCreditConfirmationClaims]) {
			v.Receipt.FinalizedAt = testFinalized.Add(-time.Minute)
			for i := range v.Receipt.Credits {
				v.Receipt.Credits[i].SettledAt = v.Receipt.FinalizedAt
			}
		}},
		{"same total different cardinality", func(v *wireResponse[SplitCreditConfirmationClaims]) {
			v.Receipt.Credits[1].AmountMinor--
			v.Receipt.Credits = append(v.Receipt.Credits, SplitCredit{"transfer-c", "credit-c", 1, testSettled})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, checkedHandler(t, testRemittance, splitRemittancePath, func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
				signedReply(w, testRemittance.Key, proof, 200, marshal(validSplitPublisher(request)))
			}), checkedHandler(t, testBank, splitCreditPath, func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
				v := validSplitAccount(request)
				tc.edit(&v)
				signedReply(w, testBank.Key, proof, 200, marshal(v))
			}))
			got, err := c.ReadSplitDeposit(t.Context(), Lookup{testScope, "remittance-split-349"}, Lookup{testScope, "confirmation-split-349"})
			if !errors.Is(err, ErrUnavailable) || got.Publisher.Reference != "" || got.Account.Reference != "" {
				t.Fatal("uncorrelated independently signed facts established a split deposit", got, err)
			}
		})
	}
}

func TestSplitCreditTransportIsolationAndBounds(t *testing.T) {
	for _, side := range []string{"publisher", "account"} {
		for _, mode := range []string{"nonce replay", "wrong path", "tampered body", "wrong key", "unknown field", "unknown credit field", "oversized", "trailing JSON", "missing amount", "null amount"} {
			t.Run(side+"/"+mode, func(t *testing.T) {
				path, authority := splitRemittancePath, testRemittance
				if side == "account" {
					path, authority = splitCreditPath, testBank
				}
				var firstProof string
				handler := checkedHandler(t, authority, path, func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
					if firstProof == "" {
						firstProof = proof
					}
					raw := marshal(validSplitPublisher(request))
					if side == "account" {
						raw = marshal(validSplitAccount(request))
					}
					key := authority.Key
					switch mode {
					case "nonce replay":
						proof = firstProof
					case "wrong path":
						proof = requestProof(endpoint{url: &url.URL{Path: remittancePath}, id: authority.ID, key: key}, marshal(request))
					case "wrong key":
						key = bytes.Repeat([]byte{0xC3}, 32)
					case "unknown field":
						raw = bytes.Replace(raw, []byte(`"amount_minor":70000`), []byte(`"unverified_fee":1,"amount_minor":70000`), 1)
					case "unknown credit field":
						raw = bytes.Replace(raw, []byte(`"amount_minor":30000`), []byte(`"unverified_fee":1,"amount_minor":30000`), 1)
					case "oversized":
						raw = append(raw, bytes.Repeat([]byte{' '}, nettingMaxBody)...)
					case "trailing JSON":
						raw = append(raw, []byte(` {}`)...)
					case "missing amount":
						raw = bytes.Replace(raw, []byte(`"amount_minor":70000,`), nil, 1)
					case "null amount":
						raw = bytes.Replace(raw, []byte(`"amount_minor":70000`), []byte(`"amount_minor":null`), 1)
					case "tampered body":
						w.Header().Set("Content-Type", "application/json")
						w.Header().Set(signatureHeader, responseProof(key, proof, 200, raw))
						_, _ = w.Write(bytes.Replace(raw, []byte(`"amount_minor":70000`), []byte(`"amount_minor":70001`), 1))
						return
					}
					signedReply(w, key, proof, 200, raw)
				})
				var c *Client
				if side == "account" {
					c = newTestClient(t, nil, handler)
				} else {
					c = newTestClient(t, handler, nil)
				}
				read := func() error {
					if side == "account" {
						v, err := c.ReadSplitCreditConfirmation(t.Context(), Lookup{testScope, "confirmation-split-349"})
						if err != nil && v.Reference != "" {
							t.Fatal("rejected account proof leaked a receipt")
						}
						return err
					}
					v, err := c.ReadSplitRemittance(t.Context(), Lookup{testScope, "remittance-split-349"})
					if err != nil && v.Reference != "" {
						t.Fatal("rejected publisher proof leaked a receipt")
					}
					return err
				}
				if mode == "nonce replay" {
					if err := read(); err != nil {
						t.Fatal(err)
					}
				}
				if err := read(); !errors.Is(err, ErrUnavailable) {
					t.Fatal("unverifiable split proof escaped", err)
				}
			})
		}
	}
}

func TestSplitCreditCompleteMaximumInventoryAndUnadjustedEarnings(t *testing.T) {
	for _, corrections := range []bool{false, true} {
		t.Run(fmt.Sprintf("corrections-%t", corrections), func(t *testing.T) {
			var publisherSHA string
			c := newTestClient(t, checkedHandler(t, testRemittance, splitRemittancePath, func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
				v := validSplitPublisher(request)
				v.Receipt.AmountMinor = 50
				v.Receipt.GrossAmountMinor = 50
				v.Receipt.Transfers = nil
				v.Receipt.Deductions = []NettingDeduction{}
				for i := range maxSplitCredits {
					v.Receipt.Transfers = append(v.Receipt.Transfers, SplitTransfer{fmt.Sprintf("transfer-%02d", i), 1, testFinalized})
				}
				if corrections {
					v.Receipt.GrossAmountMinor = 100
					for i := range maxNettingDeductions {
						v.Receipt.Deductions = append(v.Receipt.Deductions, NettingDeduction{fmt.Sprintf("original-%02d", i), fmt.Sprintf("correction-%02d", i), 1, testFinalized})
					}
				}
				publisherSHA, _ = SplitRemittanceFingerprint(v.Receipt)
				signedReply(w, testRemittance.Key, proof, 200, marshal(v))
			}), checkedHandler(t, testBank, splitCreditPath, func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
				v := validSplitAccount(request)
				v.Receipt.AmountMinor = 50
				v.Receipt.PublisherEvidenceSHA256 = publisherSHA
				v.Receipt.Credits = nil
				for i := range maxSplitCredits {
					v.Receipt.Credits = append(v.Receipt.Credits, SplitCredit{fmt.Sprintf("transfer-%02d", i), fmt.Sprintf("credit-%02d", i), 1, testSettled})
				}
				signedReply(w, testBank.Key, proof, 200, marshal(v))
			}))
			d, err := c.ReadSplitDeposit(t.Context(), Lookup{testScope, "remittance-split-349"}, Lookup{testScope, "confirmation-split-349"})
			if err != nil || len(d.Account.Credits) != 50 || d.Publisher.AmountMinor != 50 {
				t.Fatal("complete bounded inventory was rejected", err)
			}
		})
	}
}

func TestSplitCreditRejectsInvalidLocalRequestsAndUnavailableSources(t *testing.T) {
	valid := Lookup{testScope, "remittance-split-349"}
	account := Lookup{testScope, "confirmation-split-349"}
	var absent *Client
	if _, err := absent.ReadSplitRemittance(t.Context(), valid); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	if _, err := absent.ReadSplitCreditConfirmation(t.Context(), account); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	for _, lookup := range []Lookup{{}, {Scope: Scope{TenantID: "tenant-a", CountryCode: "NG", Provider: "ADMOB", PublisherID: "pub-123", SettlementAccountID: "settlement-alias-a"}, Reference: "reference"}} {
		if _, err := absent.ReadSplitRemittance(t.Context(), lookup); !errors.Is(err, ErrInvalid) {
			t.Fatal(err)
		}
		if _, err := absent.ReadSplitCreditConfirmation(t.Context(), lookup); !errors.Is(err, ErrInvalid) {
			t.Fatal(err)
		}
		if _, err := absent.ReadSplitDeposit(t.Context(), lookup, account); !errors.Is(err, ErrInvalid) {
			t.Fatal(err)
		}
	}
	if _, err := absent.ReadSplitRemittance(nil, valid); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := absent.ReadSplitCreditConfirmation(nil, account); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := absent.ReadSplitDeposit(nil, valid, account); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	foreign := account
	foreign.Scope.TenantID = "other"
	if _, err := absent.ReadSplitDeposit(t.Context(), valid, foreign); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := (SplitCreditConfirmation{}).BankMovements(); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	c := newTestClient(t, nil, nil)
	if _, err := c.ReadSplitDeposit(t.Context(), valid, account); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	for _, unavailableSide := range []string{"publisher", "account"} {
		t.Run(unavailableSide, func(t *testing.T) {
			pub := checkedHandler(t, testRemittance, splitRemittancePath, func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
				signedReply(w, testRemittance.Key, proof, 200, marshal(validSplitPublisher(request)))
			})
			bank := checkedHandler(t, testBank, splitCreditPath, func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
				signedReply(w, testBank.Key, proof, 200, marshal(validSplitAccount(request)))
			})
			if unavailableSide == "publisher" {
				pub = http.NotFoundHandler()
			} else {
				bank = http.NotFoundHandler()
			}
			client := newTestClient(t, pub, bank)
			if _, err := client.ReadSplitDeposit(t.Context(), valid, account); err == nil {
				t.Fatal("missing source established cash")
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.ReadSplitRemittance(ctx, valid); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}
