package adcashevidence

import (
	"errors"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

func validPublisherAdjustment(request wireRequest) wireResponse[publisherAdjustmentClaims] {
	remittance := validRemittance(request)
	remittance.Receipt.AmountMinor = 3200
	return wireResponse[publisherAdjustmentClaims]{
		Status: publisherAdjustmentFinal, ObservedAt: remittance.ObservedAt,
		Receipt: publisherAdjustmentClaims{
			remittanceClaims: remittance.Receipt, OriginalRemittanceReference: "remittance-204",
		},
	}
}

func validBankDebit(request wireRequest) wireResponse[bankDebitClaims] {
	movement := validBankMovement(request)
	movement.Receipt.AmountMinor = 3200
	movement.Receipt.RemittanceReference = "adjustment-205"
	return wireResponse[bankDebitClaims]{
		Status: bankDebitSettled, ObservedAt: movement.ObservedAt,
		Receipt: bankDebitClaims{
			bankMovementClaims: movement.Receipt, OriginalBankMovementReference: "credit-503",
		},
	}
}

func TestReadAdvertisingCashAdjustmentAndPreserveOriginalDigestVectors(t *testing.T) {
	publisher, bank := http.NewServeMux(), http.NewServeMux()
	publisher.Handle(remittancePath, checkedHandler(t, testRemittance, remittancePath,
		func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
			signedReply(w, testRemittance.Key, proof, http.StatusOK, marshal(validRemittance(request)))
		}))
	bank.Handle(bankMovementPath, checkedHandler(t, testBank, bankMovementPath,
		func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
			signedReply(w, testBank.Key, proof, http.StatusOK, marshal(validBankMovement(request)))
		}))
	var publisherReads, bankReads atomic.Int32
	publisher.Handle(publisherAdjustmentPath, checkedHandler(t, testRemittance, publisherAdjustmentPath,
		func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
			reply := validPublisherAdjustment(request)
			switch publisherReads.Add(1) {
			case 2:
				reply.Receipt.FinalizedAt = testFinalized.In(time.FixedZone("IST", 5*60*60+30*60))
			case 3:
				reply.Receipt.OriginalRemittanceReference = "remittance-206"
			}
			signedReply(w, testRemittance.Key, proof, http.StatusOK, marshal(reply))
		}))
	bank.Handle(bankDebitPath, checkedHandler(t, testBank, bankDebitPath,
		func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
			reply := validBankDebit(request)
			switch bankReads.Add(1) {
			case 2:
				reply.Receipt.SettledAt = testSettled.In(time.FixedZone("IST", 5*60*60+30*60))
			case 3:
				reply.Receipt.OriginalBankMovementReference = "credit-505"
			}
			signedReply(w, testBank.Key, proof, http.StatusOK, marshal(reply))
		}))
	c := newTestClient(t, publisher, bank)
	publisherLookup := Lookup{Scope: testScope, Reference: "adjustment-205"}
	bankLookup := Lookup{Scope: testScope, Reference: "debit-504"}
	adjustment, err := c.ReadPublisherAdjustment(t.Context(), publisherLookup)
	if err != nil || !adjustment.ValidFor(publisherLookup) || adjustment.OriginalRemittanceReference != "remittance-204" ||
		adjustment.AmountMinor != 3200 || adjustment.EvidenceSHA256 != "1415278c41cbf262cadab34f953d0b1942f79791c5e93521e1e2637d5aaafb33" {
		t.Fatalf("publisher adjustment does not match the authenticated fixture: %+v, %v", adjustment, err)
	}
	debit, err := c.ReadBankDebit(t.Context(), bankLookup)
	if err != nil || !debit.ValidFor(bankLookup) || debit.OriginalBankMovementReference != "credit-503" ||
		debit.RemittanceAuthorityID != adjustment.AuthorityID || debit.RemittanceReference != adjustment.Reference ||
		debit.AmountMinor != adjustment.AmountMinor || debit.EvidenceSHA256 != "b31f55e7b7f9241c447d3a0d52d1ce9f39e1310a21e6dd0627e957a243b6a4b1" {
		t.Fatalf("bank debit does not match the authenticated fixture: %+v, %v", debit, err)
	}
	for _, changedOriginal := range []bool{false, true} {
		publisherAgain, pubErr := c.ReadPublisherAdjustment(t.Context(), publisherLookup)
		bankAgain, bankErr := c.ReadBankDebit(t.Context(), bankLookup)
		if pubErr != nil || bankErr != nil || publisherAgain.FinalizedAt != testFinalized || bankAgain.SettledAt != testSettled ||
			(publisherAgain.EvidenceSHA256 != adjustment.EvidenceSHA256) != changedOriginal ||
			(bankAgain.EvidenceSHA256 != debit.EvidenceSHA256) != changedOriginal {
			t.Fatalf("receipt fingerprint did not distinguish the original link from lookup timing: %v, %v", pubErr, bankErr)
		}
	}
	remittance, err := c.ReadRemittance(t.Context(), Lookup{Scope: testScope, Reference: "remittance-204"})
	if err != nil || remittance.EvidenceSHA256 != "768d1dea32507fc48bb778a7acdf95adc0f5f650548ab4977841c98257a52f5f" {
		t.Fatalf("existing remittance digest changed: %q, %v", remittance.EvidenceSHA256, err)
	}
	movement, err := c.ReadBankMovement(t.Context(), Lookup{Scope: testScope, Reference: "credit-503"})
	if err != nil || movement.EvidenceSHA256 != "63a32099cf558dd8415d5608fd99a57072b1135383bf52dce761a86df8102e7b" {
		t.Fatalf("existing credit digest changed: %q, %v", movement.EvidenceSHA256, err)
	}
}

