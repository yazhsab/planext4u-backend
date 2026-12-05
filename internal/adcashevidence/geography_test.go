package adcashevidence

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

var testGeography = AuthorityConfig{ID: "geographic-revenue", Key: bytes.Repeat([]byte{0xc3}, 32)}

func validGeographic(request wireRequest) wireResponse[GeographicClaims] {
	return wireResponse[GeographicClaims]{Status: geographyFinal, ObservedAt: time.Now(), Receipt: GeographicClaims{
		Scope: request.Scope, AuthorityID: testGeography.ID, Reference: request.Reference,
		Basis: geographyBasis, BasisReference: "geographic-ledger-2026-10", Currency: "INR",
		Original:       CashSource{testRemittance.ID, "remittance-204", testBank.ID, "bank-credit-204", 1000},
		Adjustments:    []CashSource{{testRemittance.ID, "adjustment-1", testBank.ID, "debit-1", 100}},
		NetAmountMinor: 900, Lines: []GeographicLine{{"600001", 500}, {"600002", 400}}, FinalizedAt: testSettled.Add(time.Hour),
	}}
}

func geographyClient(t *testing.T, handle func(http.ResponseWriter, *http.Request, wireRequest, string)) *GeographyClient {
	t.Helper()
	server := httptest.NewServer(checkedHandler(t, testGeography, geographyPath, handle))
	t.Cleanup(server.Close)
	geo, r, b := testGeography, testRemittance, testBank
	geo.BaseURL, r.BaseURL, b.BaseURL = server.URL, "https://publisher.example", "https://bank.example"
	c, err := NewGeographyClient(geo, r, b, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.CloseIdleConnections)
	return c
}

func TestGeographicEvidenceConservesNetCashAndCanonicalizesOrder(t *testing.T) {
	var calls int
	c := geographyClient(t, func(w http.ResponseWriter, r *http.Request, request wireRequest, proof string) {
		reply := validGeographic(request)
		calls++
		if calls == 2 {
			reply.Receipt.Lines[0], reply.Receipt.Lines[1] = reply.Receipt.Lines[1], reply.Receipt.Lines[0]
			reply.Receipt.FinalizedAt = reply.Receipt.FinalizedAt.In(time.FixedZone("IST", 19800))
		}
		signedReply(w, testGeography.Key, proof, 200, marshal(reply))
	})
	if calls != 0 {
		t.Fatal("constructor contacted source")
	}
	lookup := Lookup{Scope: testScope, Reference: "geographic-allocation-1"}
	first, err := c.ReadGeographicAllocation(context.Background(), lookup)
	if err != nil || !first.ValidFor(lookup) {
		t.Fatal(first, err)
	}
	second, err := c.ReadGeographicAllocation(context.Background(), lookup)
	if err != nil || first.EvidenceSHA256 != second.EvidenceSHA256 {
		t.Fatal("source order or timezone changed semantic evidence", err)
	}
	if first.NetAmountMinor != 900 || first.Lines[0].PostalCode != "600001" {
		t.Fatal(first)
	}
}

