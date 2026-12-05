package fulfillment

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type idempotentResult struct {
	fingerprint string
	resourceID  string
}

type taskParticipants struct {
	customerID     string
	counterpartyID string
}

type offlineReceipt struct {
	fingerprint string
	result      OfflineResult
}

type Service struct {
	clock             func() time.Time
	configuration     Configuration
	mu                sync.Mutex
	requireExactDuty  bool
	sequence          int64
	riders            map[string]*RiderProfile
	duty              map[string]*DutySession
	dutyReceipts      map[string]DutySession
	tasks             map[string]*DeliveryTask
	declines          map[string]OfferDecline
	participants      map[string]taskParticipants
	locations         map[string]*RiderLocation
	locationReceipts  map[string]RiderLocation
	offlineSequence   map[string]int64
	offlineProcessed  map[string]offlineReceipt
	conversations     map[string]*Conversation
	conversationOrder map[string]string
	ledger            map[string]*LedgerEntry
	payouts           map[string]*Payout
	paidEntries       map[string]bool
	attendance        map[string]*AttendanceEntry
	territories       map[string]Territory
	fieldCheckIns     map[string]*FieldCheckIn
	audit             []*AuditEvent
	idempotency       map[string]idempotentResult
}

func NewService(configuration Configuration, clock func() time.Time) (*Service, error) {
	if clock == nil || configuration.CommissionBasisPoints < 0 || configuration.CommissionBasisPoints > 10000 || configuration.TaxBasisPoints < 0 || configuration.TaxBasisPoints > 10000 {
		return nil, ErrInvalidRequest
	}
	if configuration.OfferTTL <= 0 {
		configuration.OfferTTL = 45 * time.Second
	}
	if configuration.LocationTTL <= 0 {
		configuration.LocationTTL = 2 * time.Minute
	}
	if configuration.ChatAfterDeliveryTTL <= 0 {
		configuration.ChatAfterDeliveryTTL = 2 * time.Hour
	}
	if configuration.SettlementCooling <= 0 {
		configuration.SettlementCooling = 48 * time.Hour
	}
	service := &Service{
		clock: clock, configuration: configuration, riders: map[string]*RiderProfile{}, duty: map[string]*DutySession{}, tasks: map[string]*DeliveryTask{}, declines: map[string]OfferDecline{}, participants: map[string]taskParticipants{}, locations: map[string]*RiderLocation{}, locationReceipts: map[string]RiderLocation{}, offlineSequence: map[string]int64{}, conversations: map[string]*Conversation{}, conversationOrder: map[string]string{}, ledger: map[string]*LedgerEntry{}, payouts: map[string]*Payout{}, paidEntries: map[string]bool{}, attendance: map[string]*AttendanceEntry{}, territories: map[string]Territory{}, fieldCheckIns: map[string]*FieldCheckIn{}, audit: []*AuditEvent{}, idempotency: map[string]idempotentResult{},
		dutyReceipts:     map[string]DutySession{},
		offlineProcessed: map[string]offlineReceipt{},
	}
	for _, territory := range configuration.Territories {
		if territory.tenantID == "" {
			territory.tenantID = configuration.TenantID
		}
		if territory.country == "" {
			territory.country = configuration.Country
		}
		if !validTerritory(territory) {
			return nil, ErrInvalidRequest
		}
		service.territories[territory.ID] = cloneTerritory(territory)
	}
	return service, nil
}

func (service *Service) SetRequireExactDuty(required bool) {
	service.mu.Lock()
	defer service.mu.Unlock()
	service.requireExactDuty = required
}

