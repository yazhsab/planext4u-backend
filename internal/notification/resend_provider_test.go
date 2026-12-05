package notification

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"firebase.google.com/go/v4/auth"
)

type resendRoundTrip func(*http.Request) (*http.Response, error)

func (fn resendRoundTrip) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func resendTestMessage() ProviderMessage {
	return ProviderMessage{TenantID: "4a03b005-c290-4812-84b9-157e95427701", RecipientRef: "test-customer",
		DeliveryID: "29f46dd7-0dce-43ce-b1b8-0f54048f5da2", Subject: "Order placed", Body: "Open the app to see your order.",
		Data: map[string]string{"to": "attacker@example.invalid", "api_url": "https://attacker.example.invalid"}}
}

func resendTestAdmission(message ProviderMessage) recipientAdmission {
	return recipientAdmission{tenant: message.TenantID, country: "IN", subject: message.RecipientRef,
		firebaseSubject: func(context.Context) (string, error) { return "current-firebase-uid", nil },
		check:           func(context.Context) (string, error) { return "", nil }}
}

func newTestResend(t *testing.T, transport resendRoundTrip) *ResendEmailProvider {
	t.Helper()
	provider, err := NewResendEmailProvider("orders@example.invalid", &auth.Client{}, "re_notification_test_key", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	provider.client.Transport = transport
	provider.users = getFirebaseUser(func(_ context.Context, uid string) (*auth.UserRecord, error) {
		return &auth.UserRecord{UserInfo: &auth.UserInfo{UID: uid, Email: "verified@example.invalid"}, EmailVerified: true}, nil
	})
	return provider
}

func TestResendUsesVerifiedRecipientAndStableIdempotency(t *testing.T) {
	t.Parallel()
	message := resendTestMessage()
	rechecked, sent := false, 0
	admission := resendTestAdmission(message)
	admission.check = func(context.Context) (string, error) { rechecked = true; return "", nil }
	ctx := context.WithValue(context.Background(), admissionContextKey{}, admission)
	provider := newTestResend(t, func(request *http.Request) (*http.Response, error) {
		sent++
		if !rechecked || request.URL.String() != resendSendURL || request.Method != http.MethodPost ||
			request.Header.Get("Idempotency-Key") != "p4u-notification/"+message.DeliveryID ||
			request.Header.Get("Authorization") != "Bearer re_notification_test_key" || request.Header.Get("Content-Type") != "application/json" {
			t.Fatal("lost admission, fixed provider destination, authentication or idempotency")
		}
		var payload map[string]json.RawMessage
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		var recipients []string
		if err := json.Unmarshal(payload["to"], &recipients); err != nil || len(recipients) != 1 || recipients[0] != "verified@example.invalid" || len(payload) != 4 {
			t.Fatal("untrusted message data influenced provider payload")
		}
		for key, want := range map[string]string{"from": "orders@example.invalid", "subject": message.Subject, "text": message.Body} {
			var got string
			if err := json.Unmarshal(payload[key], &got); err != nil || got != want {
				t.Fatalf("invalid %s", key)
			}
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"id":"01a1d975-f69e-74dd-87e0-1dc9c098b8d8"}`))}, nil
	})
	for i := 0; i < 2; i++ {
		receipt, err := provider.Send(ctx, message)
		if err != nil || receipt.Status != DeliverySent || receipt.ProviderMessageID != "01a1d975-f69e-74dd-87e0-1dc9c098b8d8" || receipt.OccurredAt.IsZero() {
			t.Fatalf("receipt=%v error=%v", receipt, err)
		}
	}
	if sent != 2 {
		t.Fatal("expected two requests with the same deduplication key")
	}
}

func TestResendDeniesUnsafeRecipientsBeforeNetwork(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"missing admission", "missing authority", "missing contact check", "tenant mismatch", "subject mismatch", "country mismatch", "unverified", "disabled", "changed UID", "missing UID", "lookup unavailable", "contact unavailable", "erased during lookup", "subject injection", "invalid delivery", "empty body", "oversized body"} {
		t.Run(name, func(t *testing.T) {
			message := resendTestMessage()
			admission := resendTestAdmission(message)
			provider := newTestResend(t, func(*http.Request) (*http.Response, error) {
				t.Fatal("unsafe dispatch reached the network")
				return nil, nil
			})
			provider.users = getFirebaseUser(func(_ context.Context, uid string) (*auth.UserRecord, error) {
				user := &auth.UserRecord{UserInfo: &auth.UserInfo{UID: uid, Email: "verified@example.invalid"}, EmailVerified: true}
				switch name {
				case "unverified":
					user.EmailVerified = false
				case "disabled":
					user.Disabled = true
				case "changed UID":
					user.UID = "another-uid"
				case "lookup unavailable":
					return nil, errors.New("private lookup error")
				}
				return user, nil
			})
			switch name {
			case "missing authority":
				admission.firebaseSubject = nil
			case "missing contact check":
				admission.check = nil
			case "tenant mismatch":
				admission.tenant = "another-tenant"
			case "subject mismatch":
				admission.subject = "another-subject"
			case "country mismatch":
				admission.country = "NG"
			case "missing UID":
				admission.firebaseSubject = func(context.Context) (string, error) { return "", nil }
			case "contact unavailable":
				admission.check = func(context.Context) (string, error) { return "", errors.New("authority unavailable") }
			case "erased during lookup":
				admission.check = func(context.Context) (string, error) { return recipientNotContactable, nil }
			case "subject injection":
				message.Subject = "Order\r\nBcc: attacker@example.invalid"
			case "invalid delivery":
				message.DeliveryID = "unscoped-id"
			case "empty body":
				message.Body = ""
			case "oversized body":
				message.Body = strings.Repeat("x", 32_001)
			}
			ctx := context.Background()
			if name != "missing admission" {
				ctx = context.WithValue(ctx, admissionContextKey{}, admission)
			}
			if _, err := provider.Send(ctx, message); err == nil {
				t.Fatal("unsafe recipient was accepted")
			}
		})
	}
}

func TestResendFailureHandlingDoesNotLeakOrBlindlyRetry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body, code string
		status           int
		retry, transport bool
	}{
		{name: "unauthorized", status: 401, code: "PROVIDER_AUTH_FAILED"},
		{name: "unverified domain", status: 403, code: "PROVIDER_AUTH_FAILED"},
		{name: "validation", status: 422, code: "PROVIDER_REJECTED"},
		{name: "rate limited", status: 429, code: "RATE_LIMITED", retry: true},
		{name: "conflicting request", status: 409, code: "PROVIDER_RESULT_UNKNOWN"},
		{name: "server failure", status: 503, code: "PROVIDER_RESULT_UNKNOWN"},
		{name: "lost response", transport: true, code: "PROVIDER_RESULT_UNKNOWN"},
		{name: "invalid JSON", status: 200, body: "invalid", code: "PROVIDER_INVALID_RESPONSE"},
		{name: "invalid ID", status: 200, body: `{"id":"not-a-uuid"}`, code: "PROVIDER_INVALID_RESPONSE"},
		{name: "trailing JSON", status: 200, body: `{"id":"49a3999c-0ce1-4ea6-ab68-afcd6dc2e794"}{}`, code: "PROVIDER_INVALID_RESPONSE"},
		{name: "redirect", status: 302, code: "PROVIDER_RESULT_UNKNOWN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			provider := newTestResend(t, func(request *http.Request) (*http.Response, error) {
				calls++
				if tc.transport {
					return nil, errors.New("private key or email in transport error")
				}
				body := tc.body
				if body == "" {
					body = `{"message":"private key or email in provider error"}`
				}
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Location": []string{"https://attacker.example.invalid"}}, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
			})
			message := resendTestMessage()
			ctx := context.WithValue(context.Background(), admissionContextKey{}, resendTestAdmission(message))
			_, err := provider.Send(ctx, message)
			var providerErr *ProviderError
			if !errors.As(err, &providerErr) || providerErr.Code != tc.code || providerErr.Retryable != tc.retry || calls != 1 || strings.Contains(err.Error(), "private") {
				t.Fatalf("error=%v calls=%d", err, calls)
			}
		})
	}
}

func TestResendRejectsUnsafeConfiguration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, from, key string
		timeout         time.Duration
		users           *auth.Client
	}{
		{name: "header injection", from: "orders@example.invalid", key: "re_test_key\r\nX-Other: true", timeout: time.Second, users: &auth.Client{}},
		{name: "invalid key", from: "orders@example.invalid", key: "not-a-resend-key", timeout: time.Second, users: &auth.Client{}},
		{name: "missing identity", from: "orders@example.invalid", key: "re_notification_test_key", timeout: time.Second},
		{name: "display name", from: "Orders <orders@example.invalid>", key: "re_notification_test_key", timeout: time.Second, users: &auth.Client{}},
		{name: "unbounded timeout", from: "orders@example.invalid", key: "re_notification_test_key", timeout: 30 * time.Second, users: &auth.Client{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewResendEmailProvider(tc.from, tc.users, tc.key, tc.timeout); err == nil {
				t.Fatal("unsafe provider configuration accepted")
			}
		})
	}
}
