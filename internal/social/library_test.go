package social

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestSocialLibraryHTTPBoundsAndRequestPrecondition(t *testing.T) {
	service := testService(t)
	viewer := socialActorFor("customer-synthetic-001", "CUSTOMER", false)
	owner := socialActorFor("customer-private-001", "CUSTOMER", false)
	follow, _, _ := service.Follow(viewer, "library-http-request-0001", owner.Subject)
	handler, _ := NewHandler(service)
	inbox := socialRequest(t, handler, http.MethodGet, "/v1/social/follow-requests?limit=1", "", owner.Subject, "CUSTOMER", false, "", "")
	if inbox.Code != http.StatusOK || inbox.Header().Get("Cache-Control") != "no-store" || !strings.Contains(inbox.Body.String(), follow.ID) {
		t.Fatalf("inboxHTTP %d %s", inbox.Code, inbox.Body.String())
	}
	for _, path := range []string{"/v1/social/follow-requests?limit=51", "/v1/social/collections?limit=0", "/v1/social/collections?cursor=malformed"} {
		response := socialRequest(t, handler, http.MethodGet, path, "", owner.Subject, "CUSTOMER", false, "", "")
		if response.Code != http.StatusUnprocessableEntity {
			t.Fatalf("unbounded/malformed read %s %d", path, response.Code)
		}
	}
	invalid := socialRequest(t, handler, http.MethodPost, "/v1/social/follow-requests/"+viewer.Subject+"/accept", "", owner.Subject, "CUSTOMER", false, "library-http-accept-001", "unquoted")
	if invalid.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid precondition accepted %d", invalid.Code)
	}
	accepted := socialRequest(t, handler, http.MethodPost, "/v1/social/follow-requests/"+viewer.Subject+"/accept", "", owner.Subject, "CUSTOMER", false, "library-http-accept-001", `"`+follow.ID+`"`)
	if accepted.Code != http.StatusOK {
		t.Fatalf("request accept %d %s", accepted.Code, accepted.Body.String())
	}
	replay := socialRequest(t, handler, http.MethodPost, "/v1/social/follow-requests/"+viewer.Subject+"/accept", "", owner.Subject, "CUSTOMER", false, "library-http-accept-001", `"`+follow.ID+`"`)
	if replay.Code != http.StatusOK || replay.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("request stable replay %d %s", replay.Code, replay.Body.String())
	}
}

