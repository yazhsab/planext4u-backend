package notification

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func signedResendFixture(ctx context.Context, body []byte, id string, attempt time.Time, key []byte) *http.Request {
	stamp := strconv.FormatInt(attempt.Unix(), 10)
	mac := hmac.New(sha256.New, key)
	_, _ = io.WriteString(mac, id+"."+stamp+".")
	_, _ = mac.Write(body)
	request := httptest.NewRequest(http.MethodPost, ResendWebhookPath, bytes.NewReader(body)).WithContext(ctx)
	request.Header.Set("Svix-Id", id)
	request.Header.Set("Svix-Timestamp", stamp)
	request.Header.Set("Svix-Signature", "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	return request
}

func resendFixtureBody(t *testing.T, reference, providerID, kind, sender, bounced string, created, observed time.Time) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"type": kind, "created_at": observed.UTC().Format(time.RFC3339Nano),
		"data": map[string]any{
			"created_at": created.UTC().Format(time.RFC3339Nano), "email_id": providerID, "from": sender,
			"to": []string{"verified@example.invalid"}, "subject": "Private fixture order subject",
			"tags": map[string]string{resendDispatchTag: reference}, "bounce": map[string]string{"type": bounced},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func assertResendFixtureResponse(t *testing.T, response *httptest.ResponseRecorder, status int) {
	t.Helper()
	if response.Code != status {
		t.Fatalf("receipt response status = %d, want %d", response.Code, status)
	}
	if status == http.StatusOK {
		if response.Body.Len() != 0 {
			t.Fatal("receipt acknowledgment includes unexpected data")
		}
		return
	}
	var problem struct {
		Error struct{ Code, Message string }
	}
	if json.Unmarshal(response.Body.Bytes(), &problem) != nil ||
		!strings.HasPrefix(problem.Error.Code, "RESEND_RECEIPT_") ||
		problem.Error.Message == "" || strings.Contains(response.Body.String(), "@example.invalid") {
		t.Fatal("receipt error cannot be safely forwarded by the gateway")
	}
}

func TestResendWebhookVerifiesRawBodyAndAttemptBeforeParsing(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 2, 5, 30, 0, 0, time.UTC)
	key := bytes.Repeat([]byte{81}, 24)
	const reference = "e9fe8a65-e65f-4c79-bba3-27927e58efac"
	const providerID = "01a1d975-f69e-74dd-87e0-1dc9c098b8d8"
	payload := resendFixtureBody(t, reference, providerID, "email.delivered", "Orders <orders@example.invalid>", "", now.Add(-time.Hour), now.Add(-30*time.Minute))
	for _, tc := range []struct {
		name   string
		status int
		edit   func(*http.Request)
		record bool
	}{
		{name: "valid original event with fresh replay attempt", status: 200, record: true},
		{name: "multiple rotation signatures", status: 200, record: true, edit: func(r *http.Request) {
			r.Header.Set("Svix-Signature", "v1,"+base64.StdEncoding.EncodeToString(make([]byte, 32))+" "+r.Header.Get("Svix-Signature"))
		}},
		{name: "changed raw body", status: 401, edit: func(r *http.Request) {
			r.Body = io.NopCloser(strings.NewReader(string(payload) + "\n"))
		}},
		{name: "duplicate event header", status: 401, edit: func(r *http.Request) { r.Header.Add("Svix-Id", "msg_extra") }},
		{name: "stale signed attempt", status: 401, edit: func(r *http.Request) {
			r.Header = signedResendFixture(t.Context(), payload, "msg_event", now.Add(-6*time.Minute), key).Header
		}},
		{name: "future signed attempt", status: 401, edit: func(r *http.Request) {
			r.Header = signedResendFixture(t.Context(), payload, "msg_event", now.Add(6*time.Minute), key).Header
		}},
		{name: "authenticated invalid JSON", status: 400, edit: func(r *http.Request) {
			replacement := signedResendFixture(t.Context(), []byte("not JSON"), "msg_event", now, key)
			r.Header, r.Body = replacement.Header, replacement.Body
		}},
		{name: "oversized raw payload", status: 413, edit: func(r *http.Request) {
			r.Body = io.NopCloser(bytes.NewReader(make([]byte, resendWebhookLimit+1)))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorded := false
			handler, err := newResendWebhookHandler(func(_ context.Context, event resendReceipt) error {
				recorded = true
				if event.Reference != reference || event.Status != DeliveryDelivered || event.MessageID != providerID ||
					event.SenderDigest != resendSenderDigest("orders@example.invalid") {
					t.Fatal("authenticated payload lost its scoped fields")
				}
				return nil
			}, "whsec_"+base64.StdEncoding.EncodeToString(key), func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			r := signedResendFixture(t.Context(), payload, "msg_event", now, key)
			if tc.edit != nil {
				tc.edit(r)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, r)
			assertResendFixtureResponse(t, response, tc.status)
			if recorded != tc.record {
				t.Fatalf("receipt recorded = %v, want %v", recorded, tc.record)
			}
		})
	}
}
