package identity

import (
	"context"
	"errors"
	"testing"
	"time"

	"firebase.google.com/go/v4/auth"
)

type firebaseCheck func(context.Context, string) (*auth.Token, error)

func (fn firebaseCheck) VerifyIDTokenAndCheckRevoked(ctx context.Context, token string) (*auth.Token, error) {
	return fn(ctx, token)
}

func TestFirebaseProviderKeepsStableUIDAndNeverFallsBack(t *testing.T) {
	t.Parallel()
	for _, method := range []string{"password", "phone", "google.com", "apple.com", "anonymous", "custom", "tenant"} {
		t.Run(method, func(t *testing.T) {
			verifier := &FirebaseProviderVerifier{timeout: time.Second, client: firebaseCheck(func(ctx context.Context, token string) (*auth.Token, error) {
				if _, ok := ctx.Deadline(); !ok || token != "signed-fixture" {
					t.Fatal("expected a bounded revocation-aware token check")
				}
				claims := &auth.Token{UID: "firebase-uid", Firebase: auth.FirebaseInfo{SignInProvider: method}, Claims: map[string]any{"roles": []string{"ADMIN"}}}
				if method == "tenant" {
					claims.Firebase = auth.FirebaseInfo{SignInProvider: "password", Tenant: "other-tenant"}
				}
				return claims, nil
			})}
			fallback := &staticProviderVerifier{}
			got, err := WithFirebaseVerifier(verifier, fallback).Verify(context.Background(), "firebase", "signed-fixture")
			switch method {
			case "anonymous", "custom", "tenant":
				if !errors.Is(err, ErrProviderRejected) || got != (ProviderIdentity{}) {
					t.Fatalf("unsupported credential = %+v, %v", got, err)
				}
			default:
				if err != nil || got != (ProviderIdentity{Provider: "firebase", Subject: "firebase-uid"}) {
					t.Fatalf("verified principal = %+v, %v", got, err)
				}
			}
		})
	}
}
