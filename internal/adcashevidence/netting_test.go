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

func validNettedRemittance(request wireRequest) wireResponse[NettedRemittanceClaims] {
	return wireResponse[NettedRemittanceClaims]{Status: nettedRemittanceFinal, ObservedAt: time.Now(), Receipt: NettedRemittanceClaims{
		Scope: request.Scope, AuthorityID: testRemittance.ID, Reference: request.Reference,
		Currency: "INR", AmountMinor: 70000, GrossAmountMinor: 120000, FinalizedAt: testFinalized,
		Deductions: []NettingDeduction{
			{"remittance-old-203", "correction-203", 40000, testFinalized.Add(-time.Hour)},
			{"remittance-old-204", "correction-204", 10000, testFinalized.Add(-time.Hour)},
		},
	}}
}

func TestNettedDepositRequiresIndependentActualCreditAndPreservesEvidence(t *testing.T) {
	var calls atomic.Int32
	publisher := checkedHandler(t, testRemittance, nettedRemittancePath,
		func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
			reply := validNettedRemittance(request)
			if calls.Add(1) == 2 {
				reply.Receipt.Deductions[0], reply.Receipt.Deductions[1] = reply.Receipt.Deductions[1], reply.Receipt.Deductions[0]
				reply.Receipt.FinalizedAt = reply.Receipt.FinalizedAt.In(time.FixedZone("IST", 19800))
				for i := range reply.Receipt.Deductions {
					reply.Receipt.Deductions[i].FinalizedAt = reply.Receipt.Deductions[i].FinalizedAt.In(time.FixedZone("IST", 19800))
				}
			}
			signedReply(w, testRemittance.Key, proof, http.StatusOK, marshal(reply))
		})
	bank := checkedHandler(t, testBank, bankMovementPath,
		func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
			reply := validBankMovement(request)
			reply.Receipt.RemittanceReference = "remittance-net-205"
			reply.Receipt.AmountMinor = 70000
			signedReply(w, testBank.Key, proof, http.StatusOK, marshal(reply))
		})
	c := newTestClient(t, publisher, bank)
	if calls.Load() != 0 {
		t.Fatal("client construction contacted the publisher")
	}
	rLookup := Lookup{testScope, "remittance-net-205"}
	bLookup := Lookup{testScope, "credit-net-205"}
	first, err := c.ReadNettedDeposit(t.Context(), rLookup, bLookup)
	if err != nil || !first.ValidFor(rLookup, bLookup) || first.Bank.AmountMinor != 70000 ||
		first.Remittance.GrossAmountMinor != 120000 || first.Remittance.Deductions[0].AmountMinor != 40000 {
		t.Fatal("netted deposit did not preserve the gross/correction/actual cash distinction", first, err)
	}
	// Independently calculated from the documented UTF-8 prefix and fixed-order
	// canonical JSON, using Python's hashlib rather than the Go fingerprint helper.
	if first.Remittance.EvidenceSHA256 != "bad07df161eb3ad3ace3dd32c600b96d3e729cfcfff49e2d3ca653b039021c01" {
		t.Fatal("retained netting evidence format changed", first.Remittance.EvidenceSHA256)
	}
	second, err := c.ReadNettedDeposit(t.Context(), rLookup, bLookup)
	if err != nil || first.Remittance.EvidenceSHA256 != second.Remittance.EvidenceSHA256 || first.Bank.EvidenceSHA256 != second.Bank.EvidenceSHA256 {
		t.Fatal("lookup nonce, source ordering or India timezone changed retained evidence", err)
	}
	claims := second.Remittance.CanonicalClaims()
	claims.Deductions[0].AmountMinor--
	if second.Remittance.Deductions[0].AmountMinor != 40000 {
		t.Fatal("canonical claims expose the retained evidence slice")
	}
	claims.GrossAmountMinor--
	digest, err := NettedRemittanceFingerprint(claims)
	if err != nil || digest == second.Remittance.EvidenceSHA256 {
		t.Fatal("changed gross and correction source did not change evidence", err)
	}
}

