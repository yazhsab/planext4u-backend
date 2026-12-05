package notification

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"firebase.google.com/go/v4/auth"
)

const resendSendURL = "https://api.resend.com/emails"

type ResendEmailProvider struct {
	from, apiKey string
	users        firebaseUserLookup
	client       *http.Client
	timeout      time.Duration
}

func NewResendEmailProvider(from string, users *auth.Client, apiKey string, timeout time.Duration) (*ResendEmailProvider, error) {
	if !plainMailbox(from) || users == nil || !strings.HasPrefix(apiKey, "re_") || len(apiKey) < 16 || len(apiKey) > 4096 ||
		strings.IndexFunc(apiKey, func(r rune) bool { return r <= ' ' || r >= 127 }) >= 0 || timeout <= 0 || timeout >= 30*time.Second {
		return nil, ErrInvalidRequest
	}
	return &ResendEmailProvider{from: from, apiKey: apiKey, users: users, timeout: timeout,
		client: &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}}, nil
}

func (p *ResendEmailProvider) Send(ctx context.Context, message ProviderMessage) (ProviderReceipt, error) {
	return p.sendEmail(ctx, message, nil)
}

func (p *ResendEmailProvider) sendEmail(ctx context.Context, message ProviderMessage, checkpoint emailDispatchCheckpoint) (ProviderReceipt, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	recipient, err := verifiedEmailRecipient(ctx, p.users, message)
	if err != nil {
		return ProviderReceipt{}, err
	}
	type resendTag struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	var tags []resendTag
	if checkpoint != nil {
		reference, err := checkpoint(ctx, p.from)
		if err != nil {
			return ProviderReceipt{}, err
		}
		if !uuidPattern.MatchString(reference) {
			return ProviderReceipt{}, ErrAuthorityUnavailable
		}
		tags = []resendTag{{Name: resendDispatchTag, Value: reference}}
	}
	payload, err := json.Marshal(struct {
		From    string      `json:"from"`
		To      []string    `json:"to"`
		Subject string      `json:"subject"`
		Text    string      `json:"text"`
		Tags    []resendTag `json:"tags,omitempty"`
	}{p.from, []string{recipient}, message.Subject, message.Body, tags})
	if err != nil {
		return ProviderReceipt{}, &ProviderError{Code: "INVALID_MESSAGE"}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, resendSendURL, bytes.NewReader(payload))
	if err != nil {
		return ProviderReceipt{}, &ProviderError{Code: "INVALID_MESSAGE"}
	}
	request.Header.Set("Authorization", "Bearer "+p.apiKey)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", "Planext4u-Notification/1.0")
	request.Header.Set("Idempotency-Key", "p4u-notification/"+message.DeliveryID)
	response, err := p.client.Do(request)
	if err != nil {
		// Transport failures can occur after acceptance. Resend's deduplication
		// window is 24 hours, so an unbounded queue retry is unsafe.
		return ProviderReceipt{}, &ProviderError{Code: "PROVIDER_RESULT_UNKNOWN"}
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusCreated {
		// Never propagate provider error text: it can contain addresses/content.
		switch response.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return ProviderReceipt{}, &ProviderError{Code: "PROVIDER_AUTH_FAILED"}
		case http.StatusTooManyRequests:
			return ProviderReceipt{}, &ProviderError{Code: "RATE_LIMITED", Retryable: true}
		case http.StatusBadRequest, http.StatusUnprocessableEntity:
			return ProviderReceipt{}, &ProviderError{Code: "PROVIDER_REJECTED"}
		default:
			return ProviderReceipt{}, &ProviderError{Code: "PROVIDER_RESULT_UNKNOWN"}
		}
	}
	var result struct {
		ID string `json:"id"`
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 16*1024))
	if decoder.Decode(&result) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return ProviderReceipt{}, &ProviderError{Code: "PROVIDER_INVALID_RESPONSE"}
	}
	// Provider message IDs can use UUIDv7; platform delivery IDs use a separate
	// validation rule and must not constrain the provider's identifier version.
	if !canonicalResendMessageID(result.ID) {
		return ProviderReceipt{}, &ProviderError{Code: "PROVIDER_INVALID_RESPONSE"}
	}
	// Acceptance is SENT. Inbox delivery requires a separate provider receipt.
	return ProviderReceipt{ProviderMessageID: result.ID, Status: DeliverySent, OccurredAt: time.Now().UTC()}, nil
}

var _ Provider = (*ResendEmailProvider)(nil)