func (service *Service) RegisterRider(actor Actor, key string, request RiderRegistrationRequest) (RiderProfile, bool, error) {
	if !validActor(actor) || !hasRole(actor, "RIDER") || !validKey(key) || !validRiderRegistration(request) {
		return RiderProfile{}, false, ErrInvalidRequest
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	fingerprint := digest(request)
	scope := idempotencyScope(actor, "rider-register", key)
	if previous, ok := service.idempotency[scope]; ok {
		if previous.fingerprint != fingerprint {
			return RiderProfile{}, false, ErrIdempotencyConflict
		}
		return cloneRider(*service.riders[actor.Subject]), true, nil
	}
	if service.riders[actor.Subject] != nil {
		return RiderProfile{}, false, ErrConflict
	}
	now := service.clock().UTC()
	service.sequence++
	value := &RiderProfile{ID: "rider-profile-" + sequenceID(service.sequence), RiderID: actor.Subject, Revision: 1, Status: RiderKYCReview, FullName: strings.TrimSpace(request.FullName), PhoneMasked: request.PhoneMasked, VehicleType: request.VehicleType, VehicleNumber: strings.ToUpper(request.VehicleNumber), Documents: cloneRiderDocuments(request.Documents), BankReference: request.BankReference, BankStatus: "PENDING_VERIFICATION", Zones: append([]string(nil), request.Zones...), MaxConcurrent: 2, AllowedActions: []string{"VIEW_REVIEW_STATUS"}, CreatedAt: now, UpdatedAt: now, tenantID: actor.TenantID, country: actor.Country}
	for index := range value.Documents {
		value.Documents[index].OCRStatus = "REVIEW_REQUIRED"
	}
	service.riders[actor.Subject] = value
	service.idempotency[scope] = idempotentResult{fingerprint: fingerprint, resourceID: value.ID}
	return cloneRider(*value), false, nil
}

func (service *Service) Rider(actor Actor) (RiderProfile, error) {
	if !validActor(actor) || !hasRole(actor, "RIDER") {
		return RiderProfile{}, ErrForbidden
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	value := service.riders[actor.Subject]
	if value == nil || value.tenantID != actor.TenantID || value.country != actor.Country {
		return RiderProfile{}, ErrNotFound
	}
	return cloneRider(*value), nil
}

func (service *Service) ReviewRider(actor Actor, key, riderID string, revision int64, approved bool, reason string) (RiderProfile, bool, error) {
	if !validActor(actor) || !hasAnyRole(actor, "OPS_ADMIN", "SUPER_ADMIN") || !actor.MFAVerified || !validKey(key) || len(strings.TrimSpace(reason)) < 8 {
		if !actor.MFAVerified {
			return RiderProfile{}, false, ErrMFARequired
		}
		return RiderProfile{}, false, ErrForbidden
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	value := service.riders[riderID]
	if value == nil {
		return RiderProfile{}, false, ErrNotFound
	}
	if value.tenantID != actor.TenantID || value.country != actor.Country {
		return RiderProfile{}, false, ErrForbidden
	}
	fingerprint := digest(struct {
		Approved bool
		Reason   string
	}{approved, reason})
	scope := idempotencyScope(actor, "rider-review:"+riderID, key)
	if previous, ok := service.idempotency[scope]; ok {
		if previous.fingerprint != fingerprint {
			return RiderProfile{}, false, ErrIdempotencyConflict
		}
		return cloneRider(*value), true, nil
	}
	if value.Revision != revision || value.Status != RiderKYCReview {
		return RiderProfile{}, false, ErrConflict
	}
	for index := range value.Documents {
		value.Documents[index].OCRStatus = map[bool]string{true: "VERIFIED", false: "REJECTED"}[approved]
	}
	if approved {
		value.Status, value.BankStatus, value.AllowedActions = RiderApproved, "VERIFIED", []string{"START_DUTY", "VIEW_EARNINGS"}
	} else {
		value.Status, value.AllowedActions = RiderSuspended, nil
	}
	value.Revision++
	value.UpdatedAt = service.clock().UTC()
	service.recordAuditLocked(actor, "RIDER_REVIEW", "RIDER_PROFILE", riderID, reason)
	service.idempotency[scope] = idempotentResult{fingerprint: fingerprint, resourceID: value.ID}
	return cloneRider(*value), false, nil
}

func (service *Service) StartDuty(actor Actor, key, zoneID string) (DutySession, bool, error) {
	if !validActor(actor) || !hasRole(actor, "RIDER") || !validKey(key) || !safeID(zoneID) {
		return DutySession{}, false, ErrInvalidRequest
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	fingerprint := digest(zoneID)
	scope := idempotencyScope(actor, "duty-start", key)
	if previous, ok := service.idempotency[scope]; ok {
		if previous.fingerprint != fingerprint {
			return DutySession{}, false, ErrIdempotencyConflict
		}
		return cloneDuty(service.dutyReceipts[scope]), true, nil
	}
	profile := service.riders[actor.Subject]
	if profile == nil || profile.Status != RiderApproved || !contains(profile.Zones, zoneID) || profile.tenantID != actor.TenantID || profile.country != actor.Country {
		return DutySession{}, false, ErrForbidden
	}
	if existing := service.duty[actor.Subject]; existing != nil && existing.Status == "ACTIVE" {
		return DutySession{}, false, ErrConflict
	}
	now := service.clock().UTC()
	service.sequence++
	value := &DutySession{ID: "duty-session-" + sequenceID(service.sequence), RiderID: actor.Subject, Revision: 1, Status: "ACTIVE", StartedAt: now, LastSeenAt: now, ZoneID: zoneID, tenantID: actor.TenantID, country: actor.Country}
	service.duty[actor.Subject] = value
	service.recordAttendanceLocked(actor, value.ID, "DUTY_START", Point{}, "RIDER_APP")
	service.idempotency[scope] = idempotentResult{fingerprint: fingerprint, resourceID: value.ID}
	service.dutyReceipts[scope] = cloneDuty(*value)
	return cloneDuty(*value), false, nil
}

func (service *Service) EndDuty(actor Actor, key string, revision int64) (DutySession, bool, error) {
	return service.endDuty(actor, key, "", revision)
}

func (service *Service) EndDutyForSession(actor Actor, key, dutyID string, revision int64) (DutySession, bool, error) {
	if !safeID(dutyID) || revision < 1 {
		return DutySession{}, false, ErrInvalidRequest
	}
	return service.endDuty(actor, key, dutyID, revision)
}

func (service *Service) endDuty(actor Actor, key, dutyID string, revision int64) (DutySession, bool, error) {
	if !validActor(actor) || !hasRole(actor, "RIDER") || !validKey(key) {
		return DutySession{}, false, ErrForbidden
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	scope := idempotencyScope(actor, "duty-end", key)
	fingerprint := dutyEndFingerprint(dutyID, revision)
	if previous, ok := service.idempotency[scope]; ok {
		if previous.fingerprint != fingerprint {
			return DutySession{}, false, ErrIdempotencyConflict
		}
		return cloneDuty(service.dutyReceipts[scope]), true, nil
	}
	if dutyID == "" && service.requireExactDuty {
		return DutySession{}, false, ErrDutyRequired
	}
	value := service.duty[actor.Subject]
	if value == nil || value.tenantID != actor.TenantID || value.country != actor.Country || value.Status != "ACTIVE" {
		return DutySession{}, false, ErrNotFound
	}
	if dutyID != "" && value.ID != dutyID || value.Revision != revision || service.activeTaskCountLocked(actor.Subject) > 0 {
		return DutySession{}, false, ErrConflict
	}
	now := service.clock().UTC()
	value.Status, value.Revision, value.EndedAt, value.LastSeenAt = "ENDED", value.Revision+1, &now, now
	service.recordAttendanceLocked(actor, value.ID, "DUTY_END", Point{}, "RIDER_APP")
	service.idempotency[scope] = idempotentResult{fingerprint: fingerprint, resourceID: value.ID}
	service.dutyReceipts[scope] = cloneDuty(*value)
	return cloneDuty(*value), false, nil
}

func (service *Service) Duty(actor Actor) (DutySession, error) {
	if !validActor(actor) || !hasRole(actor, "RIDER") {
		return DutySession{}, ErrForbidden
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	value := service.duty[actor.Subject]
	if value == nil || value.tenantID != actor.TenantID || value.country != actor.Country {
		return DutySession{}, ErrNotFound
	}
	result := cloneDuty(*value)
	result.ActiveTasks = service.activeTaskCountLocked(actor.Subject)
	return result, nil
}

func (service *Service) SeedTask(actor Actor, seed TaskSeed) (DeliveryTask, error) {
	if !validActor(actor) || !hasAnyRole(actor, "DISPATCH", "OPS_ADMIN", "SUPER_ADMIN") || !actor.MFAVerified || !validTaskSeed(seed) {
		if !actor.MFAVerified {
			return DeliveryTask{}, ErrMFARequired
		}
		return DeliveryTask{}, ErrInvalidRequest
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	if service.tasks[seed.ID] != nil || service.conversationOrder[deliveryScopeKey(seed.OrderID, seed.ShipmentID)] != "" {
		return DeliveryTask{}, ErrConflict
	}
	now := service.clock().UTC()
	value := &DeliveryTask{ID: seed.ID, Revision: 1, OrderID: seed.OrderID, ShipmentID: seed.ShipmentID, CODAmount: seed.CODAmount, OrderType: seed.OrderType, RegionID: seed.RegionID, TerritoryID: seed.TerritoryID, ZoneID: seed.ZoneID, Status: "READY_FOR_DISPATCH", Pickup: seed.Pickup, Dropoff: seed.Dropoff, DistanceMeters: seed.DistanceMeters, Earning: seed.Earning, AllowedActions: []string{"OFFER"}, UpdatedAt: now, tenantID: actor.TenantID, country: actor.Country, deliveryOTPHash: digest(seed.DeliveryOTP)}
	service.tasks[value.ID] = value
	service.participants[value.ID] = taskParticipants{customerID: seed.CustomerID, counterpartyID: seed.CounterpartyID}
	service.sequence++
	conversation := &Conversation{ID: "conversation-" + sequenceID(service.sequence), OrderID: value.OrderID, ShipmentID: value.ShipmentID, ParticipantIDs: []string{seed.CustomerID, seed.CounterpartyID}, ExpiresAt: now.Add(24 * time.Hour), Messages: []ChatMessage{}, tenantID: actor.TenantID, country: actor.Country}
	service.conversations[conversation.ID], service.conversationOrder[deliveryScopeKey(value.OrderID, value.ShipmentID)] = conversation, conversation.ID
	service.recordAuditLocked(actor, "TASK_CREATED", "DELIVERY_TASK", value.ID, "Dispatch task created")
	return cloneTask(*value), nil
}

func (service *Service) OfferTask(actor Actor, key, taskID string, revision int64) (DeliveryTask, bool, error) {
	if !validActor(actor) || !hasAnyRole(actor, "DISPATCH", "OPS_ADMIN", "SUPER_ADMIN") || !actor.MFAVerified || !validKey(key) {
		if !actor.MFAVerified {
			return DeliveryTask{}, false, ErrMFARequired
		}
		return DeliveryTask{}, false, ErrForbidden
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	value := service.tasks[taskID]
	if value == nil {
		return DeliveryTask{}, false, ErrNotFound
	}
	if value.tenantID != actor.TenantID || value.country != actor.Country {
		return DeliveryTask{}, false, ErrForbidden
	}
	scope := idempotencyScope(actor, "offer:"+taskID, key)
	if previous, ok := service.idempotency[scope]; ok {
		if previous.fingerprint != digest(revision) {
			return DeliveryTask{}, false, ErrIdempotencyConflict
		}
		return cloneTask(*value), true, nil
	}
	if value.Revision != revision || (value.Status != "READY_FOR_DISPATCH" && value.Status != "REASSIGNMENT_REQUIRED") {
		return DeliveryTask{}, false, ErrConflict
	}
	now := service.clock().UTC()
	expires := now.Add(service.configuration.OfferTTL)
	value.Status, value.Revision, value.OfferExpiresAt, value.UpdatedAt = "OFFERED", value.Revision+1, &expires, now
	value.AssignedRiderID, value.AllowedActions = "", []string{"ACCEPT", "DECLINE"}
	service.recordAuditLocked(actor, "TASK_OFFERED", "DELIVERY_TASK", value.ID, "Task published to eligible riders")
	service.idempotency[scope] = idempotentResult{fingerprint: digest(revision), resourceID: value.ID}
	return cloneTask(*value), false, nil
}

func (service *Service) Offers(actor Actor) ([]DeliveryTask, error) {
	if !validActor(actor) || !hasRole(actor, "RIDER") {
		return nil, ErrForbidden
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	profile, duty := service.riders[actor.Subject], service.duty[actor.Subject]
	if profile == nil || profile.Status != RiderApproved || profile.tenantID != actor.TenantID || profile.country != actor.Country {
		return nil, ErrForbidden
	}
	if duty == nil || duty.Status != "ACTIVE" {
		return []DeliveryTask{}, nil
	}
	now := service.clock().UTC()
	values := []DeliveryTask{}
	for _, value := range service.tasks {
		if value.tenantID == actor.TenantID && value.country == actor.Country && value.Status == "OFFERED" && value.OfferExpiresAt != nil && value.OfferExpiresAt.After(now) && value.ZoneID == duty.ZoneID && !service.hasDeclinedLocked(actor, value.ID) {
			values = append(values, cloneTask(*value))
		}
	}
	sort.Slice(values, func(i, j int) bool { return values[i].OfferExpiresAt.Before(*values[j].OfferExpiresAt) })
	return values, nil
}

func (service *Service) AcceptOffer(actor Actor, key, taskID string, revision int64) (DeliveryTask, bool, error) {
	if !validActor(actor) || !hasRole(actor, "RIDER") || !validKey(key) {
		return DeliveryTask{}, false, ErrForbidden
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	value := service.tasks[taskID]
	if value == nil {
		return DeliveryTask{}, false, ErrNotFound
	}
	scope := idempotencyScope(actor, "accept:"+taskID, key)
	fingerprint := digest(revision)
	if previous, ok := service.idempotency[scope]; ok {
		if previous.fingerprint != fingerprint {
			return DeliveryTask{}, false, ErrIdempotencyConflict
		}
		return cloneTask(*value), true, nil
	}
	profile, duty := service.riders[actor.Subject], service.duty[actor.Subject]
	if profile == nil || duty == nil || profile.Status != RiderApproved || duty.Status != "ACTIVE" || duty.ZoneID != value.ZoneID || value.tenantID != actor.TenantID || value.country != actor.Country {
		return DeliveryTask{}, false, ErrForbidden
	}
	if value.OfferExpiresAt == nil || !value.OfferExpiresAt.After(service.clock().UTC()) {
		return DeliveryTask{}, false, ErrOfferExpired
	}
	if value.Revision != revision || value.Status != "OFFERED" || value.AssignedRiderID != "" {
		return DeliveryTask{}, false, ErrConflict
	}
	if service.hasDeclinedLocked(actor, taskID) {
		return DeliveryTask{}, false, ErrConflict
	}
	if service.activeTaskCountLocked(actor.Subject) >= profile.MaxConcurrent {
		return DeliveryTask{}, false, ErrConflict
	}
	now := service.clock().UTC()
	value.Status, value.Revision, value.AssignedRiderID, value.AcceptedAt, value.UpdatedAt = "ASSIGNED", value.Revision+1, actor.Subject, &now, now
	value.AllowedActions = []string{"NAVIGATE_PICKUP", "MARK_PICKED_UP"}
	duty.LastSeenAt = now
	conversation := service.conversations[service.conversationOrder[deliveryScopeKey(value.OrderID, value.ShipmentID)]]
	if conversation != nil && !contains(conversation.ParticipantIDs, actor.Subject) {
		conversation.ParticipantIDs = append(conversation.ParticipantIDs, actor.Subject)
	}
	service.idempotency[scope] = idempotentResult{fingerprint: fingerprint, resourceID: value.ID}
	return cloneTask(*value), false, nil
}

func (service *Service) DeclineOffer(actor Actor, key, taskID string, revision int64, request OfferDeclineRequest) (OfferDecline, bool, error) {
	if !validActor(actor) || !hasRole(actor, "RIDER") || !validKey(key) || !validOfferDecline(request) {
		return OfferDecline{}, false, ErrInvalidRequest
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	value := service.tasks[taskID]
	if value == nil {
		return OfferDecline{}, false, ErrNotFound
	}
	scope := idempotencyScope(actor, "decline:"+taskID, key)
	fingerprint := digest(struct {
		Revision int64
		Request  OfferDeclineRequest
	}{revision, normalizedOfferDecline(request)})
	declineKey := offerDeclineScope(actor, taskID)
	if previous, ok := service.idempotency[scope]; ok {
		if previous.fingerprint != fingerprint {
			return OfferDecline{}, false, ErrIdempotencyConflict
		}
		return service.declines[declineKey], true, nil
	}
	profile, duty := service.riders[actor.Subject], service.duty[actor.Subject]
	if profile == nil || duty == nil || profile.Status != RiderApproved || duty.Status != "ACTIVE" || duty.ZoneID != value.ZoneID || value.tenantID != actor.TenantID || value.country != actor.Country {
		return OfferDecline{}, false, ErrForbidden
	}
	if value.OfferExpiresAt == nil || !value.OfferExpiresAt.After(service.clock().UTC()) {
		return OfferDecline{}, false, ErrOfferExpired
	}
	if value.Revision != revision || value.Status != "OFFERED" || value.AssignedRiderID != "" {
		return OfferDecline{}, false, ErrConflict
	}
	if _, exists := service.declines[declineKey]; exists {
		return OfferDecline{}, false, ErrConflict
	}
	normalized := normalizedOfferDecline(request)
	decline := OfferDecline{TaskID: taskID, TaskRevision: revision, ReasonCode: normalized.ReasonCode, Note: normalized.Note, DeclinedAt: service.clock().UTC(), tenantID: actor.TenantID, country: actor.Country, riderID: actor.Subject}
	service.declines[declineKey] = decline
	service.idempotency[scope] = idempotentResult{fingerprint: fingerprint, resourceID: taskID}
	service.recordAuditLocked(actor, "OFFER_DECLINED", "DELIVERY_TASK", taskID, "Rider declined offer: "+decline.ReasonCode)
	return decline, false, nil
}

func (service *Service) hasDeclinedLocked(actor Actor, taskID string) bool {
	_, found := service.declines[offerDeclineScope(actor, taskID)]
	return found
}

func offerDeclineScope(actor Actor, taskID string) string {
	return actor.TenantID + ":" + actor.Country + ":" + actor.Subject + ":" + taskID
}

func (service *Service) UpdateLocation(actor Actor, key string, input LocationUpdate) (RiderLocation, bool, error) {
	return service.updateLocation(actor, key, "", input)
}

func (service *Service) UpdateLocationForDuty(actor Actor, key, dutyID string, input LocationUpdate) (RiderLocation, bool, error) {
	if !safeID(dutyID) {
		return RiderLocation{}, false, ErrInvalidRequest
	}
	return service.updateLocation(actor, key, dutyID, input)
}

func (service *Service) updateLocation(actor Actor, key, dutyID string, input LocationUpdate) (RiderLocation, bool, error) {
	if !validActor(actor) || !hasRole(actor, "RIDER") || !validKey(key) || !validLocationUpdate(input) {
		return RiderLocation{}, false, ErrInvalidRequest
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	return service.updateLocationLocked(actor, key, dutyID, input)
}

func (service *Service) updateLocationLocked(actor Actor, key, dutyID string, input LocationUpdate) (RiderLocation, bool, error) {
	scope := idempotencyScope(actor, "location", key)
	fingerprint := locationFingerprint(dutyID, input)
	if previous, ok := service.idempotency[scope]; ok {
		if previous.fingerprint != fingerprint {
			return RiderLocation{}, false, ErrIdempotencyConflict
		}
		receipt, found := service.locationReceipts[scope]
		if !found {
			return RiderLocation{}, false, ErrIdempotencyConflict
		}
		return cloneLocation(receipt), true, nil
	}
	if dutyID == "" && service.requireExactDuty {
		return RiderLocation{}, false, ErrDutyRequired
	}
	profile := service.riders[actor.Subject]
	if profile == nil || profile.Status != RiderApproved || profile.tenantID != actor.TenantID || profile.country != actor.Country {
		return RiderLocation{}, false, ErrForbidden
	}
	duty := service.duty[actor.Subject]
	if duty == nil || duty.Status != "ACTIVE" || duty.tenantID != actor.TenantID || duty.country != actor.Country {
		if dutyID != "" {
			return RiderLocation{}, false, ErrNotFound
		}
		return RiderLocation{}, false, ErrForbidden
	}
	if dutyID != "" && dutyID != duty.ID {
		return RiderLocation{}, false, ErrConflict
	}
	if input.CapturedAt.Before(duty.StartedAt) {
		return RiderLocation{}, false, ErrLocationStale
	}
	existing := service.locations[actor.Subject]
	if existing != nil && (input.Sequence <= existing.Sequence || existing.CapturedAt != nil && input.CapturedAt.Before(*existing.CapturedAt)) {
		return RiderLocation{}, false, ErrLocationStale
	}
	now := service.clock().UTC()
	captured, expires, err := locationWindow(now, input.CapturedAt, service.configuration.LocationTTL)
	if err != nil {
		return RiderLocation{}, false, err
	}
	value := &RiderLocation{RiderID: actor.Subject, Sequence: input.Sequence, Point: input.Point, AccuracyM: input.AccuracyM, CapturedAt: &captured, UpdatedAt: now, ExpiresAt: expires, dutySessionID: duty.ID, tenantID: actor.TenantID, country: actor.Country}
	service.locations[actor.Subject] = value
	duty.LastSeenAt = now
	service.idempotency[scope] = idempotentResult{fingerprint: fingerprint, resourceID: actor.Subject}
	service.locationReceipts[scope] = cloneLocation(*value)
	return cloneLocation(*value), false, nil
}

func (service *Service) Location(actor Actor, riderID string) (RiderLocation, error) {
	if !validActor(actor) || !hasAnyRole(actor, "DISPATCH", "OPS_ADMIN", "SUPER_ADMIN", "CUSTOMER", "RESTAURANT_VENDOR", "VENDOR") {
		return RiderLocation{}, ErrForbidden
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	now := service.clock().UTC()
	if !actor.MFAVerified || !hasAnyRole(actor, "DISPATCH", "OPS_ADMIN", "SUPER_ADMIN") {
		authorized := false
		for _, task := range service.tasks {
			if task.tenantID != actor.TenantID || task.country != actor.Country || task.AssignedRiderID != riderID || (task.Status != "ASSIGNED" && task.Status != "PICKED_UP") {
				continue
			}
			conversation := service.conversations[service.conversationOrder[deliveryScopeKey(task.OrderID, task.ShipmentID)]]
			if conversation == nil || conversation.tenantID != actor.TenantID || conversation.country != actor.Country ||
				conversation.OrderID != task.OrderID || conversation.ShipmentID != task.ShipmentID ||
				conversation.Blocked || !conversation.ExpiresAt.After(now) || !conversationHasAssignedRider(conversation, riderID) {
				continue
			}
			parties := service.participants[task.ID]
			if (hasRole(actor, "CUSTOMER") && parties.customerID == actor.Subject && conversation.ParticipantIDs[0] == actor.Subject) ||
				(hasAnyRole(actor, "RESTAURANT_VENDOR", "VENDOR") && parties.counterpartyID == actor.Subject && conversation.ParticipantIDs[1] == actor.Subject) {
				authorized = true
				break
			}
		}
		if !authorized {
			return RiderLocation{}, ErrNotFound
		}
	}
	value := service.operationalLocationLocked(actor.TenantID, actor.Country, riderID)
	if value == nil {
		return RiderLocation{}, ErrNotFound
	}
	if !locationFresh(value, actor.TenantID, actor.Country, now) {
		return RiderLocation{}, ErrLocationStale
	}
	return cloneLocation(*value), nil
}

func (service *Service) MarkPickedUp(actor Actor, key, taskID string, revision int64) (DeliveryTask, bool, error) {
	return service.riderTaskTransition(actor, key, taskID, revision, "PICKED_UP", func(value *DeliveryTask, now time.Time) error {
		value.PickedUpAt = &now
		value.AllowedActions = []string{"NAVIGATE_DROPOFF", "COMPLETE_DELIVERY"}
		return nil
	})
}

func (service *Service) CompleteDelivery(actor Actor, key, taskID string, revision int64, request CompletionRequest) (DeliveryTask, bool, error) {
	if !strings.HasPrefix(request.BlurredPhotoAssetID, "asset-blurred-") || (!safeID(request.SignatureAssetID) && request.OTP == "") {
		return DeliveryTask{}, false, ErrInvalidRequest
	}
	return service.riderTaskTransition(actor, key, taskID, revision, "DELIVERED", func(value *DeliveryTask, now time.Time) error {
		if cashRequired(value.CODAmount) != request.CashCollected {
			return ErrInvalidRequest
		}
		value.CashCollected = request.CashCollected
		if request.OTP != "" && digest(request.OTP) != value.deliveryOTPHash {
			return ErrForbidden
		}
		value.DeliveredAt = &now
		value.PODBlurredAssetID, value.PODSignatureID = request.BlurredPhotoAssetID, request.SignatureAssetID
		value.AllowedActions = nil
		service.createEarningLocked(value)
		if conversation := service.conversations[service.conversationOrder[deliveryScopeKey(value.OrderID, value.ShipmentID)]]; conversation != nil {
			conversation.ExpiresAt = now.Add(service.configuration.ChatAfterDeliveryTTL)
		}
		return nil
	})
}

func (service *Service) riderTaskTransition(actor Actor, key, taskID string, revision int64, status string, mutation func(*DeliveryTask, time.Time) error) (DeliveryTask, bool, error) {
	if !validActor(actor) || !hasRole(actor, "RIDER") || !validKey(key) {
		return DeliveryTask{}, false, ErrForbidden
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	value := service.tasks[taskID]
	if value == nil {
		return DeliveryTask{}, false, ErrNotFound
	}
	fingerprint := digest(struct {
		Revision int64
		Status   string
	}{revision, status})
	scope := idempotencyScope(actor, riderTaskOperation(taskID, status), key)
	if previous, ok := service.idempotency[scope]; ok {
		if previous.fingerprint != fingerprint {
			return DeliveryTask{}, false, ErrIdempotencyConflict
		}
		return cloneTask(*value), true, nil
	}
	if value.AssignedRiderID != actor.Subject || value.tenantID != actor.TenantID || value.country != actor.Country {
		return DeliveryTask{}, false, ErrForbidden
	}
	allowedFrom := map[string]string{"PICKED_UP": "ASSIGNED", "DELIVERED": "PICKED_UP"}
	if value.Revision != revision || value.Status != allowedFrom[status] {
		return DeliveryTask{}, false, ErrInvalidTransition
	}
	now := service.clock().UTC()
	if err := mutation(value, now); err != nil {
		return DeliveryTask{}, false, err
	}
	value.Status, value.Revision, value.UpdatedAt = status, value.Revision+1, now
	service.idempotency[scope] = idempotentResult{fingerprint: fingerprint, resourceID: value.ID}
	return cloneTask(*value), false, nil
}

func (service *Service) Tasks(actor Actor) ([]DeliveryTask, error) {
	if !validActor(actor) || !hasAnyRole(actor, "RIDER", "DISPATCH", "OPS_ADMIN", "SUPER_ADMIN", "FRANCHISE_ADMIN") {
		return nil, ErrForbidden
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	values := []DeliveryTask{}
	for _, value := range service.tasks {
		if value.tenantID != actor.TenantID || value.country != actor.Country {
			continue
		}
		if hasRole(actor, "RIDER") && value.AssignedRiderID != actor.Subject {
			continue
		}
		if hasRole(actor, "FRANCHISE_ADMIN") && !service.actorOwnsTerritory(actor.Subject, value.TerritoryID) {
			continue
		}
		values = append(values, cloneTask(*value))
	}
	sort.Slice(values, func(i, j int) bool { return values[i].UpdatedAt.After(values[j].UpdatedAt) })
	return values, nil
}

func (service *Service) RiderTasksByID(actor Actor, taskID string) ([]DeliveryTask, error) {
	if !validActor(actor) || !hasRole(actor, "RIDER") {
		return nil, ErrForbidden
	}
	if !canonicalRiderTaskID(taskID) {
		return nil, ErrInvalidRequest
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	task := service.tasks[taskID]
	if task == nil || task.tenantID != actor.TenantID || task.country != actor.Country || task.AssignedRiderID != actor.Subject {
		return []DeliveryTask{}, nil
	}
	return []DeliveryTask{cloneTask(*task)}, nil
}

func (service *Service) Reassign(actor Actor, key, taskID string, revision int64, reason string) (DeliveryTask, bool, error) {
	if !validActor(actor) || !hasAnyRole(actor, "DISPATCH", "OPS_ADMIN", "SUPER_ADMIN") || !actor.MFAVerified || !validKey(key) || len(strings.TrimSpace(reason)) < 8 {
		if !actor.MFAVerified {
			return DeliveryTask{}, false, ErrMFARequired
		}
		return DeliveryTask{}, false, ErrForbidden
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	value := service.tasks[taskID]
	if value == nil {
		return DeliveryTask{}, false, ErrNotFound
	}
	scope := idempotencyScope(actor, "reassign:"+taskID, key)
	fingerprint := digest(struct {
		Revision int64
		Reason   string
	}{revision, reason})
	if previous, ok := service.idempotency[scope]; ok {
		if previous.fingerprint != fingerprint {
			return DeliveryTask{}, false, ErrIdempotencyConflict
		}
		return cloneTask(*value), true, nil
	}
	if value.Revision != revision || (value.Status != "ASSIGNED" && value.Status != "REASSIGNMENT_REQUIRED") {
		return DeliveryTask{}, false, ErrInvalidTransition
	}
	now := service.clock().UTC()
	expires := now.Add(service.configuration.OfferTTL)
	value.Status, value.Revision, value.AssignedRiderID, value.OfferExpiresAt, value.UpdatedAt = "OFFERED", value.Revision+1, "", &expires, now
	value.ReassignmentCount++
	if conversation := service.conversations[service.conversationOrder[deliveryScopeKey(value.OrderID, value.ShipmentID)]]; conversation != nil && len(conversation.ParticipantIDs) > 2 {
		conversation.ParticipantIDs = append([]string{}, conversation.ParticipantIDs[:2]...)
	}
	value.AllowedActions = []string{"ACCEPT"}
	service.recordAuditLocked(actor, "TASK_REASSIGNED", "DELIVERY_TASK", value.ID, reason)
	service.idempotency[scope] = idempotentResult{fingerprint: fingerprint, resourceID: value.ID}
	return cloneTask(*value), false, nil
}

func (service *Service) RecoverOffline(actor Actor, commands []OfflineCommand) ([]OfflineResult, error) {
	if !validActor(actor) || !hasRole(actor, "RIDER") || len(commands) == 0 || len(commands) > 100 {
		return nil, ErrInvalidRequest
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	sorted := append([]OfflineCommand(nil), commands...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].DeviceSequence < sorted[j].DeviceSequence })
	sequenceScope := idempotencyScope(actor, "offline", "")
	expected := service.offlineSequence[sequenceScope] + 1
	results := make([]OfflineResult, 0, len(sorted))
	for _, command := range sorted {
		commandScope := idempotencyScope(actor, "offline", command.CommandID)
		fingerprint := digest(command)
		if previous, ok := service.offlineProcessed[commandScope]; ok {
			if previous.fingerprint != fingerprint {
				return nil, ErrIdempotencyConflict
			}
			results = append(results, previous.result)
			continue
		}
		if !validKey(command.CommandID) || command.DeviceSequence != expected {
			return nil, ErrConflict
		}
		result := OfflineResult{DeviceSequence: command.DeviceSequence, CommandID: command.CommandID, Status: "APPLIED"}
		switch command.Kind {
		case "LOCATION":
			dutyID, err := offlineLocationDutyID(command.Payload)
			if err != nil {
				return nil, err
			}
			if dutyID == "" && service.requireExactDuty {
				result.Status, result.ErrorCode = "SKIPPED", dutyRequiredCode
				break
			}
			location, err := locationFromPayload(command.Payload)
			if err != nil {
				return nil, err
			}
			location.Sequence = 1
			if current := service.locations[actor.Subject]; current != nil {
				location.Sequence = current.Sequence + 1
			}
			if !validLocationUpdate(location) {
				return nil, ErrInvalidRequest
			}
			if _, _, err := service.updateLocationLocked(actor, command.CommandID, dutyID, location); err != nil {
				return nil, err
			}
			result.ResourceStatus = "LOCATION_UPDATED"
		case "PICKUP":
			value := service.tasks[command.TaskID]
			if value == nil || value.tenantID != actor.TenantID || value.country != actor.Country || value.AssignedRiderID != actor.Subject || value.Revision != command.Revision || value.Status != "ASSIGNED" {
				return nil, ErrConflict
			}
			now := service.clock().UTC()
			value.Status, value.Revision, value.PickedUpAt, value.UpdatedAt = "PICKED_UP", value.Revision+1, &now, now
			value.AllowedActions = []string{"NAVIGATE_DROPOFF", "COMPLETE_DELIVERY"}
			result.ResourceStatus = value.Status
		default:
			return nil, ErrInvalidRequest
		}
		service.offlineSequence[sequenceScope] = command.DeviceSequence
		expected++
		service.offlineProcessed[commandScope] = offlineReceipt{fingerprint: fingerprint, result: result}
		results = append(results, result)
	}
	return results, nil
}

func locationFromPayload(payload map[string]any) (LocationUpdate, error) {
	latitude, latOK := number(payload["latitude"])
	longitude, lonOK := number(payload["longitude"])
	accuracy, accuracyOK := number(payload["accuracy_m"])
	captured, capturedOK := payload["captured_at"].(string)
	parsed, err := time.Parse(time.RFC3339, captured)
	if !latOK || !lonOK || !accuracyOK || !capturedOK || err != nil {
		return LocationUpdate{}, ErrInvalidRequest
	}
	return LocationUpdate{Point: Point{Latitude: latitude, Longitude: longitude}, AccuracyM: accuracy, CapturedAt: parsed.UTC()}, nil
}

func number(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case int:
		return float64(typed), true
	case json.Number:
		parsed, err := typed.Float64()
		return parsed, err == nil
	default:
		return 0, false
	}
}

func (service *Service) activeTaskCountLocked(riderID string) int {
	count := 0
	for _, value := range service.tasks {
		if value.AssignedRiderID == riderID && (value.Status == "ASSIGNED" || value.Status == "PICKED_UP") {
			count++
		}
	}
	return count
}

func (service *Service) createEarningLocked(task *DeliveryTask) {
	if task.AssignedRiderID == "" {
		return
	}
	commission := task.Earning.AmountMinor * service.configuration.CommissionBasisPoints / 10000
	tax := commission * service.configuration.TaxBasisPoints / 10000
	service.sequence++
	now := service.clock().UTC()
	entry := &LedgerEntry{ID: "ledger-entry-" + sequenceID(service.sequence), AccountID: task.AssignedRiderID, ReferenceID: task.ID, Kind: "RIDER_DELIVERY_EARNING", Gross: task.Earning, Commission: Money{AmountMinor: commission, Currency: task.Earning.Currency}, Tax: Money{AmountMinor: tax, Currency: task.Earning.Currency}, Net: Money{AmountMinor: task.Earning.AmountMinor - commission - tax, Currency: task.Earning.Currency}, CalculationVersion: "rider-commission-v1", AvailableAt: now.Add(service.configuration.SettlementCooling), CreatedAt: now, tenantID: task.tenantID, country: task.country}
	service.ledger[entry.ID] = entry
}

func (service *Service) recordAttendanceLocked(actor Actor, sessionID, kind string, point Point, source string) AttendanceEntry {
	service.sequence++
	value := AttendanceEntry{ID: "attendance-" + sequenceID(service.sequence), SubjectID: actor.Subject, SessionID: sessionID, Kind: kind, Point: point, RecordedAt: service.clock().UTC(), Source: source, tenantID: actor.TenantID, country: actor.Country}
	service.attendance[value.ID] = &value
	return value
}

func (service *Service) recordAuditLocked(actor Actor, action, resourceType, resourceID, reason string) {
	service.sequence++
	service.audit = append(service.audit, &AuditEvent{ID: "fulfillment-audit-" + sequenceID(service.sequence), ActorID: actor.Subject, Action: action, ResourceType: resourceType, ResourceID: resourceID, Reason: strings.TrimSpace(reason), CreatedAt: service.clock().UTC(), tenantID: actor.TenantID, country: actor.Country})
}

func validRiderRegistration(value RiderRegistrationRequest) bool {
	if len(strings.TrimSpace(value.FullName)) < 2 || (value.PhoneMasked != "" && !regexp.MustCompile(`^\*{2,8}[0-9]{4}$`).MatchString(value.PhoneMasked)) || !regexp.MustCompile(`^[A-Z_]{3,24}$`).MatchString(value.VehicleType) || len(strings.TrimSpace(value.VehicleNumber)) < 4 || !regexp.MustCompile(`^bankref_[A-Za-z0-9_-]{8,100}$`).MatchString(value.BankReference) || len(value.Documents) < 1 || len(value.Zones) == 0 {
		return false
	}
	for _, document := range value.Documents {
		if !regexp.MustCompile(`^[A-Z_]{2,40}$`).MatchString(document.Kind) || !safeID(document.AssetID) {
			return false
		}
	}
	for _, zone := range value.Zones {
		if !safeID(zone) {
			return false
		}
	}
	return true
}

func validTaskSeed(value TaskSeed) bool {
	return validCODSeed(value.CODAmount, value.Earning.Currency) && (value.ShipmentID == "" || value.OrderType == "PRODUCT" && safeID(value.ShipmentID)) && safeID(value.ID) && safeID(value.OrderID) && safeID(value.OrderType) && safeID(value.RegionID) && safeID(value.TerritoryID) && safeID(value.ZoneID) && validPoint(value.Pickup.Point) && validPoint(value.Dropoff.Point) && safeID(value.Pickup.AddressToken) && safeID(value.Dropoff.AddressToken) && (value.DistanceMeters > 0 || value.FacilityID != "" && value.DistanceMeters == 0) && value.Earning.AmountMinor > 0 && regexp.MustCompile(`^[A-Z]{3}$`).MatchString(value.Earning.Currency) && regexp.MustCompile(`^[0-9]{6}$`).MatchString(value.DeliveryOTP) && safeID(value.CustomerID) && safeID(value.CounterpartyID)
}

func normalizedOfferDecline(value OfferDeclineRequest) OfferDeclineRequest {
	return OfferDeclineRequest{ReasonCode: strings.ToUpper(strings.TrimSpace(value.ReasonCode)), Note: strings.TrimSpace(value.Note)}
}

func validOfferDecline(value OfferDeclineRequest) bool {
	value = normalizedOfferDecline(value)
	if len(value.Note) > 240 || (value.ReasonCode == "OTHER" && len(value.Note) < 3) {
		return false
	}
	switch value.ReasonCode {
	case "TOO_FAR", "VEHICLE_OR_CAPACITY", "ENDING_DUTY", "SAFETY_CONCERN", "OTHER":
		return true
	default:
		return false
	}
}

func validTerritory(value Territory) bool {
	return safeID(value.ID) && safeID(value.RegionID) && safeID(value.FranchiseID) && len(strings.TrimSpace(value.Name)) >= 3 && validPoint(value.Center) && value.RadiusKM > 0 && value.RadiusKM <= 500 && len(value.PostalCodes) > 0
}
func validActor(value Actor) bool {
	return safeID(value.TenantID) && regexp.MustCompile(`^[A-Z]{2}$`).MatchString(value.Country) && safeID(value.Subject) && len(value.Roles) > 0
}
func validKey(value string) bool { return len(value) >= 16 && len(value) <= 128 && safeID(value) }
func safeID(value string) bool {
	return regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`).MatchString(value)
}
func validPoint(value Point) bool {
	return value.Latitude >= -90 && value.Latitude <= 90 && value.Longitude >= -180 && value.Longitude <= 180
}
func hasRole(actor Actor, role string) bool {
	for _, candidate := range actor.Roles {
		if strings.TrimSpace(candidate) == role {
			return true
		}
	}
	return false
}
func hasAnyRole(actor Actor, roles ...string) bool {
	for _, role := range roles {
		if hasRole(actor, role) {
			return true
		}
	}
	return false
}
func contains(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}
func sequenceID(value int64) string { return fmt.Sprintf("%010d", value) }
func idempotencyScope(actor Actor, operation, key string) string {
	return actor.TenantID + ":" + actor.Country + ":" + actor.Subject + ":" + operation + ":" + key
}
func digest(value any) string {
	encoded, _ := json.Marshal(value)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}
func cloneRiderDocuments(values []RiderDocument) []RiderDocument {
	return append([]RiderDocument{}, values...)
}
func cloneRider(value RiderProfile) RiderProfile {
	value.Documents = cloneRiderDocuments(value.Documents)
	value.Zones = append([]string{}, value.Zones...)
	value.AllowedActions = append([]string{}, value.AllowedActions...)
	return value
}
func cloneTask(value DeliveryTask) DeliveryTask {
	if value.CODAmount != nil {
		amount := *value.CODAmount
		value.CODAmount = &amount
	}
	value.AllowedActions = append([]string{}, value.AllowedActions...)
	return value
}
func cloneTerritory(value Territory) Territory {
	value.PostalCodes = append([]string{}, value.PostalCodes...)
	return value
}
func haversineMeters(first, second Point) float64 {
	const radius = 6371000.0
	p1, p2 := first.Latitude*math.Pi/180, second.Latitude*math.Pi/180
	dlat, dlon := (second.Latitude-first.Latitude)*math.Pi/180, (second.Longitude-first.Longitude)*math.Pi/180
	a := math.Sin(dlat/2)*math.Sin(dlat/2) + math.Cos(p1)*math.Cos(p2)*math.Sin(dlon/2)*math.Sin(dlon/2)
	return radius * 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
}
func (service *Service) actorOwnsTerritory(franchiseID, territoryID string) bool {
	territory := service.territories[territoryID]
	return territory.ID != "" && territory.FranchiseID == franchiseID
}
func parseInt(value any) (int64, bool) {
	switch typed := value.(type) {
	case float64:
		return int64(typed), float64(int64(typed)) == typed
	case string:
		parsed, err := strconv.ParseInt(typed, 10, 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}
