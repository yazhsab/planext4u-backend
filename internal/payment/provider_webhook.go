package payment

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"
)

// HandleProviderWebhook accepts the native provider payload and signature.
// It normalizes only the states that can change Planext4u's payment ledger.
func (service *Service) HandleProviderWebhook(method Method, signature, providerEventID string, body []byte) (Payment, bool, error) {
	secret, exists := service.secrets[method]
	if !exists || len(body) == 0 || len(body) > 64*1024 {
		return Payment{}, false, ErrInvalidRequest
	}
	if !verifyProviderSignature(method, secret, signature, body) {
		return Payment{}, false, ErrSignatureInvalid
	}
	event, err := normalizeProviderEvent(method, providerEventID, body)
	if err != nil {
		return Payment{}, false, err
	}
	if event.PaymentID == "" {
		service.mu.Lock()
		matches := 0
		for _, value := range service.payments {
			if value.Method == method && ((event.ProviderReference != "" && value.ProviderReference == event.ProviderReference) || (event.ProviderTransactionReference != "" && value.ProviderTransactionReference == event.ProviderTransactionReference)) {
				event.PaymentID = value.ID
				matches++
			}
		}
		service.mu.Unlock()
		if matches != 1 {
			return Payment{}, false, ErrReconciliation
		}
	}
	digest := sha256.Sum256(body)
	return service.applyProviderEvent(method, event, hex.EncodeToString(digest[:]))
}

func verifyProviderSignature(method Method, secret []byte, signature string, body []byte) bool {
	provided, err := hex.DecodeString(strings.TrimSpace(signature))
	if err != nil {
		return false
	}
	var expected []byte
	switch method {
	case MethodRazorpay:
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write(body)
		expected = mac.Sum(nil)
	case MethodPaystack:
		mac := hmac.New(sha512.New, secret)
		_, _ = mac.Write(body)
		expected = mac.Sum(nil)
	default:
		return false
	}
	return hmac.Equal(provided, expected)
}

func normalizeProviderEvent(method Method, providerEventID string, body []byte) (ProviderEvent, error) {
	switch method {
	case MethodRazorpay:
		return normalizeRazorpayEvent(providerEventID, body)
	case MethodPaystack:
		return normalizePaystackEvent(body)
	default:
		return ProviderEvent{}, ErrInvalidRequest
	}
}

func normalizeRazorpayEvent(providerEventID string, body []byte) (ProviderEvent, error) {
	var envelope struct {
		Event   string `json:"event"`
		Payload struct {
			Payment struct {
				Entity struct {
					ID             string            `json:"id"`
					OrderID        string            `json:"order_id"`
					Status         string            `json:"status"`
					Amount         int64             `json:"amount"`
					Currency       string            `json:"currency"`
					Captured       *bool             `json:"captured"`
					AmountRefunded int64             `json:"amount_refunded"`
					RefundStatus   string            `json:"refund_status"`
					Notes          map[string]string `json:"notes"`
				} `json:"entity"`
			} `json:"payment"`
			Refund struct {
				Entity struct {
					ID        string            `json:"id"`
					PaymentID string            `json:"payment_id"`
					Status    string            `json:"status"`
					Amount    int64             `json:"amount"`
					Currency  string            `json:"currency"`
					Notes     map[string]string `json:"notes"`
				} `json:"entity"`
			} `json:"refund"`
		} `json:"payload"`
	}
	if decodeStrictJSON(body, &envelope) != nil || !safeOpaque(providerEventID, 8, 256) {
		return ProviderEvent{}, ErrInvalidRequest
	}
	status := Status("")
	entity := envelope.Payload.Payment.Entity
	event := ProviderEvent{EventID: providerEventID, PaymentID: entity.Notes["planext4u_payment_id"], ProviderReference: entity.OrderID, ProviderTransactionReference: entity.ID, AmountMinor: entity.Amount, Currency: entity.Currency}
	switch envelope.Event {
	case "payment.authorized":
		status = StatusAuthorised
	case "payment.captured":
		status = StatusCaptured
		event.nativeHostedCapture = entity.Status == "captured" && safeID(entity.ID) &&
			(entity.Captured == nil || *entity.Captured) && entity.AmountRefunded == 0 && entity.RefundStatus == ""
	case "payment.failed":
		status = StatusFailedRetryable
	case "refund.processed", "refund.failed":
		refund := envelope.Payload.Refund.Entity
		event.PaymentID = refund.Notes["planext4u_payment_id"]
		event.ProviderReference = ""
		event.ProviderTransactionReference = refund.PaymentID
		event.ProviderRefundReference = refund.ID
		event.AmountMinor = refund.Amount
		event.Currency = refund.Currency
		if envelope.Event == "refund.processed" {
			status = StatusRefunded
		} else {
			status = StatusRefundFailed
		}
		if !safeID(event.ProviderRefundReference) {
			return ProviderEvent{}, ErrInvalidRequest
		}
	default:
		return ProviderEvent{}, ErrInvalidRequest
	}
	event.Status = status
	if !validNormalizedEvent(event) {
		return ProviderEvent{}, ErrInvalidRequest
	}
	return event, nil
}

