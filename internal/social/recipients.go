package social

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

var ErrRecipientDiscoveryUnavailable = errors.New("social recipient discovery authority unavailable")

const (
	RecipientMessage        = "MESSAGE"
	RecipientRequestMessage = "REQUEST_MESSAGE"
	RecipientAcceptRequest  = "ACCEPT_REQUEST"
	RecipientRequestPending = "REQUEST_PENDING"
	recipientPageDefault    = 20
	recipientPageMaximum    = 30
)

type RecipientSearchRequest struct {
	Query, Cursor string
	Limit         int
}
type RecipientEntry struct {
	ProfileID       string `json:"profile_id"`
	Handle          string `json:"handle"`
	DisplayName     string `json:"display_name"`
	Verified        bool   `json:"verified"`
	Relationship    string `json:"relationship"`
	MessagingAction string `json:"messaging_action"`
	ConversationID  string `json:"conversation_id,omitempty"`
}
type RecipientPage struct {
	Items      []RecipientEntry `json:"items"`
	NextCursor string           `json:"next_cursor,omitempty"`
}
type RecipientDiscovery interface {
	SearchRecipients(Actor, RecipientSearchRequest) (RecipientPage, error)
	MessagingEntry(Actor, string) (RecipientEntry, error)
}

// RecipientIdentityAuthority is installed by a trusted memory service host.
// Production uses the boolean-only identity source within its scoped SQL.
type RecipientIdentityAuthority func(context.Context, Actor, string) (bool, error)

type recipientFacts struct {
	Profile                                         Profile
	FollowStatus                                    string
	Mutual                                          bool
	Muted                                           bool // Viewer-owned feed preference; it never grants/denies messaging.
	Blocked                                         bool
	ConversationID, ConversationStatus, RequestedBy string
}

// accepted conversation consent and an explicit incoming invitation are distinct
// from permission to browse a private person's posts or enumerate their profile.
func decideRecipient(actor Actor, f recipientFacts) (RecipientEntry, bool) {
	p := f.Profile
	if p.ID == actor.Subject || p.tenantID != actor.TenantID || p.country != actor.Country || f.Blocked {
		return RecipientEntry{}, false
	}
	accepted := f.ConversationStatus == "ACCEPTED"
	incoming := f.ConversationStatus == "REQUESTED" && f.RequestedBy == p.ID
	if p.Private && f.FollowStatus != "ACCEPTED" && !accepted && !incoming {
		return RecipientEntry{}, false
	}
	relation := "NONE"
	if f.FollowStatus == "ACCEPTED" || f.FollowStatus == "PENDING" {
		relation = f.FollowStatus
	}
	if f.Muted {
		relation = "MUTED"
	}
	action, conversation := RecipientRequestMessage, ""
	switch {
	case accepted:
		action, conversation = RecipientMessage, f.ConversationID
	case incoming:
		action, conversation = RecipientAcceptRequest, f.ConversationID
	case f.ConversationStatus == "REQUESTED" && f.RequestedBy == actor.Subject:
		action, conversation = RecipientRequestPending, f.ConversationID
	case f.Mutual:
		action = RecipientMessage
	}
	return RecipientEntry{ProfileID: p.ID, Handle: p.Handle, DisplayName: p.DisplayName, Verified: p.Verified, Relationship: relation, MessagingAction: action, ConversationID: conversation}, true
}

type recipientQuery struct {
	Text                 string
	HandleOnly           bool
	Limit                int
	AfterHandle, AfterID string
	Scope                string
}
type recipientCursor struct {
	Version string `json:"v"`
	Scope   string `json:"scope"`
	Handle  string `json:"handle"`
	ID      string `json:"id"`
}

var recipientPhone = regexp.MustCompile(`^[+0-9 ()-]{7,24}$`)

