package localverticals

import (
	"errors"
	"testing"
	"time"
)

func TestOwnerRecoveryInquiryAndVisitDecisionsRequireActualParties(t *testing.T) {
	now := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	service := localTestService(t, func() time.Time { return now })
	owner, buyer := localActor("customer-owner-001"), localActor("customer-buyer-001")
	home, _, err := service.CreateHome(owner, "workflow-create-home-001", HomeListingRequest{Title: "Sunny three bedroom villa", PropertyType: "VILLA", Purpose: "SALE", Locality: "Adyar", Latitude: 13, Longitude: 80, AreaSqFt: 1800, Bedrooms: 3, Price: Money{AmountMinor: 10000, Currency: "INR"}})
	if err != nil {
		t.Fatal(err)
	}
	owned, err := service.OwnedHomes(owner, ActivityFilter{})
	if err != nil || len(owned.Items) != 1 || owned.Items[0].Status != "DRAFT" {
		t.Fatalf("draft recovery: %+v %v", owned, err)
	}
	if _, _, err := service.PublishHome(owner, "workflow-publish-home-001", home.ID, home.Revision); err != nil {
		t.Fatal(err)
	}
	inquiry, _, err := service.Inquire(buyer, "workflow-inquire-home-001", home.ID, "Can we view ownership papers?")
	if err != nil {
		t.Fatal(err)
	}
	visit, _, err := service.ScheduleVisit(buyer, "workflow-visit-home-0001", home.ID, now.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	inbox, err := service.Inquiries(owner, ActivityFilter{})
	if err != nil || len(inbox.Items) != 1 || !hasAction(inbox.Items[0].AllowedActions, "ANSWERED") {
		t.Fatalf("inbox: %+v %v", inbox, err)
	}
	outsider := localActor("customer-outsider-001")
	hidden, err := service.Inquiries(outsider, ActivityFilter{})
	if err != nil || len(hidden.Items) != 0 {
		t.Fatalf("foreign inbox: %+v %v", hidden, err)
	}
	cross := owner
	cross.Country = "NG"
	if _, _, err := service.TransitionInquiry(cross, "workflow-cross-inquiry01", inquiry.ID, 1, ActivityTransition{Status: "CLOSED"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-country mutation: %v", err)
	}
	if _, _, err := service.TransitionInquiry(buyer, "workflow-self-answer01", inquiry.ID, 1, ActivityTransition{Status: "ANSWERED", Response: "I cannot answer as owner"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("buyer answered: %v", err)
	}
	answer, replay, err := service.TransitionInquiry(owner, "workflow-owner-answer01", inquiry.ID, 1, ActivityTransition{Status: "ANSWERED", Response: "Ownership papers will be available"})
	if err != nil || replay || answer.Revision != 2 {
		t.Fatalf("answer: %+v %v %v", answer, replay, err)
	}
	if _, replay, err := service.TransitionInquiry(owner, "workflow-owner-answer01", inquiry.ID, 1, ActivityTransition{Status: "ANSWERED", Response: "Ownership papers will be available"}); err != nil || !replay {
		t.Fatalf("answer replay: %v %v", replay, err)
	}
	if _, _, err := service.TransitionVisit(buyer, "workflow-self-confirm01", visit.ID, 1, ActivityTransition{Status: "CONFIRMED"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("self confirmed: %v", err)
	}
	confirmed, _, err := service.TransitionVisit(owner, "workflow-owner-confirm1", visit.ID, 1, ActivityTransition{Status: "CONFIRMED"})
	if err != nil || confirmed.Revision != 2 {
		t.Fatalf("confirm: %+v %v", confirmed, err)
	}
	if _, _, err := service.TransitionVisit(owner, "workflow-early-complete1", visit.ID, 2, ActivityTransition{Status: "COMPLETED"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("early complete: %v", err)
	}
	service.mu.Lock()
	service.verified[owner.Subject] = false
	service.mu.Unlock()
	if _, _, err := service.TransitionVisit(buyer, "workflow-buyer-cancel01", visit.ID, 2, ActivityTransition{Status: "CANCELLED"}); err != nil {
		t.Fatalf("cancel after revocation: %v", err)
	}
}
func TestWorkflowCursorsBindScopeAndKind(t *testing.T) {
	actor := localActor("customer-owner-001")
	cursor := activityNext(actor, "inquiries", time.Now().UTC(), "inquiry-001")
	if _, _, err := activityBounds(actor, "inquiries", ActivityFilter{Cursor: cursor}); err != nil {
		t.Fatal(err)
	}
	other := actor
	other.Subject = "customer-other-001"
	if _, _, err := activityBounds(other, "inquiries", ActivityFilter{Cursor: cursor}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("cursor scope: %v", err)
	}
	if _, _, err := activityBounds(actor, "visits", ActivityFilter{Cursor: cursor}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("cursor kind: %v", err)
	}
}
