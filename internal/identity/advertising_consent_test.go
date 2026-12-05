package identity

import (
	"context"
	"testing"
)

func TestAdvertisingConsentIsOptionalIndependentAndRevocable(t *testing.T) {
	f := newServiceFixture(t)
	auth := f.exchange(t, "provider-advertising-consent", "device-advertising-consent")
	trusted := trustedFor(auth)
	for i, granted := range []bool{true, false} {
		c, e := f.service.RecordConsent(context.Background(), trusted, ConsentUpdate{Purpose: ConsentAdvertising, Granted: granted, PolicyVersion: "advertising-v1"})
		if e != nil || c.Granted != granted || c.Version != int64(i+1) {
			t.Fatal(c, e)
		}
	}
	consents, e := f.service.Consents(context.Background(), trusted)
	if e != nil || len(consents) != 1 || consents[0].Purpose != ConsentAdvertising || consents[0].Granted {
		t.Fatal(consents, e)
	}
	if _, e = f.service.Authorize(context.Background(), trusted, RoleCustomer); e != nil {
		t.Fatal("advertising opt-out blocked ordinary account use", e)
	}
}
