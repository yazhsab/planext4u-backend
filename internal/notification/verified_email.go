package notification

import (
	"context"
	"net/mail"
	"strings"

	"firebase.google.com/go/v4/auth"
)

type firebaseUserLookup interface {
	GetUser(context.Context, string) (*auth.UserRecord, error)
}

func plainMailbox(value string) bool {
	if len(value) > 254 || strings.ContainsAny(value, "\r\n\x00") {
		return false
	}
	address, err := mail.ParseAddress(value)
	return err == nil && address.Name == "" && address.Address == value
}

// Resolve email from the current identity authority, never from message data or
// a previously captured address. Both email providers use the same checks.
func verifiedEmailRecipient(ctx context.Context, users firebaseUserLookup, message ProviderMessage) (string, error) {
	a, ok := ctx.Value(admissionContextKey{}).(recipientAdmission)
	if !ok || a.firebaseSubject == nil || a.check == nil || users == nil {
		return "", ErrAuthorityUnavailable
	}
	if a.tenant != message.TenantID || a.country != "IN" || a.subject != message.RecipientRef {
		return "", &recipientDeniedError{reason: "RECIPIENT_SCOPE_MISMATCH"}
	}
	if !uuidPattern.MatchString(message.DeliveryID) || len(message.Subject) == 0 || len(message.Subject) > 240 ||
		strings.ContainsAny(message.Subject, "\r\n\x00") || len(message.Body) == 0 || len(message.Body) > 32_000 {
		return "", &ProviderError{Code: "INVALID_MESSAGE"}
	}
	uid, err := a.firebaseSubject(ctx)
	if err != nil {
		return "", ErrAuthorityUnavailable
	}
	if uid == "" {
		return "", &recipientDeniedError{reason: "VERIFIED_EMAIL_UNAVAILABLE"}
	}
	user, err := users.GetUser(ctx, uid)
	if auth.IsUserNotFound(err) {
		return "", &recipientDeniedError{reason: "VERIFIED_EMAIL_UNAVAILABLE"}
	}
	if err != nil {
		return "", ErrAuthorityUnavailable
	}
	if user == nil || user.UserInfo == nil || user.UID != uid || user.Disabled || !user.EmailVerified || !plainMailbox(user.Email) {
		return "", &recipientDeniedError{reason: "VERIFIED_EMAIL_UNAVAILABLE"}
	}
	// Contactability can change during Firebase lookup. Check it again with the
	// same authority transaction before dispatching to either external provider.
	if err := providerAdmission(ctx, DeviceEndpoint{TenantID: a.tenant, Country: a.country, SubjectID: a.subject}); err != nil {
		return "", err
	}
	return user.Email, nil
}