func TestNettedRemittanceRejectsUnsupportedOrInconsistentFinancialClaims(t *testing.T) {
	tests := []struct {
		name   string
		change func(*wireResponse[NettedRemittanceClaims])
	}{
		{"ordinary remittance", func(v *wireResponse[NettedRemittanceClaims]) { v.Status = remittanceFinal }},
		{"separate debit", func(v *wireResponse[NettedRemittanceClaims]) { v.Status = publisherAdjustmentFinal }},
		{"unfinalized estimate", func(v *wireResponse[NettedRemittanceClaims]) { v.Status = "ESTIMATED_EARNINGS" }},
		{"other issuer", func(v *wireResponse[NettedRemittanceClaims]) { v.Receipt.AuthorityID = "other" }},
		{"other publisher", func(v *wireResponse[NettedRemittanceClaims]) { v.Receipt.Scope.PublisherID = "other" }},
		{"other account", func(v *wireResponse[NettedRemittanceClaims]) { v.Receipt.Scope.SettlementAccountID = "other" }},
		{"other tenant", func(v *wireResponse[NettedRemittanceClaims]) { v.Receipt.Scope.TenantID = "other" }},
		{"other country", func(v *wireResponse[NettedRemittanceClaims]) { v.Receipt.Scope.CountryCode = "NG" }},
		{"other currency", func(v *wireResponse[NettedRemittanceClaims]) { v.Receipt.Currency = "USD" }},
		{"other reference", func(v *wireResponse[NettedRemittanceClaims]) { v.Receipt.Reference = "other" }},
		{"no bank credit", func(v *wireResponse[NettedRemittanceClaims]) { v.Receipt.AmountMinor = 0 }},
		{"negative cash", func(v *wireResponse[NettedRemittanceClaims]) { v.Receipt.AmountMinor = -1 }},
		{"cash exceeds gross", func(v *wireResponse[NettedRemittanceClaims]) { v.Receipt.AmountMinor = 120001 }},
		{"no recovery", func(v *wireResponse[NettedRemittanceClaims]) { v.Receipt.GrossAmountMinor = 70000 }},
		{"unsafe gross", func(v *wireResponse[NettedRemittanceClaims]) { v.Receipt.GrossAmountMinor = financial.MaxSafeMinor + 1 }},
		{"overflow gross", func(v *wireResponse[NettedRemittanceClaims]) { v.Receipt.GrossAmountMinor = math.MinInt64 }},
		{"missing corrections", func(v *wireResponse[NettedRemittanceClaims]) { v.Receipt.Deductions = nil }},
		{"unexplained deduction", func(v *wireResponse[NettedRemittanceClaims]) { v.Receipt.Deductions[0].AmountMinor-- }},
		{"over recovery", func(v *wireResponse[NettedRemittanceClaims]) { v.Receipt.Deductions[0].AmountMinor++ }},
		{"negative recovery", func(v *wireResponse[NettedRemittanceClaims]) { v.Receipt.Deductions[0].AmountMinor = -1 }},
		{"overflow recovery", func(v *wireResponse[NettedRemittanceClaims]) { v.Receipt.Deductions[0].AmountMinor = math.MaxInt64 }},
		{"missing original", func(v *wireResponse[NettedRemittanceClaims]) {
			v.Receipt.Deductions[0].OriginalRemittanceReference = ""
		}},
		{"missing correction reference", func(v *wireResponse[NettedRemittanceClaims]) { v.Receipt.Deductions[0].Reference = "" }},
		{"self recovery", func(v *wireResponse[NettedRemittanceClaims]) {
			v.Receipt.Deductions[0].OriginalRemittanceReference = v.Receipt.Reference
		}},
		{"correction reuses remittance", func(v *wireResponse[NettedRemittanceClaims]) { v.Receipt.Deductions[0].Reference = v.Receipt.Reference }},
		{"correction reuses another original", func(v *wireResponse[NettedRemittanceClaims]) {
			v.Receipt.Deductions[0].Reference = v.Receipt.Deductions[1].OriginalRemittanceReference
		}},
		{"duplicate correction", func(v *wireResponse[NettedRemittanceClaims]) {
			v.Receipt.Deductions[1].Reference = v.Receipt.Deductions[0].Reference
		}},
		{"unfinalized correction", func(v *wireResponse[NettedRemittanceClaims]) { v.Receipt.Deductions[0].FinalizedAt = time.Time{} }},
		{"later correction", func(v *wireResponse[NettedRemittanceClaims]) {
			v.Receipt.Deductions[0].FinalizedAt = testFinalized.Add(time.Hour)
		}},
		{"unfinalized remittance", func(v *wireResponse[NettedRemittanceClaims]) { v.Receipt.FinalizedAt = time.Time{} }},
		{"future remittance", func(v *wireResponse[NettedRemittanceClaims]) { v.Receipt.FinalizedAt = v.ObservedAt.Add(time.Hour) }},
		{"stale lookup", func(v *wireResponse[NettedRemittanceClaims]) { v.ObservedAt = time.Now().Add(-time.Minute) }},
		{"too many corrections", func(v *wireResponse[NettedRemittanceClaims]) {
			for len(v.Receipt.Deductions) <= maxNettingDeductions {
				v.Receipt.Deductions = append(v.Receipt.Deductions, v.Receipt.Deductions[0])
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c := newTestClient(t, checkedHandler(t, testRemittance, nettedRemittancePath,
				func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
					reply := validNettedRemittance(request)
					test.change(&reply)
					signedReply(w, testRemittance.Key, proof, 200, marshal(reply))
				}), nil)
			r, err := c.ReadNettedRemittance(t.Context(), Lookup{testScope, "remittance-net-205"})
			if !errors.Is(err, ErrUnavailable) || r.Reference != "" || len(r.Deductions) != 0 {
				t.Fatal("invalid netting evidence escaped verification", r, err)
			}
		})
	}
}

