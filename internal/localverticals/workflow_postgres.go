package localverticals

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type activityCursor struct {
	At    time.Time `json:"at"`
	ID    string    `json:"id"`
	Scope string    `json:"scope"`
}

func activityBounds(actor Actor, kind string, filter ActivityFilter) (int, *activityCursor, error) {
	limit := filter.Limit
	if limit == 0 {
		limit = 20
	}
	if limit < 1 || limit > 50 || len(filter.Cursor) > 512 {
		return 0, nil, ErrInvalidRequest
	}
	if filter.Cursor == "" {
		return limit, nil, nil
	}
	bytes, err := base64.RawURLEncoding.DecodeString(filter.Cursor)
	if err != nil {
		return 0, nil, ErrInvalidRequest
	}
	decoder := json.NewDecoder(strings.NewReader(string(bytes)))
	decoder.DisallowUnknownFields()
	var cursor activityCursor
	if decoder.Decode(&cursor) != nil || decoder.Decode(&struct{}{}) != io.EOF || cursor.At.IsZero() || !safeID(cursor.ID) || cursor.Scope != digest(actor.TenantID+":"+actor.Country+":"+actor.Subject+":"+kind) {
		return 0, nil, ErrInvalidRequest
	}
	return limit, &cursor, nil
}
func activityNext(actor Actor, kind string, at time.Time, id string) string {
	bytes, _ := json.Marshal(activityCursor{at, id, digest(actor.TenantID + ":" + actor.Country + ":" + actor.Subject + ":" + kind)})
	return base64.RawURLEncoding.EncodeToString(bytes)
}
func activityPosition(cursor *activityCursor) (bool, time.Time, string) {
	if cursor == nil {
		return false, time.Unix(0, 0).UTC(), ""
	}
	return true, cursor.At, cursor.ID
}

