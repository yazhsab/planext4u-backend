package fulfillment

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
)

func deliveryScopeKey(orderID, shipmentID string) string {
	if shipmentID == "" {
		return orderID
	}
	return orderID + ":" + shipmentID
}

type ShipmentTracking struct {
	OrderID    string            `json:"order_id"`
	ShipmentID string            `json:"shipment_id"`
	DeliveryID string            `json:"delivery_id,omitempty"`
	Status     string            `json:"status"`
	RiderID    string            `json:"rider_id,omitempty"`
	Location   *ShipmentLocation `json:"location,omitempty"`
	UpdatedAt  time.Time         `json:"updated_at"`
}
type ShipmentLocation struct {
	Point      Point     `json:"point"`
	AccuracyM  float64   `json:"accuracy_m"`
	CapturedAt time.Time `json:"captured_at"`
}
type ShipmentFulfillment interface {
	ShipmentConversation(Actor, string, string) (Conversation, error)
	TrackShipment(Actor, string, string) (ShipmentTracking, error)
}

func (service *PostgresService) ShipmentConversation(actor Actor, orderID, shipmentID string) (Conversation, error) {
	if !postgresFulfillmentActor(actor) || !fulfillmentIsUUID(orderID) || !fulfillmentIsUUID(shipmentID) {
		return Conversation{}, ErrForbidden
	}
	ctx, cancel := context.WithTimeout(context.Background(), fulfillmentOperationTimeout)
	defer cancel()
	value, err := loadPostgresConversationWhere(ctx, service.pool, actor.TenantID, actor.Country, "shipment_id", shipmentID, false)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && value.OrderID != orderID {
		return Conversation{}, ErrNotFound
	}
	if err != nil {
		return Conversation{}, err
	}
	if err := authorizeConversation(actor, &value); err != nil {
		return Conversation{}, err
	}
	return value, nil
}
func (service *PostgresService) TrackShipment(actor Actor, orderID, shipmentID string) (ShipmentTracking, error) {
	if !postgresFulfillmentActor(actor) || !fulfillmentIsUUID(orderID) || !fulfillmentIsUUID(shipmentID) {
		return ShipmentTracking{}, ErrForbidden
	}
	ctx, cancel := context.WithTimeout(context.Background(), fulfillmentOperationTimeout)
	defer cancel()
	// Conversation membership, assigned rider, and the duty-bound point must
	// come from the same read snapshot during a reassignment or duty change.
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return ShipmentTracking{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	now := service.Now()
	conversation := Conversation{tenantID: actor.TenantID, country: actor.Country, OrderID: orderID, ShipmentID: shipmentID}
	err = tx.QueryRow(ctx, `SELECT participant_identity_ids::text[],expires_at,blocked FROM fulfillment.conversations
		WHERE tenant_id=$1 AND country=$2 AND order_id=$3 AND shipment_id=$4`, actor.TenantID, actor.Country, orderID, shipmentID).
		Scan(&conversation.ParticipantIDs, &conversation.ExpiresAt, &conversation.Blocked)
	if errors.Is(err, pgx.ErrNoRows) {
		return ShipmentTracking{}, ErrNotFound
	}
	if err != nil {
		return ShipmentTracking{}, err
	}
	if err := authorizeConversation(actor, &conversation); err != nil {
		return ShipmentTracking{}, err
	}
	if conversation.Blocked || !conversation.ExpiresAt.After(now) {
		return ShipmentTracking{}, ErrNotFound
	}
	task, err := scanPostgresTask(tx.QueryRow(ctx, taskSelect+` WHERE tenant_id=$1 AND country=$2 AND order_id=$3 AND shipment_id=$4`, actor.TenantID, actor.Country, orderID, shipmentID))
	if errors.Is(err, pgx.ErrNoRows) {
		return ShipmentTracking{}, ErrNotFound
	}
	if err != nil {
		return ShipmentTracking{}, err
	}
	if !trackingParticipant(actor, &conversation, task.AssignedRiderID) {
		return ShipmentTracking{}, ErrForbidden
	}
	result := trackingTask(task)
	if conversationHasAssignedRider(&conversation, task.AssignedRiderID) && (task.Status == "ASSIGNED" || task.Status == "PICKED_UP") {
		location, err := loadOperationalLocation(ctx, tx, actor.TenantID, actor.Country, task.AssignedRiderID)
		if err == nil && locationFresh(&location, actor.TenantID, actor.Country, now) {
			result.Location = &ShipmentLocation{Point: location.Point, AccuracyM: location.AccuracyM, CapturedAt: *location.CapturedAt}
		}
	}
	return result, nil
}

func conversationHasAssignedRider(conversation *Conversation, riderID string) bool {
	return riderID != "" && len(conversation.ParticipantIDs) >= 3 && conversation.ParticipantIDs[2] == riderID
}

func trackingParticipant(actor Actor, conversation *Conversation, assignedRiderID string) bool {
	if actor.MFAVerified && hasAnyRole(actor, "OPS_ADMIN", "SUPER_ADMIN") {
		return true
	}
	if len(conversation.ParticipantIDs) < 2 {
		return false
	}
	return (hasRole(actor, "CUSTOMER") && conversation.ParticipantIDs[0] == actor.Subject) ||
		(hasAnyRole(actor, "RESTAURANT_VENDOR", "VENDOR") && conversation.ParticipantIDs[1] == actor.Subject) ||
		(hasRole(actor, "RIDER") && assignedRiderID == actor.Subject && conversationHasAssignedRider(conversation, assignedRiderID))
}

func trackingTask(task DeliveryTask) ShipmentTracking {
	return ShipmentTracking{OrderID: task.OrderID, ShipmentID: task.ShipmentID, DeliveryID: task.ID, Status: task.Status, RiderID: task.AssignedRiderID, UpdatedAt: task.UpdatedAt}
}
func (service *Service) ShipmentConversation(actor Actor, orderID, shipmentID string) (Conversation, error) {
	if !validActor(actor) || !safeID(orderID) || !safeID(shipmentID) {
		return Conversation{}, ErrForbidden
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	value := service.conversations[service.conversationOrder[deliveryScopeKey(orderID, shipmentID)]]
	if value == nil {
		return Conversation{}, ErrNotFound
	}
	if err := authorizeConversation(actor, value); err != nil {
		return Conversation{}, err
	}
	return cloneConversation(*value), nil
}
func (service *Service) TrackShipment(actor Actor, orderID, shipmentID string) (ShipmentTracking, error) {
	if !validActor(actor) || !safeID(orderID) || !safeID(shipmentID) {
		return ShipmentTracking{}, ErrForbidden
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	now := service.clock().UTC()
	value := service.conversations[service.conversationOrder[deliveryScopeKey(orderID, shipmentID)]]
	if value == nil || value.OrderID != orderID || value.ShipmentID != shipmentID || value.Blocked || !value.ExpiresAt.After(now) {
		return ShipmentTracking{}, ErrNotFound
	}
	if err := authorizeConversation(actor, value); err != nil {
		return ShipmentTracking{}, err
	}
	for _, task := range service.tasks {
		if task.OrderID == orderID && task.ShipmentID == shipmentID && task.tenantID == actor.TenantID && task.country == actor.Country {
			parties, found := service.participants[task.ID]
			if !found || len(value.ParticipantIDs) < 2 || value.ParticipantIDs[0] != parties.customerID || value.ParticipantIDs[1] != parties.counterpartyID ||
				!trackingParticipant(actor, value, task.AssignedRiderID) {
				return ShipmentTracking{}, ErrForbidden
			}
			result := trackingTask(*task)
			if conversationHasAssignedRider(value, task.AssignedRiderID) && (task.Status == "ASSIGNED" || task.Status == "PICKED_UP") {
				if location := service.operationalLocationLocked(actor.TenantID, actor.Country, task.AssignedRiderID); locationFresh(location, actor.TenantID, actor.Country, now) {
					result.Location = &ShipmentLocation{Point: location.Point, AccuracyM: location.AccuracyM, CapturedAt: *location.CapturedAt}
				}
			}
			return result, nil
		}
	}
	return ShipmentTracking{}, ErrNotFound
}
func (handler *Handler) shipmentConversation(writer http.ResponseWriter, request *http.Request) {
	actor, ok := fulfillmentActorFromRequest(writer, request)
	if !ok {
		return
	}
	service, ok := handler.service.(ShipmentFulfillment)
	if !ok {
		handler.problem(writer, request, ErrSourceUnavailable)
		return
	}
	value, err := service.ShipmentConversation(actor, request.PathValue("order_id"), request.PathValue("shipment_id"))
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeFulfillmentJSON(writer, http.StatusOK, value)
}
func (handler *Handler) shipmentTracking(writer http.ResponseWriter, request *http.Request) {
	actor, ok := fulfillmentActorFromRequest(writer, request)
	if !ok {
		return
	}
	service, ok := handler.service.(ShipmentFulfillment)
	if !ok {
		handler.problem(writer, request, ErrSourceUnavailable)
		return
	}
	value, err := service.TrackShipment(actor, request.PathValue("order_id"), request.PathValue("shipment_id"))
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeFulfillmentJSON(writer, http.StatusOK, value)
}

func cashRequired(value *Money) bool { return value != nil && value.AmountMinor > 0 }
func validCODSeed(value *Money, currency string) bool {
	return value == nil || value.AmountMinor >= 0 && value.Currency == currency
}
func codAmountMinor(value *Money) any {
	if value == nil {
		return nil
	}
	return value.AmountMinor
}