func normalizeRecipientQuery(actor Actor, r RecipientSearchRequest) (recipientQuery, error) {
	q := recipientQuery{Limit: r.Limit}
	if q.Limit == 0 {
		q.Limit = recipientPageDefault
	}
	if q.Limit < 1 || q.Limit > recipientPageMaximum || len(r.Query) > 512 || !utf8.ValidString(r.Query) || len(r.Cursor) > 768 {
		return q, ErrInvalidRequest
	}
	for _, v := range r.Query {
		if unicode.IsControl(v) || unicode.Is(unicode.Cf, v) {
			return q, ErrInvalidRequest
		}
	}
	text := strings.ToLower(strings.Join(strings.Fields(r.Query), " "))
	if strings.HasPrefix(text, "@") {
		q.HandleOnly = true
		text = strings.TrimPrefix(text, "@")
		if !handlePattern.MatchString(text) {
			return q, ErrInvalidRequest
		}
	} else {
		if strings.Contains(text, "@") || recipientPhone.MatchString(text) || utf8.RuneCountInString(text) < 3 || utf8.RuneCountInString(text) > 64 {
			return q, ErrInvalidRequest
		}
		letters := 0
		for _, v := range text {
			if unicode.IsLetter(v) || unicode.IsDigit(v) {
				letters++
			}
		}
		if letters < 2 {
			return q, ErrInvalidRequest
		}
	}
	q.Text = text
	scope := sha256.Sum256([]byte(actor.TenantID + "\x00" + actor.Country + "\x00" + actor.Subject + "\x00" + text + "\x00" + map[bool]string{true: "handle", false: "name-or-handle"}[q.HandleOnly]))
	q.Scope = hex.EncodeToString(scope[:])
	if r.Cursor != "" {
		data, err := base64.RawURLEncoding.DecodeString(r.Cursor)
		if err != nil {
			return q, ErrInvalidRequest
		}
		var c recipientCursor
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&c) != nil || decoder.Decode(new(any)) != io.EOF || c.Version != "recipient-v1" || c.Scope != q.Scope || !handlePattern.MatchString(c.Handle) || !safeID(c.ID) || len(c.ID) > 128 {
			return q, ErrInvalidRequest
		}
		q.AfterHandle, q.AfterID = c.Handle, c.ID
	}
	return q, nil
}
func recipientNext(q recipientQuery, last RecipientEntry) string {
	raw, _ := json.Marshal(recipientCursor{Version: "recipient-v1", Scope: q.Scope, Handle: strings.ToLower(last.Handle), ID: last.ProfileID})
	return base64.RawURLEncoding.EncodeToString(raw)
}
func escapedRecipientPrefix(v string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(v) + "%"
}

