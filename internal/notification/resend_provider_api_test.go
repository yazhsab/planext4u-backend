package notification

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"firebase.google.com/go/v4/auth"
	"github.com/google/uuid"
)

// This opt-in test exercises the real provider using only Resend's documented
// simulated-delivery address. It does not qualify a product sender domain,
// actual Firebase recipient resolution, or delivery to a person's inbox.
func TestResendProviderAPI(t *testing.T) {
	path := os.Getenv("P4U_RESEND_LIVE_TEST_KEY_FILE")
	if path == "" {
		t.Skip("set P4U_RESEND_LIVE_TEST_KEY_FILE to qualify the provider API")
	}
	key, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("test key file is unavailable")
	}
	provider, err := NewResendEmailProvider("onboarding@resend.dev", &auth.Client{}, strings.TrimSpace(string(key)), 10*time.Second)
	if err != nil {
		t.Fatal("test provider configuration is invalid")
	}
	provider.users = getFirebaseUser(func(_ context.Context, uid string) (*auth.UserRecord, error) {
		return &auth.UserRecord{UserInfo: &auth.UserInfo{UID: uid, Email: "delivered@resend.dev"}, EmailVerified: true}, nil
	})
	message := resendTestMessage()
	message.DeliveryID = uuid.NewString()
	message.Subject = "Planext4u provider integration check"
	message.Body = "Synthetic provider integration test. No customer data."
	ctx := context.WithValue(context.Background(), admissionContextKey{}, resendTestAdmission(message))
	first, err := provider.Send(ctx, message)
	if err != nil || first.Status != DeliverySent || first.ProviderMessageID == "" {
		t.Fatalf("provider did not acknowledge simulated send: %v", err)
	}
	replay, err := provider.Send(ctx, message)
	if err != nil || replay.Status != DeliverySent || replay.ProviderMessageID != first.ProviderMessageID {
		t.Fatalf("provider did not deduplicate identical replay: %v", err)
	}
	t.Logf("simulated send accepted and replay deduplicated; provider_message_id=%s", first.ProviderMessageID)
}
