package identity

import (
	"context"
	"time"

	"firebase.google.com/go/v4/auth"
)

type firebaseTokenClient interface {
	VerifyIDTokenAndCheckRevoked(context.Context, string) (*auth.Token, error)
}

// FirebaseProviderVerifier keeps the Firebase UID as the provider subject.
// Roles and the country remain owned by the platform account repository.
type FirebaseProviderVerifier struct {
	client  firebaseTokenClient
	timeout time.Duration
}

func NewFirebaseProviderVerifier(client *auth.Client, timeout time.Duration) (*FirebaseProviderVerifier, error) {
	if client == nil || timeout <= 0 || timeout > 15*time.Second {
		return nil, ErrInvalidConfiguration
	}
	return &FirebaseProviderVerifier{client: client, timeout: timeout}, nil
}

func (v *FirebaseProviderVerifier) Verify(ctx context.Context, provider, idToken string) (ProviderIdentity, error) {
	if provider != "firebase" || !validOpaqueToken(idToken, 8, 8192) {
		return ProviderIdentity{}, ErrProviderRejected
	}
	ctx, cancel := context.WithTimeout(ctx, v.timeout)
	defer cancel()
	token, err := v.client.VerifyIDTokenAndCheckRevoked(ctx, idToken)
	if err != nil {
		if auth.IsIDTokenInvalid(err) || auth.IsIDTokenExpired(err) || auth.IsIDTokenRevoked(err) ||
			auth.IsUserDisabled(err) || auth.IsUserNotFound(err) {
			return ProviderIdentity{}, ErrProviderRejected
		}
		return ProviderIdentity{}, ErrProviderUnavailable
	}
	if token == nil || token.Firebase.Tenant != "" || !validSafeIdentifier(token.UID, 128) {
		return ProviderIdentity{}, ErrProviderRejected
	}
	switch token.Firebase.SignInProvider {
	case "password", "phone", "google.com", "apple.com":
		return ProviderIdentity{Provider: "firebase", Subject: token.UID}, nil
	default:
		return ProviderIdentity{}, ErrProviderRejected
	}
}

// Route Firebase tokens to the authoritative project when configured. Never
// retry a rejected Firebase token against a different verifier.
func WithFirebaseVerifier(firebase, fallback ProviderVerifier) ProviderVerifier {
	return firebaseProviderRoute{firebase: firebase, fallback: fallback}
}

type firebaseProviderRoute struct {
	firebase, fallback ProviderVerifier
}

func (r firebaseProviderRoute) Verify(ctx context.Context, provider, token string) (ProviderIdentity, error) {
	if provider == "firebase" && r.firebase != nil {
		return r.firebase.Verify(ctx, provider, token)
	}
	if r.fallback != nil {
		return r.fallback.Verify(ctx, provider, token)
	}
	return ProviderIdentity{}, ErrProviderRejected
}
