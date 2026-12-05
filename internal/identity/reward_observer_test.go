package identity

import (
	"context"
	"testing"
)

func TestRewardObserverRunsOnlyAfterCommittedIdentityOperationsAndCannotUndoThem(t *testing.T) {
	f := newServiceFixture(t)
	var events []bool
	f.service.SetRewardObserver(func(ctx context.Context, trusted TrustedIdentity, onboarding bool) {
		if _, _, e := f.service.Principal(ctx, trusted); e != nil {
			t.Fatal("observer ran before session commit", e)
		}
		events = append(events, onboarding)
	})
	auth := f.exchange(t, "reward-observer-customer", "reward-observer-device")
	trusted := trustedFor(auth)
	if len(events) != 1 || events[0] {
		t.Fatal(events)
	}
	if _, e := f.service.UpdateProfile(context.Background(), trusted, ProfileUpdate{DisplayName: "Synthetic Customer", Locale: "en", TimeZone: "Asia/Kolkata", Version: auth.Profile.Version}); e != nil {
		t.Fatal(e)
	}
	if len(events) != 2 || !events[1] {
		t.Fatal(events)
	}
	f.service.SetRequiredConsentValidator(func(context.Context, TrustedIdentity, ConsentPurpose, string) error { return nil })
	if _, e := f.service.RecordConsent(context.Background(), trusted, ConsentUpdate{Purpose: ConsentTermsOfService, PolicyVersion: "terms-v1", Granted: true}); e != nil {
		t.Fatal(e)
	}
	if len(events) != 3 || !events[2] {
		t.Fatal(events)
	}
	if _, e := f.service.RecordConsent(context.Background(), trusted, ConsentUpdate{Purpose: ConsentAnalytics, PolicyVersion: "optional-v1", Granted: false}); e != nil {
		t.Fatal(e)
	}
	if len(events) != 3 {
		t.Fatal("optional analytics affected reward trigger", events)
	}
	if _, e := f.service.UpdateProfile(context.Background(), trusted, ProfileUpdate{DisplayName: "", Version: 1}); e == nil {
		t.Fatal("invalid profile accepted")
	}
	if len(events) != 3 {
		t.Fatal("uncommitted profile triggered reward")
	}
	f.service.SetRewardObserver(func(context.Context, TrustedIdentity, bool) { panic("synthetic observer outage") })
	if _, e := f.service.Refresh(context.Background(), auth.Tokens.RefreshToken); e != nil {
		t.Fatal("reward outage changed committed authentication", e)
	}
}