func TestNettedDepositRejectsUnmatchedBankCash(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*wireResponse[bankMovementClaims])
	}{
		{"bank debit", func(v *wireResponse[bankMovementClaims]) { v.Status = bankDebitSettled }},
		{"pending credit", func(v *wireResponse[bankMovementClaims]) { v.Status = "PENDING_CREDIT" }},
		{"gross mistaken for cash", func(v *wireResponse[bankMovementClaims]) { v.Receipt.AmountMinor = 120000 }},
		{"other amount", func(v *wireResponse[bankMovementClaims]) { v.Receipt.AmountMinor-- }},
		{"other currency", func(v *wireResponse[bankMovementClaims]) { v.Receipt.Currency = "USD" }},
		{"other remittance", func(v *wireResponse[bankMovementClaims]) { v.Receipt.RemittanceReference = "other" }},
		{"other publisher authority", func(v *wireResponse[bankMovementClaims]) { v.Receipt.RemittanceAuthorityID = "other" }},
		{"other account", func(v *wireResponse[bankMovementClaims]) { v.Receipt.Scope.SettlementAccountID = "other" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := newTestClient(t,
				checkedHandler(t, testRemittance, nettedRemittancePath, func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
					signedReply(w, testRemittance.Key, proof, 200, marshal(validNettedRemittance(request)))
				}),
				checkedHandler(t, testBank, bankMovementPath, func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
					reply := validBankMovement(request)
					reply.Receipt.AmountMinor, reply.Receipt.RemittanceReference = 70000, "remittance-net-205"
					test.change(&reply)
					signedReply(w, testBank.Key, proof, 200, marshal(reply))
				}))
			d, err := c.ReadNettedDeposit(t.Context(), Lookup{testScope, "remittance-net-205"}, Lookup{testScope, "credit-net-205"})
			if !errors.Is(err, ErrUnavailable) || d.Remittance.Reference != "" || d.Bank != (BankMovement{}) {
				t.Fatal("unmatched bank evidence escaped verification", d, err)
			}
		})
	}
}

func TestNettedRemittanceTransportIsolationAndBounds(t *testing.T) {
	for _, mode := range []string{"nonce replay", "wrong path", "tampered body", "wrong key", "unknown field", "oversized"} {
		t.Run(mode, func(t *testing.T) {
			var firstProof string
			c := newTestClient(t, checkedHandler(t, testRemittance, nettedRemittancePath,
				func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
					if firstProof == "" {
						firstProof = proof
					}
					raw := marshal(validNettedRemittance(request))
					key := testRemittance.Key
					switch mode {
					case "nonce replay":
						proof = firstProof
					case "wrong path":
						proof = requestProof(endpoint{url: &url.URL{Path: remittancePath}, id: testRemittance.ID, key: key}, marshal(request))
					case "wrong key":
						key = testBank.Key
					case "unknown field":
						raw = bytes.Replace(raw, []byte(`"gross_amount_minor":120000`), []byte(`"unverified_fee_minor":1,"gross_amount_minor":120000`), 1)
					case "oversized":
						raw = append(raw, bytes.Repeat([]byte{' '}, nettingMaxBody)...)
					case "tampered body":
						w.Header().Set("Content-Type", "application/json")
						w.Header().Set(signatureHeader, responseProof(key, proof, 200, raw))
						raw = bytes.Replace(raw, []byte(`"amount_minor":70000`), []byte(`"amount_minor":70001`), 1)
						_, _ = w.Write(raw)
						return
					}
					signedReply(w, key, proof, 200, raw)
				}), nil)
			lookup := Lookup{testScope, "remittance-net-205"}
			if mode == "nonce replay" {
				if _, err := c.ReadNettedRemittance(t.Context(), lookup); err != nil {
					t.Fatal(err)
				}
			}
			if r, err := c.ReadNettedRemittance(t.Context(), lookup); !errors.Is(err, ErrUnavailable) || r.Reference != "" {
				t.Fatal("unverifiable transport evidence escaped", r, err)
			}
		})
	}
	t.Run("complete bounded correction set", func(t *testing.T) {
		c := newTestClient(t, checkedHandler(t, testRemittance, nettedRemittancePath,
			func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
				reply := validNettedRemittance(request)
				reply.Receipt.Deductions = nil
				reply.Receipt.GrossAmountMinor = reply.Receipt.AmountMinor + maxNettingDeductions
				for i := 0; i < maxNettingDeductions; i++ {
					reply.Receipt.Deductions = append(reply.Receipt.Deductions, NettingDeduction{
						OriginalRemittanceReference: fmt.Sprintf("prior-remittance-%03d", i), Reference: fmt.Sprintf("adjustment-%03d", i),
						AmountMinor: 1, FinalizedAt: testFinalized.Add(-time.Hour),
					})
				}
				raw := marshal(reply)
				if len(raw) <= maxBody || len(raw) >= nettingMaxBody {
					t.Fatal("test must cross the ordinary cash-response bound", len(raw))
				}
				signedReply(w, testRemittance.Key, proof, 200, raw)
			}), nil)
		r, err := c.ReadNettedRemittance(t.Context(), Lookup{testScope, "remittance-net-205"})
		if err != nil || len(r.Deductions) != maxNettingDeductions {
			t.Fatal("bounded correction set was truncated", len(r.Deductions), err)
		}
	})
}

