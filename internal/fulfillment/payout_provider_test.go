package fulfillment

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/yazhsab/planext4u-backend/internal/franchisepayout"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func samplePayoutTransfer() PayoutTransfer {
	return PayoutTransfer{PayoutDestination: PayoutDestination{TenantID: "11111111-1111-4111-8111-111111111111", Country: "IN", AccountID: "22222222-2222-4222-8222-222222222222", ApplicationRole: "VENDOR", BankReference: "bankref_0123456789abcdef0123456789abcdef", VerificationID: "33333333-3333-4333-8333-333333333333", ProviderVerificationID: "hosted-bank-proof-001", DestinationReference: "beneficiary-verified-001", ExpectedHolderName: "Verified Vendor"}, PayoutID: "44444444-4444-4444-8444-444444444444", AmountMinor: 18000, Currency: "INR"}
}
func TestSettlementPayoutHTTPAuthenticatesScopeAndRejectsReplay(t *testing.T) {
	for _, mode := range []string{"valid", "unsigned", "nonce-replay", "path-replay", "amount", "role", "destination", "holder", "receipt-id", "extra-field"} {
		t.Run(mode, func(t *testing.T) {
			transfer := samplePayoutTransfer()
			secret := []byte(strings.Repeat("receipt-authentication-secret", 2))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer synthetic-payout-token" || len(r.Header.Get("X-P4U-Request-Nonce")) != 64 {
					t.Error("authenticated request headers missing")
				}
				if r.URL.Path != "/v1/settlement-payouts" {
					t.Error("unexpected bridge path", r.URL.Path)
				}
				if r.Header.Get("Idempotency-Key") != "settlement-payout:"+transfer.PayoutID {
					t.Error("unstable provider idempotency key")
				}
				receipt := PayoutReceipt{PayoutTransfer: transfer, ProviderReference: "bank-transfer-001", ReceiptID: "bank-receipt-001", Status: "SUCCEEDED", Sequence: 1, SettlementReference: "bank-settlement-001"}
				switch mode {
				case "amount":
					receipt.AmountMinor++
				case "role":
					receipt.ApplicationRole = "RIDER"
				case "destination":
					receipt.DestinationReference = "another-beneficiary"
				case "holder":
					receipt.AccountID = "55555555-5555-4555-8555-555555555555"
				case "receipt-id":
					receipt.ReceiptID = ""
				}
				body, _ := json.Marshal(receipt)
				if mode == "extra-field" {
					body = append(body[:len(body)-1], []byte(`,"operator_success":true}`)...)
				}
				nonce, path := r.Header.Get("X-P4U-Request-Nonce"), r.URL.Path
				if mode == "nonce-replay" {
					nonce = strings.Repeat("0", 64)
				}
				if mode == "path-replay" {
					path = "/v1/franchise-payouts"
				}
				if mode != "unsigned" {
					w.Header().Set("X-P4U-Receipt-Signature", franchisepayout.ReceiptSignature(secret, nonce, r.Method, path, http.StatusOK, body))
				}
				w.Header().Set("Content-Type", "application/json")
				w.Write(body)
			}))
			defer server.Close()
			base, _ := url.Parse(server.URL)
			provider, err := NewSettlementHTTPProvider(SettlementHTTPProviderConfig{BaseURL: base, Token: "synthetic-payout-token", HMACSecret: secret, Timeout: time.Second, Development: true})
			if err != nil {
				t.Fatal(err)
			}
			receipt, err := provider.Submit(context.Background(), transfer)
			if mode == "valid" {
				if err != nil || receipt.Status != "SUCCEEDED" {
					t.Fatal(receipt, err)
				}
			} else if err == nil {
				t.Fatal("invalid authenticated outcome accepted", mode, receipt)
			}
		})
	}
}
func TestSettlementPayoutReceiptValidationNeverTreatsPendingAsPaid(t *testing.T) {
	transfer := samplePayoutTransfer()
	pending := PayoutReceipt{PayoutTransfer: transfer, ProviderReference: "provider-transfer-001", ReceiptID: "provider-receipt-001", Status: "PENDING", Sequence: 1}
	if err := validatePayoutReceipt(transfer, pending); err != nil || payoutReceiptState(pending.Status) == PayoutPaid {
		t.Fatal("pending became cash", err)
	}
	pending.SettlementReference = "invented-final-reference"
	if !errors.Is(validatePayoutReceipt(transfer, pending), ErrPayoutAuthority) {
		t.Fatal("pending carried final cash proof")
	}
	missing := PayoutReceipt{PayoutTransfer: transfer, Status: "NOT_FOUND"}
	if err := validatePayoutReceipt(transfer, missing); err != nil {
		t.Fatal(err)
	}
	missing.ProviderReference = "unknown-transfer"
	if !errors.Is(validatePayoutReceipt(transfer, missing), ErrPayoutAuthority) {
		t.Fatal("inconsistent missing transfer accepted")
	}
	transfer.AmountMinor = 9007199254740992
	if validPayoutTransfer(transfer) {
		t.Fatal("unsafe money reached the provider")
	}
}
