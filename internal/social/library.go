package social

import (
	"encoding/base64"
	"encoding/json"
	"sort"
	"time"
)

type CollectionSummary struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}
type CollectionPage struct {
	Items      []CollectionSummary `json:"items"`
	NextCursor string              `json:"next_cursor,omitempty"`
}
type CollectionContentPage struct {
	Collection CollectionSummary `json:"collection"`
	Items      []Post            `json:"items"`
	NextCursor string            `json:"next_cursor,omitempty"`
}
type PendingFollowRequest struct {
	ID          string    `json:"id"`
	FollowerID  string    `json:"follower_id"`
	Handle      string    `json:"handle"`
	DisplayName string    `json:"display_name"`
	Verified    bool      `json:"verified"`
	CreatedAt   time.Time `json:"created_at"`
}
type FollowRequestPage struct {
	Items      []PendingFollowRequest `json:"items"`
	NextCursor string                 `json:"next_cursor,omitempty"`
}
type libraryCursor struct {
	Scope    string    `json:"s"`
	Resource string    `json:"r"`
	At       time.Time `json:"t"`
	ID       string    `json:"i"`
}

func readLibraryCursor(actor Actor, resource, raw string, limit int) (libraryCursor, int, error) {
	if !validCustomer(actor) || limit < 0 || limit > 50 || len(raw) > 1024 {
		return libraryCursor{}, 0, ErrInvalidRequest
	}
	if limit == 0 {
		limit = 20
	}
	if raw == "" {
		return libraryCursor{}, limit, nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(raw)
	var cursor libraryCursor
	if err != nil || json.Unmarshal(payload, &cursor) != nil || cursor.Scope != libraryScope(actor) || cursor.Resource != resource || cursor.At.IsZero() || !safeID(cursor.ID) {
		return libraryCursor{}, 0, ErrInvalidRequest
	}
	return cursor, limit, nil
}
func libraryScope(actor Actor) string {
	return digest([]string{actor.TenantID, actor.Country, actor.Subject})
}
func libraryNext(actor Actor, resource string, at time.Time, id string) string {
	payload, _ := json.Marshal(libraryCursor{Scope: libraryScope(actor), Resource: resource, At: at, ID: id})
	return base64.RawURLEncoding.EncodeToString(payload)
}
func libraryBefore(at time.Time, id string, cursor libraryCursor) bool {
	return cursor.ID == "" || at.Before(cursor.At) || at.Equal(cursor.At) && id < cursor.ID
}
func collectionSummary(value Collection) CollectionSummary {
	return CollectionSummary{ID: value.ID, Name: value.Name, CreatedAt: value.CreatedAt, UpdatedAt: value.UpdatedAt}
}

func (service *Service) presentCollectionLocked(actor Actor, value Collection) Collection {
	value = cloneCollection(value)
	visible := []string{}
	for _, id := range value.PostIDs {
		post := service.posts[id]
		if post != nil && post.Status == PostPublished && service.canViewPostLocked(actor, post) && !service.muted[relationKey(actor.Subject, post.Author.ID)] {
			visible = append(visible, id)
		}
	}
	value.PostIDs = visible
	return value
}

func (service *Service) Collections(actor Actor, raw string, limit int) (CollectionPage, error) {
	cursor, limit, err := readLibraryCursor(actor, "collections", raw, limit)
	if err != nil {
		return CollectionPage{}, err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	items := []CollectionSummary{}
	for _, value := range service.collections {
		if value.ownerID == actor.Subject && value.tenantID == actor.TenantID && value.country == actor.Country && libraryBefore(value.CreatedAt, value.ID, cursor) {
			items = append(items, collectionSummary(*value))
		}
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].CreatedAt.After(items[j].CreatedAt) || items[i].CreatedAt.Equal(items[j].CreatedAt) && items[i].ID > items[j].ID
	})
	page := CollectionPage{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = libraryNext(actor, "collections", last.CreatedAt, last.ID)
	}
	return page, nil
}
func (service *Service) CollectionContent(actor Actor, id, raw string, limit int) (CollectionContentPage, error) {
	cursor, limit, err := readLibraryCursor(actor, "collection:"+id, raw, limit)
	if err != nil || !safeID(id) {
		return CollectionContentPage{}, ErrInvalidRequest
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	value := service.collections[id]
	if value == nil || value.ownerID != actor.Subject || value.tenantID != actor.TenantID || value.country != actor.Country {
		return CollectionContentPage{}, ErrNotFound
	}
	items := []Post{}
	for _, postID := range value.PostIDs {
		post := service.posts[postID]
		if post != nil && post.Status == PostPublished && service.canViewPostLocked(actor, post) && !service.muted[relationKey(actor.Subject, post.Author.ID)] && libraryBefore(post.CreatedAt, post.ID, cursor) {
			items = append(items, service.presentPostLocked(actor, post))
		}
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].CreatedAt.After(items[j].CreatedAt) || items[i].CreatedAt.Equal(items[j].CreatedAt) && items[i].ID > items[j].ID
	})
	page := CollectionContentPage{Collection: collectionSummary(*value), Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = libraryNext(actor, "collection:"+id, last.CreatedAt, last.ID)
	}
	return page, nil
}
func (service *Service) FollowRequests(actor Actor, raw string, limit int) (FollowRequestPage, error) {
	cursor, limit, err := readLibraryCursor(actor, "follow-requests", raw, limit)
	if err != nil {
		return FollowRequestPage{}, err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	items := []PendingFollowRequest{}
	for _, value := range service.follows {
		profile := service.profiles[value.FollowerID]
		if value.FollowingID == actor.Subject && value.Status == "PENDING" && value.tenantID == actor.TenantID && value.country == actor.Country && profile != nil && profile.tenantID == actor.TenantID && profile.country == actor.Country && !service.isBlockedLocked(actor.Subject, value.FollowerID) && libraryBefore(value.CreatedAt, value.ID, cursor) {
			items = append(items, PendingFollowRequest{ID: value.ID, FollowerID: value.FollowerID, Handle: profile.Handle, DisplayName: profile.DisplayName, Verified: profile.Verified, CreatedAt: value.CreatedAt})
		}
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].CreatedAt.After(items[j].CreatedAt) || items[i].CreatedAt.Equal(items[j].CreatedAt) && items[i].ID > items[j].ID
	})
	page := FollowRequestPage{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = libraryNext(actor, "follow-requests", last.CreatedAt, last.ID)
	}
	return page, nil
}
func (service *Service) AcceptFollow(actor Actor, key, follower string) (Follow, bool, error) {
	return service.acceptFollowExpected(actor, key, follower, "")
}
func (service *Service) AcceptFollowRequest(actor Actor, key, follower, expectedID string) (Follow, bool, error) {
	if !safeID(expectedID) {
		return Follow{}, false, ErrInvalidRequest
	}
	return service.acceptFollowExpected(actor, key, follower, expectedID)
}
