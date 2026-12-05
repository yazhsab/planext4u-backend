package payment

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// SetCashRefundProvider is startup configuration. A bridge owns recipient
// verification and actual disbursement; absent configuration never simulates it.
func (service *PostgresService) SetCashRefundProvider(provider ProviderRefunder, webhookSecret []byte) error {
	if provider == nil || len(webhookSecret) < 32 || len(webhookSecret) > 4096 {
		return ErrInvalidRequest
	}
	service.cashRefundProvider = provider
	service.secrets[MethodCOD] = append([]byte(nil), webhookSecret...)
	return nil
}
func (service *Service) SetCashRefundProvider(provider ProviderRefunder, webhookSecret []byte) error {
	if provider == nil || len(webhookSecret) < 32 || len(webhookSecret) > 4096 {
		return ErrInvalidRequest
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	service.cashRefundProvider = provider
	service.secrets[MethodCOD] = append([]byte(nil), webhookSecret...)
	return nil
}
func (service *PostgresService) refundProvider(method Method) (ProviderRefunder, bool) {
	if method == MethodCOD {
		return service.cashRefundProvider, service.cashRefundProvider != nil
	}
	provider, ok := service.providers[method].(ProviderRefunder)
	return provider, ok
}
func (service *Service) refundProvider(method Method) (ProviderRefunder, bool) {
	if method == MethodCOD {
		return service.cashRefundProvider, service.cashRefundProvider != nil
	}
	provider, ok := service.providers[method].(ProviderRefunder)
	return provider, ok
}
func legacyRefundAllocationID(paymentID string) string { return "legacy-" + paymentID }

func cashRefundEventMatches(value Payment, event ProviderEvent) bool {
	return (event.Status == StatusRefunded || event.Status == StatusRefundFailed) && safeID(event.EventID) && safeID(event.ProviderRefundReference) && safeID(event.AllocationID) && event.TenantID == value.scope.TenantID && event.Country == value.scope.Country && event.CustomerID == value.scope.CustomerID && event.ProviderReference == value.OrderReference && event.ProviderTransactionReference == ""
}
func refundablePaymentCapacity(value Payment) (int64, error) {
	if value.Method != MethodCOD {
		return value.Amount.AmountMinor, nil
	}
	if value.CODCollectedAmount == nil || value.CODCollectedAmount.Currency != value.Amount.Currency || value.CODCollectedAmount.AmountMinor < 0 || value.CODCollectedAmount.AmountMinor > value.Amount.AmountMinor {
		return 0, ErrReconciliation
	}
	if value.CODCancelledAmount != nil && (value.CODCancelledAmount.Currency != value.Amount.Currency || value.CODCancelledAmount.AmountMinor < 0 || value.CODCancelledAmount.AmountMinor > value.Amount.AmountMinor-value.CODCollectedAmount.AmountMinor) {
		return 0, ErrReconciliation
	}
	return value.CODCollectedAmount.AmountMinor, nil
}

type httpCashRefundProvider struct {
	endpoint string
	client   *http.Client
	token    string
}
type cashRefundWire struct {
	TenantID       string `json:"tenant_id"`
	Country        string `json:"country"`
	CustomerID     string `json:"customer_id"`
	PaymentID      string `json:"payment_id"`
	AllocationID   string `json:"allocation_id"`
	OrderReference string `json:"order_reference"`
	Amount         Money  `json:"amount"`
	Reason         string `json:"reason,omitempty"`
}
type cashRefundResponse struct {
	TenantID                string `json:"tenant_id"`
	Country                 string `json:"country"`
	CustomerID              string `json:"customer_id"`
	PaymentID               string `json:"payment_id"`
	AllocationID            string `json:"allocation_id"`
	OrderReference          string `json:"order_reference"`
	Amount                  Money  `json:"amount"`
	ProviderRefundReference string `json:"provider_refund_reference"`
	Status                  Status `json:"status"`
}

// NewHTTPCashRefundProvider accepts only a protected HTTPS bridge. The response
// echoes canonical links, rather than letting a client choose a payout recipient.
func NewHTTPCashRefundProvider(baseURL string, client *http.Client, token string) (ProviderRefunder, error) {
	endpoint, err := url.Parse(baseURL)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || client == nil || strings.TrimSpace(token) != token || len(token) < 16 || len(token) > 4096 || strings.ContainsAny(token, "\r\n") {
		return nil, ErrInvalidRequest
	}
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + "/v1/cash-refunds"
	endpoint.RawPath = ""
	bounded := *client
	if bounded.Timeout <= 0 || bounded.Timeout > 15*time.Second {
		bounded.Timeout = 15 * time.Second
	}
	bounded.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &httpCashRefundProvider{endpoint: endpoint.String(), client: &bounded, token: token}, nil
}
func (provider *httpCashRefundProvider) Refund(ctx context.Context, input ProviderRefundRequest) (ProviderRefundSubmission, error) {
	if ctx == nil || !validScope(Scope{TenantID: input.TenantID, Country: input.Country, CustomerID: input.CustomerID}) || !safeID(input.PaymentID) || !safeID(input.AllocationID) || !safeID(input.OrderReference) || !validMoney(input.Amount) || input.Amount.AmountMinor < 1 || len(strings.TrimSpace(input.Reason)) < 3 || len(input.Reason) > 500 {
		return ProviderRefundSubmission{}, ErrInvalidRequest
	}
	wire := cashRefundWire{TenantID: input.TenantID, Country: input.Country, CustomerID: input.CustomerID, PaymentID: input.PaymentID, AllocationID: input.AllocationID, OrderReference: input.OrderReference, Amount: input.Amount, Reason: input.Reason}
	body, _ := json.Marshal(wire)
	request, err := http.NewRequestWithContext(ctx, "POST", provider.endpoint, bytes.NewReader(body))
	if err != nil {
		return ProviderRefundSubmission{}, ErrProviderUnavailable
	}
	request.Header.Set("Authorization", "Bearer "+provider.token)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", input.AllocationID)
	response, err := provider.client.Do(request)
	if err != nil {
		return ProviderRefundSubmission{}, ErrProviderUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusAccepted {
		return ProviderRefundSubmission{}, ErrProviderUnavailable
	}
	payload, err := io.ReadAll(io.LimitReader(response.Body, 16*1024+1))
	if err != nil || len(payload) > 16*1024 {
		return ProviderRefundSubmission{}, ErrProviderResponse
	}
	var result cashRefundResponse
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&result) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return ProviderRefundSubmission{}, ErrProviderResponse
	}
	if result.TenantID != input.TenantID || result.Country != input.Country || result.CustomerID != input.CustomerID || result.PaymentID != input.PaymentID || result.AllocationID != input.AllocationID || result.OrderReference != input.OrderReference || result.Amount != input.Amount || !safeID(result.ProviderRefundReference) || (result.Status != StatusRefundSubmitted && result.Status != StatusRefunded) {
		return ProviderRefundSubmission{}, ErrProviderResponse
	}
	return ProviderRefundSubmission{ProviderRefundReference: result.ProviderRefundReference, Status: result.Status}, nil
}

func codMoneyMinor(value *Money) int64 {
	if value == nil {
		return 0
	}
	return value.AmountMinor
}
