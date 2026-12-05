package payment

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func syntheticCashRequest() ProviderRefundRequest {
	return ProviderRefundRequest{TenantID: "10000000-0000-4000-8000-000000000001", Country: "IN", CustomerID: "20000000-0000-4000-8000-000000000001", PaymentID: "30000000-0000-4000-8000-000000000001", AllocationID: "return-40000000-0000-4000-8000-000000000001", OrderReference: "checkout-cash-synthetic-001", Amount: Money{AmountMinor: 300, Currency: "INR"}, Reason: "Returned goods inspected"}
}

func TestCashRefundHTTPBridgeBindsCanonicalScopeAndActualReceipt(t *testing.T) {
	input := syntheticCashRequest()
	var mode atomic.Value
	mode.Store("valid")
	var calls atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		if request.Method != "POST" || request.URL.Path != "/v1/cash-refunds" || request.Header.Get("Authorization") != "Bearer synthetic-cash-bridge-token-001" || request.Header.Get("Idempotency-Key") != input.AllocationID {
			t.Error("cash bridge lost method/path or protected scoped command headers")
		}
		var wire cashRefundWire
		if json.NewDecoder(request.Body).Decode(&wire) != nil || wire.TenantID != input.TenantID || wire.Country != input.Country || wire.CustomerID != input.CustomerID || wire.PaymentID != input.PaymentID || wire.AllocationID != input.AllocationID || wire.OrderReference != input.OrderReference || wire.Amount != input.Amount || wire.Reason != input.Reason {
			t.Error("cash bridge changed immutable recipient/payment scope")
		}
		selected := mode.Load().(string)
		if selected == "redirect" {
			http.Redirect(writer, request, "https://unrelated.example/cash-refund", http.StatusTemporaryRedirect)
			return
		}
		if selected == "outage" {
			writer.WriteHeader(503)
			return
		}
		if selected == "oversized" {
			_, _ = writer.Write([]byte(strings.Repeat("x", 16*1024+1)))
			return
		}
		response := map[string]any{"tenant_id": input.TenantID, "country": input.Country, "customer_id": input.CustomerID, "payment_id": input.PaymentID, "allocation_id": input.AllocationID, "order_reference": input.OrderReference, "amount": input.Amount, "provider_refund_reference": "synthetic_cash_receipt_001", "status": StatusRefundSubmitted}
		switch selected {
		case "tenant":
			response["tenant_id"] = "another-tenant"
		case "country":
			response["country"] = "NG"
		case "customer":
			response["customer_id"] = "another-customer"
		case "payment":
			response["payment_id"] = "another-payment"
		case "allocation":
			response["allocation_id"] = "another-return"
		case "order":
			response["order_reference"] = "another-checkout"
		case "amount":
			response["amount"] = Money{AmountMinor: 301, Currency: "INR"}
		case "currency":
			response["amount"] = Money{AmountMinor: 300, Currency: "NGN"}
		case "receipt":
			response["provider_refund_reference"] = ""
		case "status":
			response["status"] = StatusCaptured
		case "bank":
			response["account_number"] = "must-never-cross-domain"
		case "refunded":
			response["status"] = StatusRefunded
		}
		writer.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(writer).Encode(response)
	}))
	defer server.Close()
	provider, err := NewHTTPCashRefundProvider(server.URL, server.Client(), "synthetic-cash-bridge-token-001")
	if err != nil {
		t.Fatal(err)
	}
	result, err := provider.Refund(context.Background(), input)
	if err != nil || result.Status != StatusRefundSubmitted || result.ProviderRefundReference != "synthetic_cash_receipt_001" {
		t.Fatalf("cash submission receipt: %+v %v", result, err)
	}
	for _, variant := range []string{"tenant", "country", "customer", "payment", "allocation", "order", "amount", "currency", "receipt", "status", "bank", "oversized", "redirect", "outage"} {
		t.Run(variant, func(t *testing.T) {
			mode.Store(variant)
			if value, err := provider.Refund(context.Background(), input); err == nil || value.ProviderRefundReference != "" {
				t.Fatalf("unsafe bridge response accepted: %+v %v", value, err)
			}
		})
	}
	mode.Store("refunded")
	if value, err := provider.Refund(context.Background(), input); err != nil || value.Status != StatusRefunded {
		t.Fatalf("actual settled receipt: %+v %v", value, err)
	}
	before := calls.Load()
	invalid := input
	invalid.CustomerID = ""
	if _, err := provider.Refund(context.Background(), invalid); !errors.Is(err, ErrInvalidRequest) || calls.Load() != before {
		t.Fatal("invalid recipient scope reached payout bridge")
	}
	if _, err := NewHTTPCashRefundProvider("http://untrusted.example", server.Client(), "synthetic-cash-bridge-token-001"); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal("insecure cash provider allowed")
	}
}

