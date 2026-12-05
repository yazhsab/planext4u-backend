package notification

import (
	"context"
	"errors"
	"testing"
	"time"

	"firebase.google.com/go/v4/auth"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
)

type getFirebaseUser func(context.Context, string) (*auth.UserRecord, error)

func (fn getFirebaseUser) GetUser(ctx context.Context, uid string) (*auth.UserRecord, error) {
	return fn(ctx, uid)
}

type sendSESEmail func(context.Context, *sesv2.SendEmailInput) (*sesv2.SendEmailOutput, error)

func (fn sendSESEmail) SendEmail(ctx context.Context, in *sesv2.SendEmailInput, _ ...func(*sesv2.Options)) (*sesv2.SendEmailOutput, error) {
	return fn(ctx, in)
}

func TestSESDispatchUsesOnlyCurrentVerifiedAddress(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, denial             string
		verified, disable, sends bool
	}{
		{name: "verified", verified: true, sends: true},
		{name: "unverified", denial: "VERIFIED_EMAIL_UNAVAILABLE"},
		{name: "disabled in Firebase", verified: true, disable: true, denial: "VERIFIED_EMAIL_UNAVAILABLE"},
		{name: "erased during recipient lookup", verified: true, denial: recipientNotContactable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tenant, subject := "4a03b005-c290-4812-84b9-157e95427701", "test-customer"
			rechecked, sent := false, false
			ctx := context.WithValue(context.Background(), admissionContextKey{}, recipientAdmission{
				tenant: tenant, country: "IN", subject: subject,
				firebaseSubject: func(context.Context) (string, error) { return "current-firebase-uid", nil },
				check: func(context.Context) (string, error) {
					rechecked = true
					if tc.denial == recipientNotContactable {
						return tc.denial, nil
					}
					return "", nil
				},
			})
			provider := &SESEmailProvider{from: "orders@example.invalid", timeout: time.Second,
				users: getFirebaseUser(func(_ context.Context, uid string) (*auth.UserRecord, error) {
					if uid != "current-firebase-uid" {
						t.Fatalf("unexpected Firebase UID: %q", uid)
					}
					return &auth.UserRecord{UserInfo: &auth.UserInfo{UID: uid, Email: "verified@example.invalid"}, EmailVerified: tc.verified, Disabled: tc.disable}, nil
				}),
				sender: sendSESEmail(func(_ context.Context, in *sesv2.SendEmailInput) (*sesv2.SendEmailOutput, error) {
					sent = true
					if !rechecked || len(in.Destination.ToAddresses) != 1 || in.Destination.ToAddresses[0] != "verified@example.invalid" ||
						aws.ToString(in.Content.Simple.Body.Text.Data) != "Open the app to see your order." {
						t.Fatal("provider dispatch lost recipient scope or content")
					}
					return &sesv2.SendEmailOutput{MessageId: aws.String("ses-test-id")}, nil
				}),
			}
			receipt, err := provider.Send(ctx, ProviderMessage{TenantID: tenant, RecipientRef: subject, DeliveryID: "29f46dd7-0dce-43ce-b1b8-0f54048f5da2", Subject: "Order placed", Body: "Open the app to see your order.",
				Data: map[string]string{"to": "attacker@example.invalid"}})
			if sent != tc.sends {
				t.Fatalf("sent=%v", sent)
			}
			if tc.sends {
				if err != nil || receipt.Status != DeliverySent {
					t.Fatalf("receipt=%v error=%v", receipt, err)
				}
			} else {
				var denied *recipientDeniedError
				if !errors.As(err, &denied) || denied.reason != tc.denial {
					t.Fatalf("denial=%v", err)
				}
			}
		})
	}
}

func TestSESUnknownResultCannotRetry(t *testing.T) {
	t.Parallel()
	var providerErr *ProviderError
	if !errors.As(classifySESError(context.DeadlineExceeded), &providerErr) || providerErr.Retryable || providerErr.Code != "PROVIDER_RESULT_UNKNOWN" {
		t.Fatalf("unexpected handling: %v", providerErr)
	}
}