func TestCollectionReadPaginationScopeAndLiveVisibility(t *testing.T) {
	service := testService(t)
	viewer := socialActorFor("customer-synthetic-001", "CUSTOMER", false)
	owner := socialActorFor("customer-private-001", "CUSTOMER", false)
	collection, _, _ := service.CreateCollection(viewer, "library-create-collection-01", "Saved neighbourhood")
	_, _, _ = service.CreateCollection(viewer, "library-create-collection-02", "Another collection")
	page, err := service.Collections(viewer, "", 1)
	if err != nil || len(page.Items) != 1 || page.NextCursor == "" {
		t.Fatalf("collection page %+v %v", page, err)
	}
	next, err := service.Collections(viewer, page.NextCursor, 1)
	if err != nil || len(next.Items) != 1 || next.Items[0].ID == page.Items[0].ID {
		t.Fatalf("next %+v %v", next, err)
	}
	other := viewer
	other.Subject = owner.Subject
	if _, err = service.Collections(other, page.NextCursor, 1); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("cross-owner cursor %v", err)
	}
	if _, err = service.CollectionContent(other, collection.ID, "", 20); !errors.Is(err, ErrNotFound) {
		t.Fatalf("private collection leaked %v", err)
	}
	_, _, _ = service.Follow(viewer, "library-follow-private-01", owner.Subject)
	_, _, _ = service.AcceptFollow(owner, "library-accept-private-01", viewer.Subject)
	_, _, _ = service.SetCollectionPost(viewer, "library-add-private-01", collection.ID, "social-post-private-001", true)
	_, _, _ = service.SetCollectionPost(viewer, "library-add-public-01", collection.ID, "social-post-public-001", true)
	content, err := service.CollectionContent(viewer, collection.ID, "", 1)
	if err != nil || len(content.Items) != 1 || content.NextCursor == "" {
		t.Fatalf("content %+v %v", content, err)
	}
	_, _, _ = service.SetRelationship(owner, "library-revoke-follower-01", viewer.Subject, "BLOCK")
	content, err = service.CollectionContent(viewer, collection.ID, "", 20)
	if err != nil || len(content.Items) != 1 || content.Items[0].ID != "social-post-public-001" {
		t.Fatalf("revoked private post leaked %+v %v", content, err)
	}
	replay, replayed, err := service.SetCollectionPost(viewer, "library-add-private-01", collection.ID, "social-post-private-001", true)
	if err != nil || !replayed || len(replay.PostIDs) != 1 || replay.PostIDs[0] != "social-post-public-001" {
		t.Fatalf("write replay leaked stale ids %+v %v", replay, err)
	}
	if _, _, err = service.SetCollectionPost(viewer, "library-remove-revoked-01", collection.ID, "social-post-private-001", false); err != nil {
		t.Fatalf("owner cannot remove revoked saved reference %v", err)
	}
	if _, err = service.CollectionContent(viewer, collection.ID, page.NextCursor, 1); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("cursor resource not bound %v", err)
	}
	if _, err = service.Collections(viewer, "", 51); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal("unbounded page accepted")
	}
}

func TestFollowInboxRequestIdentityReplayAndRevocation(t *testing.T) {
	service := testService(t)
	viewer := socialActorFor("customer-synthetic-001", "CUSTOMER", false)
	owner := socialActorFor("customer-private-001", "CUSTOMER", false)
	follow, _, _ := service.Follow(viewer, "inbox-request-create-01", owner.Subject)
	page, err := service.FollowRequests(owner, "", 20)
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != follow.ID || page.Items[0].FollowerID != viewer.Subject {
		t.Fatalf("inbox %+v %v", page, err)
	}
	if other, _ := service.FollowRequests(viewer, "", 20); len(other.Items) != 0 {
		t.Fatal("another person's follow requests leaked")
	}
	accepted, replayed, err := service.AcceptFollowRequest(owner, "inbox-accept-stable-01", viewer.Subject, follow.ID)
	if err != nil || replayed || accepted.Status != "ACCEPTED" {
		t.Fatalf("accept %+v %v %v", accepted, replayed, err)
	}
	if _, replayed, err = service.AcceptFollowRequest(owner, "inbox-accept-stable-01", viewer.Subject, follow.ID); err != nil || !replayed {
		t.Fatalf("lost ACK replay %v %v", replayed, err)
	}
	if page, _ = service.FollowRequests(owner, "", 20); len(page.Items) != 0 {
		t.Fatal("accepted request retained in inbox")
	}
	_, _, _ = service.SetRelationship(owner, "inbox-block-stale-request", viewer.Subject, "BLOCK")
	if _, _, err = service.AcceptFollowRequest(owner, "inbox-accept-stable-01", viewer.Subject, follow.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked replay revived follow %v", err)
	}
	_, _, _ = service.SetRelationship(owner, "inbox-unblock-for-new-request", viewer.Subject, "NONE")
	newRequest, _, _ := service.Follow(viewer, "inbox-request-new-cycle", owner.Subject)
	if newRequest.ID == follow.ID {
		t.Fatal("new follow cycle reused identity")
	}
	if _, _, err = service.AcceptFollowRequest(owner, "inbox-old-stale-ui-key", viewer.Subject, follow.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale inbox accepted a new request %v", err)
	}
	if current, _ := service.Profile(viewer, owner.Subject); current.Relationship != "PENDING" {
		t.Fatalf("new request was accepted %+v", current)
	}
}
