package franchisepayout

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func testTransfer() Transfer {
	return Transfer{Destination: Destination{TenantID: "a2b4ad1e-dcc7-4e4d-a13f-783e295c6ba8", Country: "IN", HolderID: "d9d52928-61cb-4ec6-bcc0-1d5e3a9e81e4", BankReference: "bankref_00112233445566778899aabbccddeeff", VerificationID: "c1ee0755-5d93-4c63-bca4-4da1eaed1a1c", ProviderVerificationID: "bank-verified-001", DestinationReference: "beneficiary-001", ExpectedHolderName: "Demo Holder"}, PayoutID: "f37ade5f-6ae5-42d0-9e7e-853b58cb2d59", AmountMinor: 175000, Currency: "INR"}
}
func testReceipt(t Transfer, status string, seq int64) Receipt {
	r := Receipt{Transfer: t, Status: status, Sequence: seq}
	if status != "NOT_FOUND" {
		r.ProviderReference = "transfer-provider-001"
		r.ReceiptID = "receipt-provider-001"
	}
	if status == "SUCCEEDED" {
		r.SettlementReference = "bank-settlement-001"
	}
	return r
}
func testProvider(t *testing.T, handler http.HandlerFunc) *HTTPProvider {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	base, _ := url.Parse(server.URL)
	p, err := NewHTTPProvider(HTTPProviderConfig{BaseURL: base, Token: strings.Repeat("t", 32), HMACSecret: []byte(strings.Repeat("s", 32)), Timeout: time.Second, Development: true})
	if err != nil {
		t.Fatal(err)
	}
	return p
}
func signed(w http.ResponseWriter, r *http.Request, value any) {
	raw, _ := json.Marshal(value)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-P4U-Receipt-Signature", ReceiptSignature([]byte(strings.Repeat("s", 32)), r.Header.Get("X-P4U-Request-Nonce"), r.Method, r.URL.Path, 200, raw))
	_, _ = w.Write(raw)
}

func TestHTTPProviderVerifiesDestinationStatusAndStableSubmission(t *testing.T) {
	transfer := testTransfer()
	var mu sync.Mutex
	seen := map[string]bool{}
	calls := 0
	provider := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if r.Header.Get("Authorization") != "Bearer "+strings.Repeat("t", 32) {
			t.Error("missing protected provider credential")
		}
		nonce := r.Header.Get("X-P4U-Request-Nonce")
		if len(nonce) != 64 || seen[nonce] {
			t.Error("nonce not unpredictable per request")
		}
		seen[nonce] = true
		switch r.URL.Path {
		case "/v1/franchise-payout-destinations/verify":
			var d Destination
			if json.NewDecoder(r.Body).Decode(&d) != nil || d != transfer.Destination {
				t.Error("destination changed")
			}
			signed(w, r, DestinationProof{Destination: d, Verified: true, NameMatched: true, HolderName: "Demo Holder"})
		case "/v1/franchise-payouts/lookup":
			signed(w, r, testReceipt(transfer, "NOT_FOUND", 0))
		case "/v1/franchise-payouts":
			if r.Header.Get("Idempotency-Key") != "franchise-payout:"+transfer.PayoutID {
				t.Error("unstable payout idempotency key")
			}
			signed(w, r, testReceipt(transfer, "SUCCEEDED", 1))
		default:
			t.Error("unexpected endpoint")
			w.WriteHeader(404)
		}
	})
	if p, err := provider.VerifyDestination(context.Background(), transfer.Destination); err != nil || !p.Verified {
		t.Fatal(p, err)
	}
	if r, err := provider.Status(context.Background(), transfer); err != nil || r.Status != "NOT_FOUND" {
		t.Fatal(r, err)
	}
	if r, err := provider.Submit(context.Background(), transfer); err != nil || r.Status != "SUCCEEDED" {
		t.Fatal(r, err)
	}
	if calls != 3 {
		t.Fatal(calls)
	}
}