func TestRejectsUnverifiedCashAdjustments(t *testing.T) {
	t.Run("publisher", func(t *testing.T) {
		for _, test := range []struct {
			name   string
			change func(*wireResponse[publisherAdjustmentClaims])
		}{
			{"earnings correction", func(r *wireResponse[publisherAdjustmentClaims]) { r.Status = "FINALIZED_EARNINGS" }},
			{"ordinary payment", func(r *wireResponse[publisherAdjustmentClaims]) { r.Status = remittanceFinal }},
			{"negative magnitude", func(r *wireResponse[publisherAdjustmentClaims]) { r.Receipt.AmountMinor = -1 }},
			{"self reference", func(r *wireResponse[publisherAdjustmentClaims]) {
				r.Receipt.OriginalRemittanceReference = r.Receipt.Reference
			}},
			{"missing original", func(r *wireResponse[publisherAdjustmentClaims]) { r.Receipt.OriginalRemittanceReference = "" }},
			{"wrong scope", func(r *wireResponse[publisherAdjustmentClaims]) { r.Receipt.Scope.PublisherID = "pub-456" }},
		} {
			t.Run(test.name, func(t *testing.T) {
				c := newTestClient(t, checkedHandler(t, testRemittance, publisherAdjustmentPath,
					func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
						reply := validPublisherAdjustment(request)
						test.change(&reply)
						signedReply(w, testRemittance.Key, proof, http.StatusOK, marshal(reply))
					}), nil)
				lookup := Lookup{Scope: testScope, Reference: "adjustment-205"}
				if adjustment, err := c.ReadPublisherAdjustment(t.Context(), lookup); adjustment != (PublisherAdjustment{}) || !errors.Is(err, ErrUnavailable) {
					t.Fatalf("unverifiable adjustment returned %+v, %v", adjustment, err)
				}
			})
		}
	})
	t.Run("bank", func(t *testing.T) {
		for _, test := range []struct {
			name   string
			change func(*wireResponse[bankDebitClaims])
		}{
			{"pending debit", func(r *wireResponse[bankDebitClaims]) { r.Status = "PENDING_DEBIT" }},
			{"incoming credit", func(r *wireResponse[bankDebitClaims]) { r.Status = bankCredit }},
			{"self reference", func(r *wireResponse[bankDebitClaims]) { r.Receipt.OriginalBankMovementReference = r.Receipt.Reference }},
			{"missing original", func(r *wireResponse[bankDebitClaims]) { r.Receipt.OriginalBankMovementReference = "" }},
			{"wrong adjustment authority", func(r *wireResponse[bankDebitClaims]) { r.Receipt.RemittanceAuthorityID = "other-publisher" }},
			{"missing adjustment link", func(r *wireResponse[bankDebitClaims]) { r.Receipt.RemittanceReference = "" }},
			{"stale observation", func(r *wireResponse[bankDebitClaims]) { r.ObservedAt = time.Now().Add(-time.Minute) }},
		} {
			t.Run(test.name, func(t *testing.T) {
				c := newTestClient(t, nil, checkedHandler(t, testBank, bankDebitPath,
					func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
						reply := validBankDebit(request)
						test.change(&reply)
						signedReply(w, testBank.Key, proof, http.StatusOK, marshal(reply))
					}))
				lookup := Lookup{Scope: testScope, Reference: "debit-504"}
				if debit, err := c.ReadBankDebit(t.Context(), lookup); debit != (BankDebit{}) || !errors.Is(err, ErrUnavailable) {
					t.Fatalf("unverifiable debit returned %+v, %v", debit, err)
				}
			})
		}
	})
}

func TestAdjustmentResponsesBindNonceAndPath(t *testing.T) {
	c := newTestClient(t, nil, checkedHandler(t, testBank, bankDebitPath,
		func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
			// The old endpoint must not authorize this response even with the
			// exact same request bytes, nonce and bank authority.
			creditAuthority := endpoint{url: &url.URL{Path: bankMovementPath}, id: testBank.ID, key: testBank.Key}
			oldProof := requestProof(creditAuthority, marshal(request))
			if proof == oldProof {
				t.Error("new bank path shares its request signature with the credit path")
			}
			signedReply(w, testBank.Key, oldProof, http.StatusOK, marshal(validBankDebit(request)))
		}))
	lookup := Lookup{Scope: testScope, Reference: "debit-504"}
	if debit, err := c.ReadBankDebit(t.Context(), lookup); debit != (BankDebit{}) || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("cross-path response returned %+v, %v", debit, err)
	}

	var captured atomic.Pointer[string]
	publisher := newTestClient(t, checkedHandler(t, testRemittance, publisherAdjustmentPath,
		func(w http.ResponseWriter, _ *http.Request, request wireRequest, proof string) {
			captured.CompareAndSwap(nil, &proof)
			signedReply(w, testRemittance.Key, *captured.Load(), http.StatusOK, marshal(validPublisherAdjustment(request)))
		}), nil)
	lookup.Reference = "adjustment-205"
	if _, err := publisher.ReadPublisherAdjustment(t.Context(), lookup); err != nil {
		t.Fatal(err)
	}
	if adjustment, err := publisher.ReadPublisherAdjustment(t.Context(), lookup); adjustment != (PublisherAdjustment{}) || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("replayed response returned %+v, %v", adjustment, err)
	}
}
