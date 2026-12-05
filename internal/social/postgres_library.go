package social

import (
	"errors"

	"github.com/jackc/pgx/v5"
)

func (service *PostgresService) Collections(actor Actor, raw string, limit int) (CollectionPage, error) {
	cursor, limit, err := readLibraryCursor(actor, "collections", raw, limit)
	if err != nil || !postgresSocialActor(actor) || cursor.ID != "" && !socialUUID(cursor.ID) {
		return CollectionPage{}, ErrInvalidRequest
	}
	ctx, cancel := socialContext()
	defer cancel()
	rows, err := service.pool.Query(ctx, `SELECT id::text,name,created_at,updated_at FROM social.collections WHERE tenant_id=$1 AND country=$2 AND owner_identity_id=$3`+service.ownerReadClause("tenant_id", "country", "owner_identity_id")+` AND ($4::uuid IS NULL OR (created_at,id)<($5,$4::uuid)) ORDER BY created_at DESC,id DESC LIMIT $6`, actor.TenantID, actor.Country, actor.Subject, libraryCursorID(cursor.ID), nullableLibraryTime(cursor), limit+1)
	if err != nil {
		return CollectionPage{}, err
	}
	defer rows.Close()
	items := []CollectionSummary{}
	for rows.Next() {
		var value CollectionSummary
		if err = rows.Scan(&value.ID, &value.Name, &value.CreatedAt, &value.UpdatedAt); err != nil {
			return CollectionPage{}, err
		}
		items = append(items, value)
	}
	if err = rows.Err(); err != nil {
		return CollectionPage{}, err
	}
	page := CollectionPage{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = libraryNext(actor, "collections", last.CreatedAt, last.ID)
	}
	return page, nil
}

// A nil UUID parameter keeps the first-page predicate valid without casting an
// empty string to uuid. The explicit boolean selects the unbounded first page.
func libraryCursorID(id string) any {
	if id == "" {
		return nil
	}
	return id
}
func nullableLibraryTime(cursor libraryCursor) any {
	if cursor.ID == "" {
		return nil
	}
	return cursor.At
}

func (service *PostgresService) CollectionContent(actor Actor, id, raw string, limit int) (CollectionContentPage, error) {
	cursor, limit, err := readLibraryCursor(actor, "collection:"+id, raw, limit)
	if err != nil || !postgresSocialActor(actor) || !socialUUID(id) || cursor.ID != "" && !socialUUID(cursor.ID) {
		return CollectionContentPage{}, ErrInvalidRequest
	}
	ctx, cancel := socialContext()
	defer cancel()
	var summary CollectionSummary
	err = service.pool.QueryRow(ctx, `SELECT id::text,name,created_at,updated_at FROM social.collections WHERE id=$1 AND tenant_id=$2 AND country=$3 AND owner_identity_id=$4`+service.ownerReadClause("tenant_id", "country", "owner_identity_id"), id, actor.TenantID, actor.Country, actor.Subject).Scan(&summary.ID, &summary.Name, &summary.CreatedAt, &summary.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return CollectionContentPage{}, ErrNotFound
	}
	if err != nil {
		return CollectionContentPage{}, err
	}
	rows, err := service.pool.Query(ctx, socialPostSelect+` JOIN social.collection_posts cp ON cp.post_id=p.id `+service.visiblePostsClause()+` AND p.status='PUBLISHED' AND cp.collection_id=$4 AND ($5::uuid IS NULL OR (p.created_at,p.id)<($6,$5::uuid)) ORDER BY p.created_at DESC,p.id DESC LIMIT $7`, actor.TenantID, actor.Country, actor.Subject, id, libraryCursorID(cursor.ID), nullableLibraryTime(cursor), limit+1)
	if err != nil {
		return CollectionContentPage{}, err
	}
	defer rows.Close()
	items := []Post{}
	for rows.Next() {
		value, err := scanSocialPost(rows)
		if err != nil {
			return CollectionContentPage{}, err
		}
		items = append(items, value)
	}
	if err = rows.Err(); err != nil {
		return CollectionContentPage{}, err
	}
	page := CollectionContentPage{Collection: summary, Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = libraryNext(actor, "collection:"+id, last.CreatedAt, last.ID)
	}
	return page, nil
}
func (service *PostgresService) FollowRequests(actor Actor, raw string, limit int) (FollowRequestPage, error) {
	cursor, limit, err := readLibraryCursor(actor, "follow-requests", raw, limit)
	if err != nil || !postgresSocialActor(actor) || cursor.ID != "" && !socialUUID(cursor.ID) {
		return FollowRequestPage{}, ErrInvalidRequest
	}
	ctx, cancel := socialContext()
	defer cancel()
	rows, err := service.pool.Query(ctx, `SELECT f.id::text,f.follower_identity_id::text,p.handle,p.display_name,p.verified,f.created_at FROM social.follows f JOIN social.profiles p ON p.identity_id=f.follower_identity_id AND p.tenant_id=f.tenant_id AND p.country=f.country WHERE f.tenant_id=$1 AND f.country=$2 AND f.following_identity_id=$3 AND f.status='PENDING'`+service.ownerReadClause("f.tenant_id", "f.country", "f.follower_identity_id")+` AND NOT EXISTS(SELECT 1 FROM social.relationship_controls b WHERE b.tenant_id=f.tenant_id AND b.country=f.country AND b.control='BLOCK' AND ((b.actor_identity_id=$3 AND b.target_identity_id=f.follower_identity_id) OR (b.actor_identity_id=f.follower_identity_id AND b.target_identity_id=$3))) AND ($4::uuid IS NULL OR (f.created_at,f.id)<($5,$4::uuid)) ORDER BY f.created_at DESC,f.id DESC LIMIT $6`, actor.TenantID, actor.Country, actor.Subject, libraryCursorID(cursor.ID), nullableLibraryTime(cursor), limit+1)
	if err != nil {
		return FollowRequestPage{}, err
	}
	defer rows.Close()
	items := []PendingFollowRequest{}
	for rows.Next() {
		var value PendingFollowRequest
		if err = rows.Scan(&value.ID, &value.FollowerID, &value.Handle, &value.DisplayName, &value.Verified, &value.CreatedAt); err != nil {
			return FollowRequestPage{}, err
		}
		items = append(items, value)
	}
	if err = rows.Err(); err != nil {
		return FollowRequestPage{}, err
	}
	page := FollowRequestPage{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = libraryNext(actor, "follow-requests", last.CreatedAt, last.ID)
	}
	return page, nil
}
func (service *PostgresService) AcceptFollow(actor Actor, key, follower string) (Follow, bool, error) {
	return service.acceptFollowExpected(actor, key, follower, "")
}
func (service *PostgresService) AcceptFollowRequest(actor Actor, key, follower, expectedID string) (Follow, bool, error) {
	if !socialUUID(expectedID) {
		return Follow{}, false, ErrInvalidRequest
	}
	return service.acceptFollowExpected(actor, key, follower, expectedID)
}