func TestNettedDepositRejectsInvalidRequestsBeforeSourceAccess(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }), nil)
	r, b := Lookup{testScope, "net-1"}, Lookup{testScope, "bank-1"}
	for _, pair := range [][2]Lookup{{r, {testScope, ""}}, {{Scope{}, "net-1"}, b}, {r, {Scope{TenantID: "other", CountryCode: "IN", Provider: "ADMOB", PublisherID: "pub-123", SettlementAccountID: "settlement-alias-a"}, "bank-1"}}} {
		if _, err := c.ReadNettedDeposit(t.Context(), pair[0], pair[1]); !errors.Is(err, ErrInvalid) {
			t.Fatal(err)
		}
	}
	if _, err := c.ReadNettedDeposit(nil, r, b); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	var missing *Client
	if _, err := missing.ReadNettedDeposit(context.Background(), r, b); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	outside := testScope
	outside.CountryCode = "NG"
	if _, err := c.ReadNettedRemittance(t.Context(), Lookup{outside, "net-1"}); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Fatal("invalid request contacted the publisher")
	}
	// Overflow and maximum-safe arithmetic are checked without a remote source.
	reply := validNettedRemittance(wireRequest{Lookup: r})
	claims := reply.Receipt
	claims.GrossAmountMinor = financial.MaxSafeMinor
	claims.AmountMinor = financial.MaxSafeMinor - 1
	claims.Deductions = []NettingDeduction{{"old-1", "correction-1", 1, testFinalized}}
	net := NettedRemittance{claims, time.Now(), strings.Repeat("a", 64)}
	if !net.ValidFor(r) {
		t.Fatal("maximum safe conserved minor units rejected")
	}
}

func TestNettedDepositSourceFailuresDoNotReturnPartialCashEvidence(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var bankCalls atomic.Int32
			c := newTestClient(t, checkedHandler(t, testRemittance, nettedRemittancePath,
				func(w http.ResponseWriter, _ *http.Request, _ wireRequest, proof string) {
					signedReply(w, testRemittance.Key, proof, status, nil)
				}), http.HandlerFunc(func(http.ResponseWriter, *http.Request) { bankCalls.Add(1) }))
			want := ErrDenied
			if status == http.StatusNotFound {
				want = ErrNotFound
			}
			r, err := c.ReadNettedDeposit(t.Context(), Lookup{testScope, "net-1"}, Lookup{testScope, "bank-1"})
			if !errors.Is(err, want) || r.Remittance.Reference != "" || r.Bank != (BankMovement{}) || bankCalls.Load() != 0 {
				t.Fatal("publisher refusal reached the bank or returned partial evidence", r, err, bankCalls.Load())
			}
		})
	}
	t.Run("bank unavailable", func(t *testing.T) {
		c := newTestClient(t, checkedHandler(t, testRemittance, nettedRemittancePath,
			func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
				signedReply(w, testRemittance.Key, proof, 200, marshal(validNettedRemittance(request)))
			}), checkedHandler(t, testBank, bankMovementPath,
			func(w http.ResponseWriter, _ *http.Request, _ wireRequest, proof string) {
				signedReply(w, testBank.Key, proof, http.StatusServiceUnavailable, nil)
			}))
		r, err := c.ReadNettedDeposit(t.Context(), Lookup{testScope, "net-1"}, Lookup{testScope, "bank-1"})
		if !errors.Is(err, ErrUnavailable) || r.Remittance.Reference != "" || r.Bank != (BankMovement{}) {
			t.Fatal("unavailable bank returned partial cash evidence", r, err)
		}
	})
}
