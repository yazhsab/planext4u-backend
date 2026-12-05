package localverticals

import "strings"

func (service *Service) EditHome(actor Actor, key, id string, revision int64, input HomeListingRequest) (HomeListing, bool, error) {
	if !validHomeEdit(input) {
		return HomeListing{}, false, ErrInvalidRequest
	}
	return service.ownerHomeMemory(actor, key, id, revision, &input)
}
func (service *Service) WithdrawHome(actor Actor, key, id string, revision int64) (HomeListing, bool, error) {
	return service.ownerHomeMemory(actor, key, id, revision, nil)
}
func (service *Service) ownerHomeMemory(actor Actor, key, id string, revision int64, input *HomeListingRequest) (HomeListing, bool, error) {
	if !customer(actor) || !validKey(key) || revision < 1 {
		return HomeListing{}, false, ErrInvalidRequest
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	value := service.homes[id]
	if value == nil || value.tenantID != actor.TenantID || value.country != actor.Country || value.OwnerID != actor.Subject {
		return HomeListing{}, false, ErrNotFound
	}
	operation := "home-edit:" + id
	if input == nil {
		operation = "home-withdraw:" + id
	}
	scope := idemScope(actor, operation, key)
	fingerprint := commandFingerprint(revision, input)
	var receipt HomeListing
	if found, err := service.workflowReplay(scope, fingerprint, &receipt); err != nil {
		return HomeListing{}, false, err
	} else if found {
		return presentHome(actor, *value), true, nil
	}
	if value.Revision != revision || value.Status == "CLOSED" {
		return HomeListing{}, false, ErrConflict
	}
	value.KYCVerified = service.verified[value.OwnerID]
	now := service.clock().UTC()
	if input == nil {
		value.Status = "CLOSED"
	} else {
		if value.Status == "ACTIVE" && !value.KYCVerified {
			return HomeListing{}, false, ErrForbidden
		}
		if input.Price.Currency != service.config.Currency {
			return HomeListing{}, false, ErrInvalidRequest
		}
		applyHomeFacts(value, *input, now)
		value.Estimate = service.estimate(*value)
	}
	value.Revision++
	value.UpdatedAt = now
	result := presentHome(actor, *value)
	service.saveWorkflow(scope, fingerprint, result)
	return result, false, nil
}
func (service *Service) EditClassified(actor Actor, key, id string, revision int64, input ClassifiedRequest) (ClassifiedListing, bool, error) {
	if !validClassifiedEdit(input) {
		return ClassifiedListing{}, false, ErrInvalidRequest
	}
	return service.ownerClassifiedMemory(actor, key, id, revision, &input)
}
func (service *Service) WithdrawClassified(actor Actor, key, id string, revision int64) (ClassifiedListing, bool, error) {
	return service.ownerClassifiedMemory(actor, key, id, revision, nil)
}
func (service *Service) ownerClassifiedMemory(actor Actor, key, id string, revision int64, input *ClassifiedRequest) (ClassifiedListing, bool, error) {
	if !customer(actor) || !validKey(key) || revision < 1 {
		return ClassifiedListing{}, false, ErrInvalidRequest
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	value := service.classifieds[id]
	if value == nil || value.tenantID != actor.TenantID || value.country != actor.Country || value.OwnerID != actor.Subject {
		return ClassifiedListing{}, false, ErrNotFound
	}
	operation := "classified-edit:" + id
	if input == nil {
		operation = "classified-withdraw:" + id
	}
	scope := idemScope(actor, operation, key)
	fingerprint := commandFingerprint(revision, input)
	var receipt ClassifiedListing
	if found, err := service.workflowReplay(scope, fingerprint, &receipt); err != nil {
		return ClassifiedListing{}, false, err
	} else if found {
		return presentClassified(actor, *value), true, nil
	}
	if value.Revision != revision || value.Status == "WITHDRAWN" || input != nil && value.Status == "REMOVED" {
		return ClassifiedListing{}, false, ErrConflict
	}
	now := service.clock().UTC()
	if input == nil {
		value.Status = "WITHDRAWN"
	} else {
		if input.Price.Currency != service.config.Currency {
			return ClassifiedListing{}, false, ErrInvalidRequest
		}
		applyClassifiedFacts(value, *input, service.config.ReviewTerms, 3, now)
		if input.Contact != "" {
			value.contact = strings.TrimSpace(input.Contact)
			value.ContactMasked = maskContact(value.contact)
		}
	}
	value.Revision++
	value.UpdatedAt = now
	result := presentClassified(actor, *value)
	service.saveWorkflow(scope, fingerprint, result)
	return result, false, nil
}