func TestGeographicEvidenceRejectsInvalidFinancialAndSourceClaims(t *testing.T) {
	tests := map[string]func(*GeographicClaims){
		"estimate":        func(v *GeographicClaims) { v.Basis = "ESTIMATED_EARNINGS" },
		"diagnostics":     func(v *GeographicClaims) { v.Basis = "MOBILE_DIAGNOSTICS" },
		"wrong scope":     func(v *GeographicClaims) { v.Scope.CountryCode = "NG" },
		"wrong reference": func(v *GeographicClaims) { v.Reference = "other" },
		"wrong authority": func(v *GeographicClaims) { v.AuthorityID = "other" },
		"cash authority substitution": func(v *GeographicClaims) {
			v.Original.BankAuthorityID = "other"
			v.Adjustments[0].BankAuthorityID = "other"
		},
		"currency":                  func(v *GeographicClaims) { v.Currency = "inr" },
		"negative line":             func(v *GeographicClaims) { v.Lines[0].AmountMinor = -1 },
		"over allocated":            func(v *GeographicClaims) { v.Lines[0].AmountMinor = 501 },
		"under allocated":           func(v *GeographicClaims) { v.Lines[0].AmountMinor = 499 },
		"duplicate postal":          func(v *GeographicClaims) { v.Lines[1].PostalCode = v.Lines[0].PostalCode },
		"invalid postal":            func(v *GeographicClaims) { v.Lines[0].PostalCode = "../private" },
		"missing lines":             func(v *GeographicClaims) { v.Lines = nil },
		"unknown basis":             func(v *GeographicClaims) { v.BasisReference = "" },
		"cash net mismatch":         func(v *GeographicClaims) { v.NetAmountMinor = 1000 },
		"debit exceeds original":    func(v *GeographicClaims) { v.Adjustments[0].AmountMinor = 1001 },
		"original reference reused": func(v *GeographicClaims) { v.Adjustments[0].BankMovementReference = v.Original.BankMovementReference },
		"duplicate debit": func(v *GeographicClaims) {
			v.Adjustments = append(v.Adjustments, v.Adjustments[0])
			v.NetAmountMinor = 800
			v.Lines[1].AmountMinor = 300
		},
		"future finalized": func(v *GeographicClaims) { v.FinalizedAt = time.Now().Add(time.Hour) },
		"unsafe amount":    func(v *GeographicClaims) { v.Original.AmountMinor = 9007199254740992 },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			c := geographyClient(t, func(w http.ResponseWriter, r *http.Request, request wireRequest, proof string) {
				reply := validGeographic(request)
				mutate(&reply.Receipt)
				signedReply(w, testGeography.Key, proof, 200, marshal(reply))
			})
			if _, err := c.ReadGeographicAllocation(context.Background(), Lookup{testScope, "geographic-allocation-1"}); !errors.Is(err, ErrUnavailable) {
				t.Fatal("accepted invalid source", err)
			}
		})
	}
}

func TestGeographicEvidenceRequiresIndependentConfiguredSources(t *testing.T) {
	geo, r, b := testGeography, testRemittance, testBank
	geo.BaseURL, r.BaseURL, b.BaseURL = "https://geography.example", "https://publisher.example", "https://bank.example"
	if c, err := NewGeographyClient(geo, r, b, false); err != nil {
		t.Fatal(err)
	} else {
		c.CloseIdleConnections()
	}
	for name, mutate := range map[string]func(*AuthorityConfig){
		"same publisher id":                  func(g *AuthorityConfig) { g.ID = r.ID },
		"same bank key":                      func(g *AuthorityConfig) { g.Key = b.Key },
		"HMAC equivalent key":                func(g *AuthorityConfig) { g.Key = append(bytes.Clone(b.Key), 0) },
		"same publisher host different port": func(g *AuthorityConfig) { g.BaseURL = "https://publisher.example:8443" },
		"trailing dot host":                  func(g *AuthorityConfig) { g.BaseURL = "https://BANK.EXAMPLE." },
		"insecure remote":                    func(g *AuthorityConfig) { g.BaseURL = "http://geography.example" },
	} {
		t.Run(name, func(t *testing.T) {
			g := geo
			mutate(&g)
			if c, err := NewGeographyClient(g, r, b, false); c != nil || !errors.Is(err, ErrInvalid) {
				t.Fatal("accepted dependent source", err)
			}
		})
	}
}

