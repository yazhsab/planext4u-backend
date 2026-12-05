package localverticals

import (
	"encoding/json"
	"sort"
	"strings"
)

type workflowReplay struct {
	fingerprint string
	payload     []byte
}

func (service *Service) workflowReplay(scope, fingerprint string, value any) (bool, error) {
	if previous, ok := service.workflowReplays[scope]; ok {
		if previous.fingerprint != fingerprint {
			return false, ErrIdempotencyConflict
		}
		return true, json.Unmarshal(previous.payload, value)
	}
	return false, nil
}
func (service *Service) saveWorkflow(scope, fingerprint string, value any) {
	if service.workflowReplays == nil {
		service.workflowReplays = map[string]workflowReplay{}
	}
	bytes, _ := json.Marshal(value)
	service.workflowReplays[scope] = workflowReplay{fingerprint, bytes}
}
func (service *Service) OwnedHomes(actor Actor, filter ActivityFilter) (HomePage, error) {
	if !customer(actor) {
		return HomePage{}, ErrForbidden
	}
	limit, cursor, err := activityBounds(actor, "owned-homes", filter)
	if err != nil {
		return HomePage{}, err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	items := []HomeListing{}
	for _, value := range service.homes {
		if value.tenantID != actor.TenantID || value.country != actor.Country || value.OwnerID != actor.Subject || cursor != nil && (!value.UpdatedAt.Before(cursor.At) && (!value.UpdatedAt.Equal(cursor.At) || value.ID >= cursor.ID)) {
			continue
		}
		item := presentHome(actor, *value)
		item.KYCVerified = service.verified[value.OwnerID]
		item = presentHome(actor, item)
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].UpdatedAt.Equal(items[j].UpdatedAt) {
			return items[i].ID > items[j].ID
		}
		return items[i].UpdatedAt.After(items[j].UpdatedAt)
	})
	page := HomePage{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = activityNext(actor, "owned-homes", last.UpdatedAt, last.ID)
	}
	return page, nil
}
func (service *Service) OwnedClassifieds(actor Actor, filter ActivityFilter) (ClassifiedPage, error) {
	if !customer(actor) {
		return ClassifiedPage{}, ErrForbidden
	}
	limit, cursor, err := activityBounds(actor, "owned-classifieds", filter)
	if err != nil {
		return ClassifiedPage{}, err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	items := []ClassifiedListing{}
	for _, value := range service.classifieds {
		if value.tenantID != actor.TenantID || value.country != actor.Country || value.OwnerID != actor.Subject || cursor != nil && (!value.UpdatedAt.Before(cursor.At) && (!value.UpdatedAt.Equal(cursor.At) || value.ID >= cursor.ID)) {
			continue
		}
		item := cloneClassified(*value)
		if item.Status == "PUBLISHED" && !service.clock().UTC().Before(item.ExpiresAt) {
			item.Status = "EXPIRED"
		}
		items = append(items, presentClassified(actor, item))
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].UpdatedAt.Equal(items[j].UpdatedAt) {
			return items[i].ID > items[j].ID
		}
		return items[i].UpdatedAt.After(items[j].UpdatedAt)
	})
	page := ClassifiedPage{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = activityNext(actor, "owned-classifieds", last.UpdatedAt, last.ID)
	}
	return page, nil
}
func (service *Service) activityHome(actor Actor, id, participant string) (*HomeListing, error) {
	value := service.homes[id]
	if value == nil || value.tenantID != actor.TenantID || value.country != actor.Country || (value.OwnerID != actor.Subject && participant != actor.Subject) {
		return nil, ErrNotFound
	}
	return value, nil
}
func (service *Service) Inquiries(actor Actor, filter ActivityFilter) (InquiryPage, error) {
	if !customer(actor) {
		return InquiryPage{}, ErrForbidden
	}
	limit, cursor, err := activityBounds(actor, "inquiries", filter)
	if err != nil {
		return InquiryPage{}, err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	items := []Inquiry{}
	for _, value := range service.inquiries {
		listing, err := service.activityHome(actor, value.ListingID, value.BuyerID)
		if err != nil || cursor != nil && (!value.UpdatedAt.Before(cursor.At) && (!value.UpdatedAt.Equal(cursor.At) || value.ID >= cursor.ID)) {
			continue
		}
		value.ListingTitle = listing.Title
		value.AllowedActions = inquiryActions(actor, listing.OwnerID, value, listing.Status == "ACTIVE" && service.verified[listing.OwnerID])
		items = append(items, value)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].UpdatedAt.Equal(items[j].UpdatedAt) {
			return items[i].ID > items[j].ID
		}
		return items[i].UpdatedAt.After(items[j].UpdatedAt)
	})
	page := InquiryPage{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = activityNext(actor, "inquiries", last.UpdatedAt, last.ID)
	}
	return page, nil
}
func (service *Service) Visits(actor Actor, filter ActivityFilter) (VisitPage, error) {
	if !customer(actor) {
		return VisitPage{}, ErrForbidden
	}
	limit, cursor, err := activityBounds(actor, "visits", filter)
	if err != nil {
		return VisitPage{}, err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	items := []Visit{}
	for _, value := range service.visits {
		listing, err := service.activityHome(actor, value.ListingID, value.VisitorID)
		if err != nil || cursor != nil && (!value.UpdatedAt.Before(cursor.At) && (!value.UpdatedAt.Equal(cursor.At) || value.ID >= cursor.ID)) {
			continue
		}
		value.ListingTitle = listing.Title
		value.AllowedActions = visitActions(actor, listing.OwnerID, value, listing.Status == "ACTIVE" && service.verified[listing.OwnerID], service.clock().UTC())
		items = append(items, value)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].UpdatedAt.Equal(items[j].UpdatedAt) {
			return items[i].ID > items[j].ID
		}
		return items[i].UpdatedAt.After(items[j].UpdatedAt)
	})
	page := VisitPage{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = activityNext(actor, "visits", last.UpdatedAt, last.ID)
	}
	return page, nil
}
func (service *Service) TransitionInquiry(actor Actor, key, id string, revision int64, request ActivityTransition) (Inquiry, bool, error) {
	request.Status, request.Response = strings.ToUpper(strings.TrimSpace(request.Status)), strings.TrimSpace(request.Response)
	if !customer(actor) || !validKey(key) || !safeID(id) || revision < 1 || len([]rune(request.Response)) > 2000 || (request.Status == "ANSWERED" && len([]rune(request.Response)) < 4) || (request.Status != "ANSWERED" && request.Response != "") {
		return Inquiry{}, false, ErrInvalidRequest
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	value, ok := service.inquiries[id]
	if !ok {
		return Inquiry{}, false, ErrNotFound
	}
	listing, err := service.activityHome(actor, value.ListingID, value.BuyerID)
	if err != nil {
		return Inquiry{}, false, err
	}
	scope, fp := idemScope(actor, "inquiry-transition:"+id, key), digest(struct {
		Revision int64
		Request  ActivityTransition
	}{revision, request})
	var replay Inquiry
	if found, err := service.workflowReplay(scope, fp, &replay); err != nil {
		return Inquiry{}, false, err
	} else if found {
		return replay, true, nil
	}
	if value.Revision != revision {
		return Inquiry{}, false, ErrConflict
	}
	active := listing.Status == "ACTIVE" && service.verified[listing.OwnerID]
	if !hasAction(inquiryActions(actor, listing.OwnerID, value, active), request.Status) {
		return Inquiry{}, false, ErrForbidden
	}
	value.Status, value.Response, value.Revision, value.UpdatedAt = request.Status, request.Response, value.Revision+1, service.clock().UTC()
	value.AllowedActions = inquiryActions(actor, listing.OwnerID, value, active)
	service.inquiries[id] = value
	service.saveWorkflow(scope, fp, value)
	return value, false, nil
}
func (service *Service) TransitionVisit(actor Actor, key, id string, revision int64, request ActivityTransition) (Visit, bool, error) {
	request.Status = strings.ToUpper(strings.TrimSpace(request.Status))
	if !customer(actor) || !validKey(key) || !safeID(id) || revision < 1 || request.Response != "" {
		return Visit{}, false, ErrInvalidRequest
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	value, ok := service.visits[id]
	if !ok {
		return Visit{}, false, ErrNotFound
	}
	listing, err := service.activityHome(actor, value.ListingID, value.VisitorID)
	if err != nil {
		return Visit{}, false, err
	}
	scope, fp := idemScope(actor, "visit-transition:"+id, key), digest(struct {
		Revision int64
		Request  ActivityTransition
	}{revision, request})
	var replay Visit
	if found, err := service.workflowReplay(scope, fp, &replay); err != nil {
		return Visit{}, false, err
	} else if found {
		return replay, true, nil
	}
	if value.Revision != revision {
		return Visit{}, false, ErrConflict
	}
	active := listing.Status == "ACTIVE" && service.verified[listing.OwnerID]
	if !hasAction(visitActions(actor, listing.OwnerID, value, active, service.clock().UTC()), request.Status) {
		return Visit{}, false, ErrForbidden
	}
	value.Status, value.Revision, value.UpdatedAt = request.Status, value.Revision+1, service.clock().UTC()
	value.AllowedActions = visitActions(actor, listing.OwnerID, value, active, service.clock().UTC())
	service.visits[id] = value
	service.saveWorkflow(scope, fp, value)
	return value, false, nil
}
