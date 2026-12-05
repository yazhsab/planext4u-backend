package notification

import (
	"context"
	"errors"
	"time"

	"firebase.google.com/go/v4/auth"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	sestypes "github.com/aws/aws-sdk-go-v2/service/sesv2/types"
	"github.com/aws/smithy-go"
)

type sesSender interface {
	SendEmail(context.Context, *sesv2.SendEmailInput, ...func(*sesv2.Options)) (*sesv2.SendEmailOutput, error)
}

type SESEmailProvider struct {
	from    string
	users   firebaseUserLookup
	sender  sesSender
	timeout time.Duration
}

func NewSESEmailProvider(from string, users *auth.Client, sender *sesv2.Client, timeout time.Duration) (*SESEmailProvider, error) {
	if !plainMailbox(from) || users == nil || sender == nil || timeout <= 0 || timeout >= 30*time.Second {
		return nil, ErrInvalidRequest
	}
	return &SESEmailProvider{from: from, users: users, sender: sender, timeout: timeout}, nil
}

func (p *SESEmailProvider) Send(ctx context.Context, message ProviderMessage) (ProviderReceipt, error) {
	return p.sendEmail(ctx, message, nil)
}

func (p *SESEmailProvider) sendEmail(ctx context.Context, message ProviderMessage, checkpoint emailDispatchCheckpoint) (ProviderReceipt, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	recipient, err := verifiedEmailRecipient(ctx, p.users, message)
	if err != nil {
		return ProviderReceipt{}, err
	}
	if checkpoint != nil {
		if _, err := checkpoint(ctx, ""); err != nil {
			return ProviderReceipt{}, err
		}
	}
	result, err := p.sender.SendEmail(ctx, &sesv2.SendEmailInput{
		FromEmailAddress: aws.String(p.from),
		Destination:      &sestypes.Destination{ToAddresses: []string{recipient}},
		Content: &sestypes.EmailContent{Simple: &sestypes.Message{
			Subject: &sestypes.Content{Data: aws.String(message.Subject), Charset: aws.String("UTF-8")},
			Body:    &sestypes.Body{Text: &sestypes.Content{Data: aws.String(message.Body), Charset: aws.String("UTF-8")}},
		}},
		EmailTags: []sestypes.MessageTag{{Name: aws.String("delivery_id"), Value: aws.String(message.DeliveryID)}},
	})
	if err != nil {
		return ProviderReceipt{}, classifySESError(err)
	}
	if result == nil || !safeID(aws.ToString(result.MessageId)) {
		return ProviderReceipt{}, &ProviderError{Code: "PROVIDER_INVALID_RESPONSE"}
	}
	// A provider acceptance is SENT. It does not attest to mailbox delivery.
	return ProviderReceipt{ProviderMessageID: *result.MessageId, Status: DeliverySent, OccurredAt: time.Now().UTC()}, nil
}

func classifySESError(err error) error {
	var serviceErr smithy.APIError
	if errors.As(err, &serviceErr) {
		switch serviceErr.ErrorCode() {
		case "TooManyRequestsException", "ThrottlingException":
			return &ProviderError{Code: "RATE_LIMITED", Retryable: true}
		case "MessageRejected", "BadRequestException", "MailFromDomainNotVerifiedException":
			return &ProviderError{Code: "PROVIDER_REJECTED"}
		case "AccountSuspendedException", "SendingPausedException", "AccessDeniedException":
			return &ProviderError{Code: "PROVIDER_AUTH_FAILED"}
		}
	}
	// SES SendEmail has no idempotency token. A transport failure after the
	// provider accepted the message is ambiguous, so don't resend it blindly.
	return &ProviderError{Code: "PROVIDER_RESULT_UNKNOWN"}
}
