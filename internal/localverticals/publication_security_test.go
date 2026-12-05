package localverticals

import (
	"errors"
	"testing"
	"time"
)

func TestHomePublishRefreshesVerificationAndBindsOwnerScope(t *testing.T) {
	now := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	service := localTestService(t, func() time.Time { return now })
	owner := localActor("customer-owner-001")
	draft, _, err := service.CreateHome(owner, "home-revocation-create-001", HomeListingRequest{Title: "Verified owner home", PropertyType: "HOUSE", Purpose: "SALE", Locality: "Chennai", AreaSqFt: 1000, Price: Money{AmountMinor: 100000000, Currency: "INR"}})
	if err != nil || !draft.KYCVerified {
		t.Fatalf("draft: %+v %v", draft, err)
	}
	delete(service.verified, owner.Subject)
	if _, _, err := service.PublishHome(owner, "home-revocation-publish-01", draft.ID, draft.Revision); !errors.Is(err, ErrForbidden) {
		t.Fatalf("revoked authority accepted stale listing snapshot: %v", err)
	}
	service.verified[owner.Subject] = true
	cross := owner
	cross.Country = "NG"
	if _, _, err := service.PublishHome(cross, "home-revocation-publish-02", draft.ID, draft.Revision); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-country owner mutation: %v", err)
	}
	published, replay, err := service.PublishHome(owner, "home-revocation-publish-01", draft.ID, draft.Revision)
	if err != nil || replay || published.Status != "ACTIVE" {
		t.Fatalf("authoritative verification did not permit retry: %+v %v", published, err)
	}
	if _, _, err := service.PublishHome(owner, "home-revocation-publish-01", draft.ID, draft.Revision+1); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("changed revision replay: %v", err)
	}
}

func TestClassifiedExpiryIsEnforcedBeforeRetentionAndCannotBypassModeration(t *testing.T) {
	now := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	service := localTestService(t, func() time.Time { return now })
	owner, buyer := localActor("customer-owner-001"), localActor("customer-buyer-001")
	listing, _, err := service.CreateClassified(owner, "expiry-contact-create-001", ClassifiedRequest{Category: "FURNITURE", Title: "Solid dining table", Description: "Well maintained dining table", Locality: "Chennai", Price: Money{Currency: "INR"}, Contact: "+919999999999"})
	if err != nil {
		t.Fatal(err)
	}
	now = listing.ExpiresAt
	if _, err := service.RevealContact(buyer, listing.ID, ContactRequest{Channel: "PHONE", Consent: true}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expired contact disclosed before retention: %v", err)
	}
	if _, err := service.Classified(buyer, listing.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired listing visible before browse/retention: %v", err)
	}
	expired, err := service.Classified(owner, listing.ID)
	if err != nil || expired.Status != "EXPIRED" {
		t.Fatalf("owner expiration state: %+v %v", expired, err)
	}
	for _, status := range []string{"PENDING_REVIEW", "REMOVED"} {
		service.classifieds[listing.ID].Status = status
		if _, _, err := service.RepostClassified(owner, "moderated-repost-command-01", listing.ID); !errors.Is(err, ErrConflict) {
			t.Fatalf("expired %s bypassed moderation: %v", status, err)
		}
	}
	service.classifieds[listing.ID].Status = "EXPIRED"
	reposted, _, err := service.RepostClassified(owner, "moderated-repost-command-01", listing.ID)
	if err != nil || reposted.Status != "PUBLISHED" || !reposted.ExpiresAt.After(now) {
		t.Fatalf("ordinary expired listing cannot repost: %+v %v", reposted, err)
	}
	cross := buyer
	cross.TenantID = "tenant-other-001"
	if _, err := service.RevealContact(cross, listing.ID, ContactRequest{Channel: "PHONE", Consent: true}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("cross-tenant contact disclosed: %v", err)
	}
}
