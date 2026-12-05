package identity

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestDeletionDeadlineDeniesAuthenticationRefreshAndProviderReentry(t *testing.T) {
	for _, state := range []string{"SCHEDULED", "CANCELLED", "COMPLETED"} {
		t.Run(state, func(t *testing.T) {
			f := newServiceFixture(t)
			first := f.exchange(t, "synthetic-deletion-provider", "synthetic-device")
			ctx := context.Background()
			due := f.clock.Now().Add(2 * time.Hour)
			_, e := f.repository.CreateDeletionRequest(ctx, DeletionRequest{ID: "deletion-synthetic", IdentityID: first.IdentityID, Status: state, RequestedAt: f.clock.Now(), EffectiveAt: due})
			if e != nil {
				t.Fatal(e)
			}
			if state != "COMPLETED" {
				if _, _, e = f.service.Principal(ctx, trustedFor(first)); e != nil {
					t.Fatal("grace/cancel denied", e)
				}
			}
			f.clock.value = due
			denied := state != "CANCELLED"
			_, _, e = f.service.Principal(ctx, trustedFor(first))
			if denied && !errors.Is(e, ErrForbidden) || !denied && e != nil {
				t.Fatal("principal boundary", e)
			}
			_, e = f.service.Refresh(ctx, first.Tokens.RefreshToken)
			if denied && !errors.Is(e, ErrForbidden) || !denied && e != nil {
				t.Fatal("refresh boundary", e)
			}
			_, e = f.service.Exchange(ctx, ExchangeInput{Provider: "local", ProviderToken: "synthetic-deletion-provider", DeviceID: "different-new-device", Country: "IN"})
			if denied && !errors.Is(e, ErrForbidden) || !denied && e != nil {
				t.Fatal("provider reentry", e)
			}
			// Another new provider identity is not confused with the deleted account.
			fresh, e := f.service.Exchange(ctx, ExchangeInput{Provider: "local", ProviderToken: "synthetic-unrelated-provider", DeviceID: "unrelated-device", Country: "IN"})
			if e != nil || fresh.IdentityID == first.IdentityID {
				t.Fatal("unrelated account scope", e)
			}
		})
	}
}

type deletionBoundaryIssuer struct{ before func(Principal) }

func (i *deletionBoundaryIssuer) Issue(p Principal) (string, time.Time, error) {
	if i.before != nil {
		i.before(p)
	}
	return "synthetic-access-token", time.Now().Add(time.Hour), nil
}
func TestDeletionCrossingTokenIssuerNeverReturnsLateAuthentication(t *testing.T) {
	for _, operation := range []string{"exchange", "refresh"} {
		t.Run(operation, func(t *testing.T) {
			f := newServiceFixture(t)
			first := f.exchange(t, "synthetic-provider-deletion-boundary", "synthetic-device")
			due := f.clock.Now().Add(time.Minute)
			_, e := f.repository.CreateDeletionRequest(context.Background(), DeletionRequest{ID: "synthetic-deletion-boundary", IdentityID: first.IdentityID, Status: "SCHEDULED", RequestedAt: f.clock.Now(), EffectiveAt: due})
			if e != nil {
				t.Fatal(e)
			}
			f.service.tokenIssuer = &deletionBoundaryIssuer{before: func(Principal) { f.clock.value = due }}
			var result Authentication
			if operation == "exchange" {
				result, e = f.service.Exchange(context.Background(), ExchangeInput{Provider: "local", ProviderToken: "synthetic-provider-deletion-boundary", DeviceID: "new-device", Country: "IN"})
			} else {
				result, e = f.service.Refresh(context.Background(), first.Tokens.RefreshToken)
			}
			if !errors.Is(e, ErrForbidden) || result.Tokens.AccessToken != "" || result.Tokens.RefreshToken != "" {
				t.Fatal("late token returned", result, e)
			}
		})
	}
}