func (service *PostgresService) OwnedHomes(actor Actor, filter ActivityFilter) (HomePage, error) {
	if !postgresLocalActor(actor) || !customer(actor) {
		return HomePage{}, ErrForbidden
	}
	limit, cursor, err := activityBounds(actor, "owned-homes", filter)
	if err != nil {
		return HomePage{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), localVerticalOperationTimeout)
	defer cancel()
	present, at, id := activityPosition(cursor)
	rows, err := service.pool.Query(ctx, homeSelect+` WHERE tenant_id=$1 AND country=$2 AND owner_identity_id=$3 AND (NOT $4 OR (updated_at,id::text)<($5,$6)) ORDER BY updated_at DESC,id DESC LIMIT $7`, actor.TenantID, actor.Country, actor.Subject, present, at, id, limit+1)
	if err != nil {
		return HomePage{}, err
	}
	items, err := scanHomes(rows, actor)
	if err != nil {
		return HomePage{}, err
	}
	var verified bool
	if err := service.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM local_verticals.owner_verifications WHERE tenant_id=$1 AND country=$2 AND owner_identity_id=$3 AND status='VERIFIED' AND valid_until>$4)`, actor.TenantID, actor.Country, actor.Subject, service.Now()).Scan(&verified); err != nil {
		return HomePage{}, err
	}
	for i := range items {
		items[i].KYCVerified = verified
		items[i] = presentHome(actor, service.currentHomePlan(ctx, service.pool, items[i]))
	}
	page := HomePage{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = activityNext(actor, "owned-homes", last.UpdatedAt, last.ID)
	}
	return page, nil
}
func (service *PostgresService) OwnedClassifieds(actor Actor, filter ActivityFilter) (ClassifiedPage, error) {
	if !postgresLocalActor(actor) || !customer(actor) {
		return ClassifiedPage{}, ErrForbidden
	}
	limit, cursor, err := activityBounds(actor, "owned-classifieds", filter)
	if err != nil {
		return ClassifiedPage{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), localVerticalOperationTimeout)
	defer cancel()
	present, at, id := activityPosition(cursor)
	rows, err := service.pool.Query(ctx, classifiedSelect+` WHERE tenant_id=$1 AND country=$2 AND owner_identity_id=$3 AND (NOT $4 OR (updated_at,id::text)<($5,$6)) ORDER BY updated_at DESC,id DESC LIMIT $7`, actor.TenantID, actor.Country, actor.Subject, present, at, id, limit+1)
	if err != nil {
		return ClassifiedPage{}, err
	}
	items, err := scanClassifieds(rows, actor)
	if err != nil {
		return ClassifiedPage{}, err
	}
	for i := range items {
		if items[i].Status == "PUBLISHED" && !service.Now().Before(items[i].ExpiresAt) {
			items[i].Status = "EXPIRED"
		}
		items[i] = presentClassified(actor, service.currentClassifiedPlan(ctx, service.pool, items[i]))
	}
	page := ClassifiedPage{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = activityNext(actor, "owned-classifieds", last.UpdatedAt, last.ID)
	}
	return page, nil
}

const inquirySelect = `SELECT i.id::text,i.listing_id::text,i.buyer_identity_id::text,i.message,i.status,i.created_at,i.revision,i.updated_at,i.response,h.title,h.owner_identity_id::text,(h.status='ACTIVE' AND EXISTS(SELECT 1 FROM local_verticals.owner_verifications v WHERE v.tenant_id=h.tenant_id AND v.country=h.country AND v.owner_identity_id=h.owner_identity_id AND v.status='VERIFIED' AND v.valid_until>$NOW)) FROM local_verticals.home_inquiries i JOIN local_verticals.home_listings h ON h.id=i.listing_id AND h.tenant_id=i.tenant_id AND h.country=i.country`
const visitSelect = `SELECT i.id::text,i.listing_id::text,i.visitor_identity_id::text,i.scheduled_at,i.status,i.created_at,i.revision,i.updated_at,h.title,h.owner_identity_id::text,(h.status='ACTIVE' AND EXISTS(SELECT 1 FROM local_verticals.owner_verifications v WHERE v.tenant_id=h.tenant_id AND v.country=h.country AND v.owner_identity_id=h.owner_identity_id AND v.status='VERIFIED' AND v.valid_until>$NOW)) FROM local_verticals.home_visits i JOIN local_verticals.home_listings h ON h.id=i.listing_id AND h.tenant_id=i.tenant_id AND h.country=i.country`

func scanInquiry(row pgx.Row) (Inquiry, string, bool, error) {
	var value Inquiry
	var owner string
	var active bool
	err := row.Scan(&value.ID, &value.ListingID, &value.BuyerID, &value.Message, &value.Status, &value.CreatedAt, &value.Revision, &value.UpdatedAt, &value.Response, &value.ListingTitle, &owner, &active)
	return value, owner, active, err
}
func scanVisit(row pgx.Row) (Visit, string, bool, error) {
	var value Visit
	var owner string
	var active bool
	err := row.Scan(&value.ID, &value.ListingID, &value.VisitorID, &value.ScheduledAt, &value.Status, &value.CreatedAt, &value.Revision, &value.UpdatedAt, &value.ListingTitle, &owner, &active)
	return value, owner, active, err
}
func (service *PostgresService) Inquiries(actor Actor, filter ActivityFilter) (InquiryPage, error) {
	if !postgresLocalActor(actor) || !customer(actor) {
		return InquiryPage{}, ErrForbidden
	}
	limit, cursor, err := activityBounds(actor, "inquiries", filter)
	if err != nil {
		return InquiryPage{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), localVerticalOperationTimeout)
	defer cancel()
	present, at, id := activityPosition(cursor)
	rows, err := service.pool.Query(ctx, strings.ReplaceAll(inquirySelect, "$NOW", "$8")+` WHERE i.tenant_id=$1 AND i.country=$2 AND (i.buyer_identity_id=$3 OR h.owner_identity_id=$3) AND (NOT $4 OR (i.updated_at,i.id::text)<($5,$6)) ORDER BY i.updated_at DESC,i.id DESC LIMIT $7`, actor.TenantID, actor.Country, actor.Subject, present, at, id, limit+1, service.Now())
	if err != nil {
		return InquiryPage{}, err
	}
	defer rows.Close()
	items := []Inquiry{}
	for rows.Next() {
		value, owner, active, err := scanInquiry(rows)
		if err != nil {
			return InquiryPage{}, err
		}
		value.AllowedActions = inquiryActions(actor, owner, value, active)
		items = append(items, value)
	}
	if rows.Err() != nil {
		return InquiryPage{}, rows.Err()
	}
	page := InquiryPage{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = activityNext(actor, "inquiries", last.UpdatedAt, last.ID)
	}
	return page, nil
}
func (service *PostgresService) Visits(actor Actor, filter ActivityFilter) (VisitPage, error) {
	if !postgresLocalActor(actor) || !customer(actor) {
		return VisitPage{}, ErrForbidden
	}
	limit, cursor, err := activityBounds(actor, "visits", filter)
	if err != nil {
		return VisitPage{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), localVerticalOperationTimeout)
	defer cancel()
	present, at, id := activityPosition(cursor)
	rows, err := service.pool.Query(ctx, strings.ReplaceAll(visitSelect, "$NOW", "$8")+` WHERE i.tenant_id=$1 AND i.country=$2 AND (i.visitor_identity_id=$3 OR h.owner_identity_id=$3) AND (NOT $4 OR (i.updated_at,i.id::text)<($5,$6)) ORDER BY i.updated_at DESC,i.id DESC LIMIT $7`, actor.TenantID, actor.Country, actor.Subject, present, at, id, limit+1, service.Now())
	if err != nil {
		return VisitPage{}, err
	}
	defer rows.Close()
	items := []Visit{}
	for rows.Next() {
		value, owner, active, err := scanVisit(rows)
		if err != nil {
			return VisitPage{}, err
		}
		value.AllowedActions = visitActions(actor, owner, value, active, service.Now())
		items = append(items, value)
	}
	if rows.Err() != nil {
		return VisitPage{}, rows.Err()
	}
	page := VisitPage{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = activityNext(actor, "visits", last.UpdatedAt, last.ID)
	}
	return page, nil
}
func (service *PostgresService) TransitionInquiry(actor Actor, key, id string, revision int64, request ActivityTransition) (Inquiry, bool, error) {
	request.Status, request.Response = strings.ToUpper(strings.TrimSpace(request.Status)), strings.TrimSpace(request.Response)
	if !postgresLocalActor(actor) || !customer(actor) || !validKey(key) || !localUUID(id) || revision < 1 || len([]rune(request.Response)) > 2000 || (request.Status == "ANSWERED" && len([]rune(request.Response)) < 4) || (request.Status != "ANSWERED" && request.Response != "") {
		return Inquiry{}, false, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(context.Background(), localVerticalOperationTimeout)
	defer cancel()
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return Inquiry{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	operation := "inquiry-transition:" + id
	if err := localCommandLock(ctx, tx, actor, operation, key); err != nil {
		return Inquiry{}, false, err
	}
	value, owner, active, err := scanInquiry(tx.QueryRow(ctx, strings.ReplaceAll(inquirySelect, "$NOW", "$5")+` WHERE i.id=$1 AND i.tenant_id=$2 AND i.country=$3 AND (i.buyer_identity_id=$4 OR h.owner_identity_id=$4) FOR UPDATE OF i,h`, id, actor.TenantID, actor.Country, actor.Subject, service.Now()))
	if errors.Is(err, pgx.ErrNoRows) {
		return Inquiry{}, false, ErrNotFound
	}
	if err != nil {
		return Inquiry{}, false, err
	}
	fingerprint := digest(struct {
		Revision int64
		Request  ActivityTransition
	}{revision, request})
	var replay Inquiry
	if found, err := loadLocalReplay(ctx, tx, actor, operation, key, fingerprint, &replay); err != nil {
		return Inquiry{}, false, err
	} else if found {
		replay.AllowedActions = inquiryActions(actor, owner, replay, active)
		return replay, true, nil
	}
	if value.Revision != revision {
		return Inquiry{}, false, ErrConflict
	}
	if !hasAction(inquiryActions(actor, owner, value, active), request.Status) {
		return Inquiry{}, false, ErrForbidden
	}
	value.Status, value.Response, value.Revision, value.UpdatedAt = request.Status, request.Response, value.Revision+1, service.Now()
	value.AllowedActions = inquiryActions(actor, owner, value, active)
	if _, err := tx.Exec(ctx, `UPDATE local_verticals.home_inquiries SET status=$2,response=$3,revision=$4,updated_at=$5 WHERE id=$1`, id, value.Status, value.Response, value.Revision, value.UpdatedAt); err != nil {
		return Inquiry{}, false, err
	}
	if err := storeLocalReplay(ctx, tx, actor, operation, key, fingerprint, value, value.UpdatedAt); err != nil {
		return Inquiry{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Inquiry{}, false, mapLocalError(err)
	}
	return value, false, nil
}
func (service *PostgresService) TransitionVisit(actor Actor, key, id string, revision int64, request ActivityTransition) (Visit, bool, error) {
	request.Status = strings.ToUpper(strings.TrimSpace(request.Status))
	if !postgresLocalActor(actor) || !customer(actor) || !validKey(key) || !localUUID(id) || revision < 1 || request.Response != "" {
		return Visit{}, false, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(context.Background(), localVerticalOperationTimeout)
	defer cancel()
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return Visit{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	operation := "visit-transition:" + id
	if err := localCommandLock(ctx, tx, actor, operation, key); err != nil {
		return Visit{}, false, err
	}
	value, owner, active, err := scanVisit(tx.QueryRow(ctx, strings.ReplaceAll(visitSelect, "$NOW", "$5")+` WHERE i.id=$1 AND i.tenant_id=$2 AND i.country=$3 AND (i.visitor_identity_id=$4 OR h.owner_identity_id=$4) FOR UPDATE OF i,h`, id, actor.TenantID, actor.Country, actor.Subject, service.Now()))
	if errors.Is(err, pgx.ErrNoRows) {
		return Visit{}, false, ErrNotFound
	}
	if err != nil {
		return Visit{}, false, err
	}
	fingerprint := digest(struct {
		Revision int64
		Request  ActivityTransition
	}{revision, request})
	var replay Visit
	if found, err := loadLocalReplay(ctx, tx, actor, operation, key, fingerprint, &replay); err != nil {
		return Visit{}, false, err
	} else if found {
		replay.AllowedActions = visitActions(actor, owner, replay, active, service.Now())
		return replay, true, nil
	}
	if value.Revision != revision {
		return Visit{}, false, ErrConflict
	}
	if !hasAction(visitActions(actor, owner, value, active, service.Now()), request.Status) {
		return Visit{}, false, ErrForbidden
	}
	value.Status, value.Revision, value.UpdatedAt = request.Status, value.Revision+1, service.Now()
	value.AllowedActions = visitActions(actor, owner, value, active, service.Now())
	if _, err := tx.Exec(ctx, `UPDATE local_verticals.home_visits SET status=$2,revision=$3,updated_at=$4 WHERE id=$1`, id, value.Status, value.Revision, value.UpdatedAt); err != nil {
		return Visit{}, false, err
	}
	if err := storeLocalReplay(ctx, tx, actor, operation, key, fingerprint, value, value.UpdatedAt); err != nil {
		return Visit{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Visit{}, false, mapLocalError(err)
	}
	return value, false, nil
}