// SetRecipientIdentityAuthority explicitly enables the memory implementation;
// absent/unavailable authority never becomes an implicit active/public default.
func (s *Service) SetRecipientIdentityAuthority(authority RecipientIdentityAuthority) error {
	if authority == nil {
		return ErrInvalidRequest
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recipientIdentity = authority
	return nil
}
func (s *Service) recipientFactsLocked(actor Actor, id string) (recipientFacts, bool) {
	p := s.profiles[id]
	if p == nil || p.tenantID != actor.TenantID || p.country != actor.Country {
		return recipientFacts{}, false
	}
	f := recipientFacts{Profile: *p, Blocked: s.isBlockedLocked(actor.Subject, id), Muted: s.muted[relationKey(actor.Subject, id)]}
	if follow := s.follows[relationKey(actor.Subject, id)]; follow != nil {
		f.FollowStatus = follow.Status
	}
	f.Mutual = s.followAcceptedLocked(actor.Subject, id) && s.followAcceptedLocked(id, actor.Subject)
	for _, c := range s.conversations {
		if c.tenantID == actor.TenantID && c.country == actor.Country && len(c.ParticipantIDs) == 2 && member(actor.Subject, c.ParticipantIDs) && member(id, c.ParticipantIDs) {
			f.ConversationID, f.ConversationStatus, f.RequestedBy = c.ID, c.Status, c.RequestedBy
			break
		}
	}
	return f, true
}
func (s *Service) recipientIdentityLocked(ctx context.Context, actor Actor, id string) (bool, error) {
	if s.recipientIdentity == nil {
		return false, ErrRecipientDiscoveryUnavailable
	}
	if own := s.profiles[id]; own != nil && (own.tenantID != actor.TenantID || own.country != actor.Country) {
		return false, nil
	}
	ok, err := s.recipientIdentity(ctx, actor, id)
	if err != nil {
		return false, errors.Join(ErrRecipientDiscoveryUnavailable, err)
	}
	return ok, nil
}
func (s *Service) messagingEntryLocked(ctx context.Context, actor Actor, id string) (RecipientEntry, error) {
	active, err := s.recipientIdentityLocked(ctx, actor, actor.Subject)
	if err != nil {
		return RecipientEntry{}, err
	}
	if !active {
		return RecipientEntry{}, ErrForbidden
	}
	f, found := s.recipientFactsLocked(actor, id)
	if !found {
		return RecipientEntry{}, ErrNotFound
	}
	entry, visible := decideRecipient(actor, f)
	if !visible {
		return RecipientEntry{}, ErrNotFound
	}
	active, err = s.recipientIdentityLocked(ctx, actor, id)
	if err != nil {
		return RecipientEntry{}, err
	}
	if !active {
		return RecipientEntry{}, ErrNotFound
	}
	return entry, nil
}
func (s *Service) MessagingEntry(actor Actor, id string) (RecipientEntry, error) {
	if !validCustomer(actor) {
		return RecipientEntry{}, ErrForbidden
	}
	if !safeID(id) {
		return RecipientEntry{}, ErrNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.messagingEntryLocked(context.Background(), actor, id)
}
func (s *Service) SearchRecipients(actor Actor, r RecipientSearchRequest) (RecipientPage, error) {
	if !validCustomer(actor) {
		return RecipientPage{}, ErrForbidden
	}
	q, err := normalizeRecipientQuery(actor, r)
	if err != nil {
		return RecipientPage{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	active, err := s.recipientIdentityLocked(context.Background(), actor, actor.Subject)
	if err != nil {
		return RecipientPage{}, err
	}
	if !active {
		return RecipientPage{}, ErrForbidden
	}
	items := []RecipientEntry{}
	for id, p := range s.profiles {
		handle := strings.ToLower(p.Handle)
		if !strings.HasPrefix(handle, q.Text) && (q.HandleOnly || !strings.HasPrefix(strings.ToLower(strings.Join(strings.Fields(p.DisplayName), " ")), q.Text)) {
			continue
		}
		if q.AfterHandle != "" && (handle < q.AfterHandle || (handle == q.AfterHandle && id <= q.AfterID)) {
			continue
		}
		entry, e := s.messagingEntryLocked(context.Background(), actor, id)
		if errors.Is(e, ErrNotFound) {
			continue
		}
		if e != nil {
			return RecipientPage{}, e
		}
		items = append(items, entry)
	}
	sort.Slice(items, func(i, j int) bool {
		a, b := strings.ToLower(items[i].Handle), strings.ToLower(items[j].Handle)
		if a == b {
			return items[i].ProfileID < items[j].ProfileID
		}
		return a < b
	})
	page := RecipientPage{Items: items}
	if len(items) > q.Limit {
		page.Items = items[:q.Limit]
		page.NextCursor = recipientNext(q, page.Items[q.Limit-1])
	}
	return page, nil
}

func (s *Service) guardRecipientConversationLocked(actor Actor, c *Conversation) error {
	if s.recipientIdentity == nil {
		return nil
	}
	if c == nil || c.tenantID != actor.TenantID || c.country != actor.Country || len(c.ParticipantIDs) != 2 || !member(actor.Subject, c.ParticipantIDs) {
		return ErrNotFound
	}
	_, err := s.messagingEntryLocked(context.Background(), actor, otherParticipant(actor.Subject, c.ParticipantIDs))
	return err
}