type recordingCashRefunder struct {
	calls  int
	last   ProviderRefundRequest
	status Status
	err    error
}

func (provider *recordingCashRefunder) Refund(_ context.Context, input ProviderRefundRequest) (ProviderRefundSubmission, error) {
	provider.calls++
	provider.last = input
	status := provider.status
	if status == "" {
		status = StatusRefundSubmitted
	}
	return ProviderRefundSubmission{ProviderRefundReference: "synthetic_cash_receipt_legacy", Status: status}, provider.err
}

func TestCashRefundMemoryNeverInventsSubmissionAndRequiresBoundCallback(t *testing.T) {
	now := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	service, _ := NewService(func() time.Time { return now }, nil)
	scope := Scope{TenantID: "tenant-cash-synthetic", Country: "IN", CustomerID: "customer-cash-synthetic"}
	value, _, err := service.Create(scope, "cash-memory-create-command01", "checkout-cash-memory-001", MethodCOD, Money{AmountMinor: 1000, Currency: "INR"})
	if err != nil {
		t.Fatal(err)
	}
	value, err = service.MarkCODCollected(scope, value.ID)
	if err != nil || value.CODCollectedAmount == nil || value.CODCollectedAmount.AmountMinor != 1000 {
		t.Fatalf("collection was inferred: %+v %v", value, err)
	}
	if _, err := service.RequestRefundOnce(context.Background(), scope, value.ID, Money{AmountMinor: 300, Currency: "INR"}, "Cash return approved"); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("unconfigured cash refund was simulated: %v", err)
	}
	unchanged, _ := service.Get(scope, value.ID)
	if unchanged.Status != StatusCaptured || unchanged.RefundAmount != nil {
		t.Fatal("missing bridge changed cash authority")
	}
	provider := &recordingCashRefunder{}
	secret := []byte("synthetic-cash-webhook-secret-value-001")
	if err := service.SetCashRefundProvider(provider, secret); err != nil {
		t.Fatal(err)
	}
	value, err = service.RequestRefundOnce(context.Background(), scope, value.ID, Money{AmountMinor: 300, Currency: "INR"}, "Cash return approved")
	if err != nil || value.Status != StatusRefundSubmitted || provider.calls != 1 || provider.last.TenantID != scope.TenantID || provider.last.Country != scope.Country || provider.last.CustomerID != scope.CustomerID || provider.last.AllocationID != legacyRefundAllocationID(value.ID) || provider.last.OrderReference != value.OrderReference {
		t.Fatalf("canonical cash request: %+v %v", provider.last, err)
	}
	event := ProviderEvent{EventID: "cash-memory-callback-001", PaymentID: value.ID, TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID, AllocationID: legacyRefundAllocationID(value.ID), ProviderReference: value.OrderReference, ProviderRefundReference: provider.last.PaymentID, AmountMinor: 300, Currency: "INR", Status: StatusRefunded}
	// The HTTP receipt, callback scope and actual settlement ID all bind.
	event.ProviderRefundReference = "synthetic_cash_receipt_legacy"
	wrong := event
	wrong.CustomerID = "another-customer"
	body, _ := json.Marshal(wrong)
	if _, _, err := service.HandleWebhook(MethodCOD, Sign(secret, body), body); !errors.Is(err, ErrReconciliation) {
		t.Fatalf("cash callback changed recipient: %v", err)
	}
	wrong = event
	wrong.Status = StatusCaptured
	body, _ = json.Marshal(wrong)
	if _, _, err := service.HandleWebhook(MethodCOD, Sign(secret, body), body); !errors.Is(err, ErrReconciliation) {
		t.Fatalf("refund bridge manufactured cash collection: %v", err)
	}
	body, _ = json.Marshal(event)
	settled, _, err := service.HandleWebhook(MethodCOD, Sign(secret, body), body)
	if err != nil || settled.Status != StatusRefunded || settled.ProviderRefundReference != event.ProviderRefundReference {
		t.Fatalf("cash settlement: %+v %v", settled, err)
	}
	copyValue, _ := service.Get(scope, value.ID)
	copyValue.CODCollectedAmount.AmountMinor = 999999
	canonical, _ := service.Get(scope, value.ID)
	if canonical.CODCollectedAmount.AmountMinor != 1000 {
		t.Fatal("caller mutated canonical cash collection")
	}
}
