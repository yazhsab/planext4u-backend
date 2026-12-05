package adminops

import (
	"context"
	"errors"
	"testing"
	"time"
)

type authorizerFunc func(context.Context, string, Principal, Change) (Principal, error)

func (f authorizerFunc) Authorize(ctx context.Context, phase string, p Principal, c Change) (Principal, error) {
	return f(ctx, phase, p, c)
}

func TestConfiguredAuthorizationNeverFallsBackOnUnavailablePolicy(t *testing.T) {
	p := Principal{SubjectID: "subject-001", TenantID: "tenant-001", Country: "IN", Capabilities: map[string]bool{CapabilityPolicy: true}, AuthenticatedAt: time.Now(), AuthMethods: []string{"webauthn"}}
	var state authorizationState
	state.set(nil)
	if _, err := state.check(context.Background(), "SUBMIT", p, Change{}); !errors.Is(err, ErrForbidden) {
		t.Fatal(err)
	}
	state.set(authorizerFunc(func(_ context.Context, _ string, p Principal, _ Change) (Principal, error) {
		return p, errors.New("policy database unavailable")
	}))
	for _, phase := range []string{"SUBMIT", "APPROVE", "REJECT", "DISPATCH", "LIST", "READ", "AUDIT"} {
		if _, err := state.check(context.Background(), phase, p, Change{}); !errors.Is(err, ErrAuthorizationUnavailable) {
			t.Fatal(phase, err)
		}
	}
	state.set(authorizerFunc(func(_ context.Context, _ string, p Principal, _ Change) (Principal, error) {
		p.Country = "NG"
		return p, nil
	}))
	if _, err := state.check(context.Background(), "DISPATCH", p, Change{}); !errors.Is(err, ErrForbidden) {
		t.Fatal("authorizer changed trusted scope", err)
	}
	state.set(authorizerFunc(func(_ context.Context, _ string, p Principal, _ Change) (Principal, error) {
		p.AuthenticatedAt = time.Now().Add(time.Hour)
		p.AuthMethods = []string{"password"}
		p.Capabilities = map[string]bool{}
		return p, nil
	}))
	actual, err := state.check(context.Background(), "APPROVE", p, Change{})
	if err != nil || !actual.AuthenticatedAt.Equal(p.AuthenticatedAt) || actual.AuthMethods[0] != "webauthn" || actual.Capabilities[CapabilityPolicy] {
		t.Fatal("live decision rewrote authentication or stale capabilities survived", actual, err)
	}
}