func normalizePaystackEvent(body []byte) (ProviderEvent, error) {
	var envelope struct {
		Event string `json:"event"`
		Data  struct {
			ID             json.Number     `json:"id"`
			Reference      string          `json:"reference"`
			Status         string          `json:"status"`
			Amount         int64           `json:"amount"`
			Currency       string          `json:"currency"`
			Transaction    json.RawMessage `json:"transaction"`
			DeductedAmount int64           `json:"deducted_amount"`
			Metadata       struct {
				PaymentID string `json:"planext4u_payment_id"`
			} `json:"metadata"`
		} `json:"data"`
	}
	if decodeStrictJSON(body, &envelope) != nil {
		return ProviderEvent{}, ErrInvalidRequest
	}
	if envelope.Data.ID.String() == "" || envelope.Data.ID.String() == "0" || strings.Trim(envelope.Data.ID.String(), "0123456789") != "" {
		return ProviderEvent{}, ErrInvalidRequest
	}
	status := Status("")
	switch envelope.Event {
	case "charge.success":
		status = StatusCaptured
	case "charge.failed":
		status = StatusFailedRetryable
	case "refund.processed":
		status = StatusRefunded
	case "refund.failed":
		status = StatusRefundFailed
	default:
		return ProviderEvent{}, ErrInvalidRequest
	}
	event := ProviderEvent{
		EventID:   "paystack-" + envelope.Data.ID.String() + "-" + strings.ReplaceAll(envelope.Event, ".", "-"),
		PaymentID: envelope.Data.Metadata.PaymentID, ProviderReference: envelope.Data.Reference,
		Status: status, AmountMinor: envelope.Data.Amount, Currency: strings.ToUpper(envelope.Data.Currency),
	}
	if status == StatusCaptured && envelope.Data.Status == "success" && validPaystackTransactionID(envelope.Data.ID.String()) {
		event.ProviderTransactionReference = "paystack-" + envelope.Data.ID.String()
		event.nativeHostedCapture = true
	}
	if strings.HasPrefix(envelope.Event, "refund.") {
		event.ProviderRefundReference = "paystack-refund-" + envelope.Data.ID.String()
		if len(envelope.Data.Transaction) > 0 && string(envelope.Data.Transaction) != "null" {
			var transaction struct {
				ID        json.Number `json:"id"`
				Reference string      `json:"reference"`
				Currency  string      `json:"currency"`
				Metadata  struct {
					PaymentID string `json:"planext4u_payment_id"`
				} `json:"metadata"`
			}
			if json.Unmarshal(envelope.Data.Transaction, &transaction) == nil {
				if event.ProviderReference != "" && transaction.Reference != "" && event.ProviderReference != transaction.Reference {
					return ProviderEvent{}, ErrInvalidRequest
				}
				if event.PaymentID != "" && transaction.Metadata.PaymentID != "" && event.PaymentID != transaction.Metadata.PaymentID {
					return ProviderEvent{}, ErrInvalidRequest
				}
				if event.Currency != "" && transaction.Currency != "" && event.Currency != strings.ToUpper(transaction.Currency) {
					return ProviderEvent{}, ErrInvalidRequest
				}
				if transaction.Reference != "" {
					event.ProviderReference = transaction.Reference
				}
				if transaction.Metadata.PaymentID != "" {
					event.PaymentID = transaction.Metadata.PaymentID
				}
				if transaction.ID.String() != "" {
					if transaction.ID.String() == "0" || strings.Trim(transaction.ID.String(), "0123456789") != "" {
						return ProviderEvent{}, ErrInvalidRequest
					}
					event.ProviderTransactionReference = "paystack-" + transaction.ID.String()
				}
				if event.Currency == "" {
					event.Currency = strings.ToUpper(transaction.Currency)
				}
			} else {
				var id json.Number
				if json.Unmarshal(envelope.Data.Transaction, &id) != nil || id.String() == "" || id.String() == "0" || strings.Trim(id.String(), "0123456789") != "" {
					return ProviderEvent{}, ErrInvalidRequest
				}
				event.ProviderTransactionReference = "paystack-" + id.String()
			}
		}
		if event.AmountMinor == 0 && envelope.Data.DeductedAmount > 0 {
			event.AmountMinor = envelope.Data.DeductedAmount
		}

	}
	if !validNormalizedEvent(event) {
		return ProviderEvent{}, ErrInvalidRequest
	}
	return event, nil
}

func validPaystackTransactionID(id string) bool {
	return len(id) > 0 && len(id) <= 119 && id[0] != '0' && strings.Trim(id, "0123456789") == ""
}

func validNormalizedEvent(value ProviderEvent) bool {
	providerReferenceValid := safeID(value.ProviderReference) ||
		(value.ProviderReference == "" && (value.Status == StatusRefunded || value.Status == StatusRefundFailed))
	transactionReferenceValid := value.ProviderTransactionReference == "" || safeID(value.ProviderTransactionReference)
	paymentIDValid := safeID(value.PaymentID) || (value.PaymentID == "" && (value.Status == StatusRefunded || value.Status == StatusRefundFailed) && (value.ProviderReference != "" || value.ProviderTransactionReference != ""))
	return safeID(value.EventID) && paymentIDValid && providerReferenceValid && transactionReferenceValid &&
		value.AmountMinor >= 0 && len(value.Currency) == 3 && value.Currency == strings.ToUpper(value.Currency)
}

func decodeStrictJSON(body []byte, target any) error {
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.UseNumber()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return ErrInvalidRequest
	}
	return nil
}
