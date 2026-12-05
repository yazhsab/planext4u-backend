package social

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
)

type recipientMemoryIdentity struct {
	mu     sync.RWMutex
	active map[string]bool
	failed bool
}

func (a *recipientMemoryIdentity) check(_ context.Context, actor Actor, id string) (bool, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.failed {
		return false, errors.New("identity source unavailable")
	}
	return a.active[actor.TenantID+":"+actor.Country+":"+id], nil
}
func (a *recipientMemoryIdentity) set(actor Actor, id string, yes bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.active[actor.TenantID+":"+actor.Country+":"+id] = yes
}
func recipientFixture(t *testing.T) (*Service, *recipientMemoryIdentity, Actor) {
	t.Helper()
	s := testService(t)
	a := &recipientMemoryIdentity{active: map[string]bool{}}
	viewer := socialActorFor("customer-synthetic-001", "CUSTOMER", false)
	for id := range s.profiles {
		a.set(viewer, id, true)
	}
	if err := s.SetRecipientIdentityAuthority(a.check); err != nil {
		t.Fatal(err)
	}
	return s, a, viewer
}
func TestRecipientDirectoryPrivateAudienceInvitationAndConsent(t *testing.T) {
	s, _, viewer := recipientFixture(t)
	private := socialActorFor("customer-private-001", "CUSTOMER", false)
	page, err := s.SearchRecipients(viewer, RecipientSearchRequest{Query: "PRIVATE"})
	if err != nil || len(page.Items) != 0 {
		t.Fatal("unknown private profile was discoverable", page, err)
	}
	if _, err = s.MessagingEntry(viewer, private.Subject); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, _, err = s.OpenConversation(viewer, "recipient-private-raw-request", private.Subject); !errors.Is(err, ErrNotFound) {
		t.Fatal("raw ID bypassed discovery privacy", err)
	}
	follow, _, err := s.Follow(viewer, "recipient-private-follow-001", private.Subject)
	if err != nil || follow.Status != "PENDING" {
		t.Fatal(follow, err)
	}
	if _, err = s.MessagingEntry(viewer, private.Subject); !errors.Is(err, ErrNotFound) {
		t.Fatal("pending follow exposed private recipient", err)
	}
	if _, _, err = s.AcceptFollow(private, "recipient-private-accept-follow", viewer.Subject); err != nil {
		t.Fatal(err)
	}
	entry, err := s.MessagingEntry(viewer, private.Subject)
	if err != nil || entry.MessagingAction != RecipientRequestMessage {
		t.Fatal(entry, err)
	}
	c, _, err := s.OpenConversation(viewer, "recipient-private-open-001", private.Subject)
	if err != nil || c.Status != "REQUESTED" {
		t.Fatal(c, err)
	}
	if _, _, err = s.SendMessage(viewer, "recipient-before-accept-001", c.ID, SendMessageRequest{Body: "Synthetic not sent"}); !errors.Is(err, ErrForbidden) {
		t.Fatal("request bypassed recipient consent", err)
	}
	incoming, err := s.MessagingEntry(private, viewer.Subject)
	if err != nil || incoming.MessagingAction != RecipientAcceptRequest || incoming.ConversationID != c.ID {
		t.Fatal(incoming, err)
	}
	accepted, _, err := s.AcceptConversation(private, "recipient-consensual-accept", c.ID)
	if err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal(accepted, err)
	}
	if replay, wasReplay, replayErr := s.AcceptConversation(private, "recipient-consensual-accept", c.ID); replayErr != nil || !wasReplay || replay.ID != c.ID {
		t.Fatal("accepted request lost idempotent acknowledgment", replay, wasReplay, replayErr)
	}
	s.mu.Lock()
	delete(s.follows, relationKey(viewer.Subject, private.Subject))
	s.mu.Unlock()
	entry, err = s.MessagingEntry(viewer, private.Subject)
	if err != nil || entry.MessagingAction != RecipientMessage {
		t.Fatal("accepted conversation consent was replaced by follow inference", entry, err)
	}
}
func TestRecipientDirectoryKeepsMuteSemanticsAndHonorsCurrentActiveAndBlocks(t *testing.T) {
	s, authority, viewer := recipientFixture(t)
	peer := socialActorFor("customer-public-001", "CUSTOMER", false)
	if _, _, err := s.SetRelationship(viewer, "recipient-viewer-feed-mute", peer.Subject, "MUTE"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SetRelationship(peer, "recipient-peer-feed-mute", viewer.Subject, "MUTE"); err != nil {
		t.Fatal(err)
	}
	entry, err := s.MessagingEntry(viewer, peer.Subject)
	if err != nil || entry.Relationship != "MUTED" || entry.MessagingAction != RecipientRequestMessage {
		t.Fatal("feed mute became a messaging ban", entry, err)
	}
	c, _, err := s.OpenConversation(viewer, "recipient-muted-request-001", peer.Subject)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.AcceptConversation(peer, "recipient-muted-accept-001", c.ID); err != nil {
		t.Fatal(err)
	}
	authority.set(viewer, peer.Subject, false)
	if _, err = s.MessagingEntry(viewer, peer.Subject); !errors.Is(err, ErrNotFound) {
		t.Fatal("inactive peer detail leaked", err)
	}
	if _, _, err = s.OpenConversation(viewer, "recipient-muted-request-001", peer.Subject); !errors.Is(err, ErrNotFound) {
		t.Fatal("cached receipt bypassed live identity", err)
	}
	if _, _, err = s.SendMessage(viewer, "recipient-inactive-send-001", c.ID, SendMessageRequest{Body: "Synthetic blocked body"}); !errors.Is(err, ErrNotFound) {
		t.Fatal("raw conversation bypassed inactive peer", err)
	}
	authority.set(viewer, peer.Subject, true)
	if _, _, err = s.SetRelationship(peer, "recipient-current-block-001", viewer.Subject, "BLOCK"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.MessagingEntry(viewer, peer.Subject); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	authority.set(viewer, viewer.Subject, false)
	if _, err = s.SearchRecipients(viewer, RecipientSearchRequest{Query: "public"}); !errors.Is(err, ErrForbidden) {
		t.Fatal("inactive caller searched", err)
	}
}
func TestRecipientDirectoryKeysetLiteralQueryScopeAndMinimalProjection(t *testing.T) {
	s, authority, viewer := recipientFixture(t)
	add := func(id, handle, name string) {
		s.mu.Lock()
		s.profiles[id] = &Profile{ID: id, Handle: handle, DisplayName: name, Bio: "private-contact@example.test +919999999999", AvatarAssetID: "private-object-key", tenantID: viewer.TenantID, country: viewer.Country}
		s.mu.Unlock()
		authority.set(viewer, id, true)
	}
	add("recipient-public-a", "public_a", "Public alpha")
	add("recipient-public-b", "public_b", "Public beta")
	add("recipient-public-literal", "literal_user", "Public_% literal")
	first, err := s.SearchRecipients(viewer, RecipientSearchRequest{Query: "  PuBlic  ", Limit: 1})
	if err != nil || len(first.Items) != 1 || first.NextCursor == "" {
		t.Fatal(first, err)
	}
	add("recipient-insert-before", "aaa_before", "Public before cursor")
	seen := map[string]bool{first.Items[0].ProfileID: true}
	cursor := first.NextCursor
	for cursor != "" {
		next, e := s.SearchRecipients(viewer, RecipientSearchRequest{Query: "public", Cursor: cursor, Limit: 1})
		if e != nil {
			t.Fatal(e)
		}
		for _, entry := range next.Items {
			if seen[entry.ProfileID] || entry.ProfileID == "recipient-insert-before" {
				t.Fatal("keyset repeated or backtracked", entry)
			}
			seen[entry.ProfileID] = true
		}
		cursor = next.NextCursor
	}
	for _, request := range []RecipientSearchRequest{{Query: "private", Cursor: first.NextCursor}, {Query: "public", Cursor: "not-base64"}, {Query: "public", Limit: 31}, {Query: "x"}, {Query: "buyer@example.test"}, {Query: "+91 9999999999"}, {Query: "public\nname"}, {Query: strings.Repeat("x", 65)}} {
		if _, e := s.SearchRecipients(viewer, request); !errors.Is(e, ErrInvalidRequest) {
			t.Fatal("unbounded, cross-query or contact lookup accepted", request, e)
		}
	}
	other := viewer
	other.Subject = "customer-public-001"
	if _, err = s.SearchRecipients(other, RecipientSearchRequest{Query: "public", Cursor: first.NextCursor}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal("cursor crossed viewer", err)
	}
	literal, err := s.SearchRecipients(viewer, RecipientSearchRequest{Query: "public_%"})
	if err != nil || len(literal.Items) != 1 || literal.Items[0].ProfileID != "recipient-public-literal" {
		t.Fatal("SQL wildcard intent became broad enumeration", literal, err)
	}
	encoded, _ := json.Marshal(literal)
	for _, secret := range []string{"private-contact", "9999999999", "private-object", "bio", "avatar_asset_id", "follower_count", "email", "phone", "device"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatal("recipient projection leaked unrelated profile/private metadata", secret)
		}
	}
	if _, err = s.MessagingEntry(viewer, viewer.Subject); !errors.Is(err, ErrNotFound) {
		t.Fatal("self was offered as recipient", err)
	}
}
func TestRecipientDirectoryFailsClosedWithoutOrDuringIdentityAuthority(t *testing.T) {
	s := testService(t)
	viewer := socialActorFor("customer-synthetic-001", "CUSTOMER", false)
	if _, err := s.SearchRecipients(viewer, RecipientSearchRequest{Query: "public"}); !errors.Is(err, ErrRecipientDiscoveryUnavailable) {
		t.Fatal(err)
	}
	s, authority, viewer := recipientFixture(t)
	authority.mu.Lock()
	authority.failed = true
	authority.mu.Unlock()
	before := len(s.conversations)
	if _, err := s.SearchRecipients(viewer, RecipientSearchRequest{Query: "public"}); !errors.Is(err, ErrRecipientDiscoveryUnavailable) {
		t.Fatal(err)
	}
	if _, _, err := s.OpenConversation(viewer, "recipient-source-outage-001", "customer-public-001"); !errors.Is(err, ErrRecipientDiscoveryUnavailable) {
		t.Fatal(err)
	}
	if len(s.conversations) != before {
		t.Fatal("source outage created conversation")
	}
}