func TestHTTPProviderRejectsUnauthenticatedAndMismatchedReceipts(t *testing.T) {
	transfer := testTransfer()
	for _, kind := range []string{"missing-signature", "wrong-secret", "wrong-nonce", "wrong-method", "wrong-path", "wrong-status", "changed-body", "unknown-field", "extra-document", "oversized", "wrong-content-type", "wrong-holder", "wrong-amount", "wrong-destination", "wrong-verification", "wrong-country", "bad-state", "unconfirmed-success"} {
		t.Run(kind, func(t *testing.T) {
			provider := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
				receipt := testReceipt(transfer, "SUCCEEDED", 1)
				switch kind {
				case "wrong-holder":
					receipt.HolderID = "0bef8c32-5aca-4e23-b631-1c5b38bbec57"
				case "wrong-amount":
					receipt.AmountMinor++
				case "wrong-destination":
					receipt.DestinationReference = "different-destination"
				case "wrong-verification":
					receipt.VerificationID = "0bef8c32-5aca-4e23-b631-1c5b38bbec57"
				case "wrong-country":
					receipt.Country = "NG"
				case "bad-state":
					receipt.Status = "PAID"
				case "unconfirmed-success":
					receipt.SettlementReference = ""
				}
				raw, _ := json.Marshal(receipt)
				switch kind {
				case "unknown-field":
					raw = append(raw[:len(raw)-1], []byte(`,"success":true}`)...)
				case "extra-document":
					raw = append(raw, []byte(`{}`)...)
				case "oversized":
					raw = []byte(strings.Repeat("x", 65537))
				}
				nonce, method, path, status, secret := r.Header.Get("X-P4U-Request-Nonce"), r.Method, r.URL.Path, 200, []byte(strings.Repeat("s", 32))
				switch kind {
				case "wrong-secret":
					secret = []byte(strings.Repeat("x", 32))
				case "wrong-nonce":
					nonce = "replayed-nonce"
				case "wrong-method":
					method = http.MethodGet
				case "wrong-path":
					path = "/v1/other"
				case "wrong-status":
					status = 201
				}
				w.Header().Set("Content-Type", "application/json")
				if kind == "wrong-content-type" {
					w.Header().Set("Content-Type", "text/html")
				}
				if kind != "missing-signature" {
					w.Header().Set("X-P4U-Receipt-Signature", ReceiptSignature(secret, nonce, method, path, status, raw))
				}
				if kind == "changed-body" {
					raw = append(raw, ' ')
				}
				_, _ = w.Write(raw)
			})
			if _, err := provider.Submit(context.Background(), transfer); !errors.Is(err, ErrUnverified) {
				t.Fatalf("%s accepted or wrong error: %v", kind, err)
			}
		})
	}
}

func TestHTTPProviderRejectsRedirectsFailuresEntropyAndInvalidConfiguration(t *testing.T) {
	for _, status := range []int{302, 401, 500} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			p := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", "https://example.invalid/collect")
				w.WriteHeader(status)
			})
			if _, err := p.Status(context.Background(), testTransfer()); !errors.Is(err, ErrUnavailable) {
				t.Fatal(err)
			}
		})
	}
	p := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("request must not leave process on entropy failure")
	})
	p.random = func([]byte) (int, error) { return 0, errors.New("entropy failed") }
	if _, err := p.Status(context.Background(), testTransfer()); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	base, _ := url.Parse("https://bridge.example.invalid")
	valid := HTTPProviderConfig{BaseURL: base, Token: strings.Repeat("t", 32), HMACSecret: []byte(strings.Repeat("s", 32)), Timeout: time.Second}
	for _, modify := range []func(*HTTPProviderConfig){func(c *HTTPProviderConfig) { c.BaseURL = nil }, func(c *HTTPProviderConfig) {
		b, _ := url.Parse("http://bridge.example.invalid")
		c.BaseURL = b
		c.Development = true
	}, func(c *HTTPProviderConfig) { c.Token = "bad\r\nvalue" }, func(c *HTTPProviderConfig) { c.HMACSecret = []byte("short") }, func(c *HTTPProviderConfig) { c.Timeout = 16 * time.Second }, func(c *HTTPProviderConfig) {
		b, _ := url.Parse("https://user:pass@bridge.example.invalid")
		c.BaseURL = b
	}, func(c *HTTPProviderConfig) { b, _ := url.Parse("https://bridge.example.invalid/path"); c.BaseURL = b }} {
		config := valid
		modify(&config)
		if _, err := NewHTTPProvider(config); !errors.Is(err, ErrInvalid) {
			t.Fatal("unsafe provider configuration accepted", err)
		}
	}
}

func TestHTTPProviderRejectsInvalidMoneyBeforeNetworkAndSupportsUnicodeHolderNames(t *testing.T) {
	transfer := testTransfer()
	provider := testProvider(t, func(w http.ResponseWriter, r *http.Request) {
		var input Transfer
		if json.NewDecoder(r.Body).Decode(&input) != nil {
			t.Error("malformed transfer")
		}
		signed(w, r, testReceipt(input, "SUCCEEDED", 1))
	})
	for _, change := range []func(*Transfer){func(v *Transfer) { v.AmountMinor = 0 }, func(v *Transfer) { v.AmountMinor = -1 }, func(v *Transfer) { v.AmountMinor = 9007199254740992 }, func(v *Transfer) { v.Currency = "inr" }, func(v *Transfer) { v.Currency = "IN" }, func(v *Transfer) { v.HolderID = "other-holder" }, func(v *Transfer) { v.BankReference = "unverified-bank" }} {
		bad := transfer
		change(&bad)
		if _, err := provider.Submit(context.Background(), bad); !errors.Is(err, ErrInvalid) {
			t.Fatal("invalid money or identity reached provider", err)
		}
	}
	transfer.ExpectedHolderName = strings.Repeat("ழ", 60)
	if _, err := provider.Submit(context.Background(), transfer); err != nil {
		t.Fatal("valid localized holder name rejected by byte count", err)
	}
}