func TestGeographicEvidenceFailsClosedOnStaleAndUnauthenticatedReplies(t *testing.T) {
	for _, kind := range []string{"stale", "bad signature", "duplicate signature", "unknown field", "wrong status", "oversized", "replayed nonce", "redirect"} {
		t.Run(kind, func(t *testing.T) {
			var captured string
			c := geographyClient(t, func(w http.ResponseWriter, r *http.Request, request wireRequest, proof string) {
				reply := validGeographic(request)
				if kind == "stale" {
					reply.ObservedAt = time.Now().Add(-time.Minute)
				}
				if kind == "wrong status" {
					reply.Status = "ESTIMATE"
				}
				raw := marshal(reply)
				if kind == "unknown field" {
					raw = append(raw[:len(raw)-1], []byte(`,"unexpected":true}`)...)
				}
				if kind == "oversized" {
					raw = bytes.Repeat([]byte(" "), geographyMaxBody+1)
				}
				w.Header().Set("Content-Type", "application/json")
				signed := responseProof(testGeography.Key, proof, 200, raw)
				if kind == "bad signature" {
					signed = strings.Repeat("0", 64)
				}
				if kind == "replayed nonce" {
					if captured == "" {
						captured = signed
					} else {
						signed = captured
					}
				}
				w.Header().Set(signatureHeader, signed)
				if kind == "duplicate signature" {
					w.Header().Add(signatureHeader, signed)
				}
				if kind == "redirect" {
					w.Header().Set("Location", "https://untrusted.example")
					w.WriteHeader(302)
					return
				}
				_, _ = w.Write(raw)
			})
			lookup := Lookup{testScope, "geographic-allocation-1"}
			if kind == "replayed nonce" {
				if _, err := c.ReadGeographicAllocation(context.Background(), lookup); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := c.ReadGeographicAllocation(context.Background(), lookup); !errors.Is(err, ErrUnavailable) {
				t.Fatal("accepted unverifiable reply", err)
			}
		})
	}
}

func TestGeographicEvidenceFullyDebitedReceiptKeepsZeroPostalTrace(t *testing.T) {
	c := geographyClient(t, func(w http.ResponseWriter, r *http.Request, request wireRequest, proof string) {
		reply := validGeographic(request)
		reply.Receipt.Adjustments[0].AmountMinor = 1000
		reply.Receipt.NetAmountMinor = 0
		reply.Receipt.Lines = []GeographicLine{{"600001", 0}}
		signedReply(w, testGeography.Key, proof, 200, marshal(reply))
	})
	if _, err := c.ReadGeographicAllocation(context.Background(), Lookup{testScope, "geographic-allocation-1"}); err != nil {
		t.Fatal(err)
	}
}

func TestGeographicEvidenceNationalAllocationIsNotTruncated(t *testing.T) {
	const count = 20000
	c := geographyClient(t, func(w http.ResponseWriter, r *http.Request, request wireRequest, proof string) {
		reply := validGeographic(request)
		reply.Receipt.Original.AmountMinor = count
		reply.Receipt.Adjustments = nil
		reply.Receipt.NetAmountMinor = count
		reply.Receipt.Lines = make([]GeographicLine, count)
		for i := range reply.Receipt.Lines {
			reply.Receipt.Lines[i] = GeographicLine{PostalCode: strconv.Itoa(100000 + i), AmountMinor: 1}
		}
		signedReply(w, testGeography.Key, proof, 200, marshal(reply))
	})
	result, err := c.ReadGeographicAllocation(context.Background(), Lookup{testScope, "national-geography"})
	if err != nil || len(result.Lines) != count || result.NetAmountMinor != count || result.Lines[count-1].PostalCode != "119999" {
		t.Fatal("national allocation was truncated", len(result.Lines), err)
	}
}

func TestGeographicEvidenceBoundsConcurrentProofMemoryAndCancelsWaiters(t *testing.T) {
	entered := make(chan struct{}, 3)
	release := make(chan struct{})
	c := geographyClient(t, func(w http.ResponseWriter, r *http.Request, request wireRequest, proof string) {
		entered <- struct{}{}
		<-release
		signedReply(w, testGeography.Key, proof, 200, marshal(validGeographic(request)))
	})
	defer close(release)
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := c.ReadGeographicAllocation(context.Background(), Lookup{testScope, "bounded-geography"})
			results <- err
		}()
	}
	for range 2 {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("two lookups did not start")
		}
	}
	wait, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := c.ReadGeographicAllocation(wait, Lookup{testScope, "bounded-geography"}); !errors.Is(err, ErrUnavailable) {
		t.Fatal("waiting lookup did not honor cancellation", err)
	}
	select {
	case <-entered:
		t.Fatal("third proof bypassed memory bound")
	default:
	}
	release <- struct{}{}
	release <- struct{}{}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
}
