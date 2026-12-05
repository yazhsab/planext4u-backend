package localverticals

import (
	"errors"
	"testing"
	"time"
)

func TestOwnerEditsRequireRevisionOwnershipAndCannotRestoreWithdrawal(t *testing.T) {
	now := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	service := localTestService(t, func() time.Time { return now })
	owner, buyer := localActor("customer-owner-001"), localActor("customer-buyer-001")
	input := HomeListingRequest{Title: "Sunny garden house", PropertyType: "HOUSE", Purpose: "SALE", Locality: "Adyar", Latitude: 13, Longitude: 80, AreaSqFt: 1200, Bedrooms: 2, Price: Money{100000, "INR"}}
	home, _, err := service.CreateHome(owner, "owner-edit-create-001", input)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.EditHome(buyer, "owner-edit-foreign-01", home.ID, home.Revision, input); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign edit: %v", err)
	}
	input.Title = "Updated garden house"
	updated, replay, err := service.EditHome(owner, "owner-edit-command-01", home.ID, 1, input)
	if err != nil || replay || updated.Revision != 2 || updated.Title != input.Title {
		t.Fatalf("edit: %+v %v %v", updated, replay, err)
	}
	if _, replay, err := service.EditHome(owner, "owner-edit-command-01", home.ID, 1, input); err != nil || !replay {
		t.Fatalf("edit replay: %v %v", replay, err)
	}
	if _, _, err := service.EditHome(owner, "owner-edit-stale-key01", home.ID, 1, input); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale edit: %v", err)
	}
	closed, _, err := service.WithdrawHome(owner, "owner-withdraw-key-01", home.ID, 2)
	if err != nil || closed.Status != "CLOSED" || len(closed.AllowedActions) != 0 {
		t.Fatalf("withdraw: %+v %v", closed, err)
	}
	if _, _, err := service.PublishHome(owner, "owner-restore-home-01", home.ID, closed.Revision); !errors.Is(err, ErrConflict) {
		t.Fatalf("closed published: %v", err)
	}
}
func TestClassifiedEditKeepsModerationExpiryAndPaidDeadlines(t *testing.T) {
	now := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	service := localTestService(t, func() time.Time { return now })
	owner := localActor("customer-owner-001")
	request := ClassifiedRequest{Category: "FURNITURE", Title: "Wooden garden table", Description: "A cared for wooden garden table", Price: Money{10000, "INR"}, Locality: "Adyar", Contact: "+919876543210"}
	ad, _, err := service.CreateClassified(owner, "owner-create-ad-key01", request)
	if err != nil {
		t.Fatal(err)
	}
	service.classifieds[ad.ID].Status = "PENDING_REVIEW"
	service.classifieds[ad.ID].ReportCount = 3
	expiry := ad.ExpiresAt
	request.Contact = ""
	request.Title = "Updated wooden garden table"
	edited, _, err := service.EditClassified(owner, "owner-edit-ad-key001", ad.ID, ad.Revision, request)
	if err != nil || edited.Status != "PENDING_REVIEW" || edited.ReportCount != 3 || edited.ExpiresAt != expiry || edited.ContactMasked != ad.ContactMasked {
		t.Fatalf("edit bypassed authority: %+v %v", edited, err)
	}
	removed, _, err := service.WithdrawClassified(owner, "owner-withdraw-ad-001", ad.ID, edited.Revision)
	if err != nil || removed.Status != "WITHDRAWN" {
		t.Fatalf("withdraw: %+v %v", removed, err)
	}
	now = expiry.Add(time.Hour)
	if _, _, err := service.RepostClassified(owner, "owner-repost-ad-key01", ad.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("withdrawn repost: %v", err)
	}
	if _, _, err := service.EditClassified(owner, "owner-edit-withdraw01", ad.ID, removed.Revision, request); !errors.Is(err, ErrConflict) {
		t.Fatalf("withdrawn edited: %v", err)
	}
}
