package fulfillment

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// DispatchAuthority verifies source ownership, currency and readiness before a
// dispatcher can create a rider task. Geometry still comes from approved routing.
type DispatchAuthority interface {
	ValidateDispatch(context.Context, Actor, TaskSeed) error
}
type DeliveryEvent struct {
	CashCollected    bool      `json:"cash_collected,omitempty"`
	ID               string    `json:"id"`
	TenantID         string    `json:"tenant_id"`
	Country          string    `json:"country"`
	TaskID           string    `json:"task_id"`
	Revision         int64     `json:"revision"`
	OrderID          string    `json:"order_id"`
	ShipmentID       string    `json:"shipment_id,omitempty"`
	OrderType        string    `json:"order_type"`
	Status           string    `json:"status"`
	CustomerID       string    `json:"customer_id"`
	CounterpartyID   string    `json:"counterparty_id"`
	RiderID          string    `json:"rider_id"`
	PhotoAssetID     string    `json:"photo_asset_id,omitempty"`
	SignatureAssetID string    `json:"signature_asset_id,omitempty"`
	OccurredAt       time.Time `json:"occurred_at"`
}
type DeliveryEventSink interface {
	ApplyDelivery(context.Context, DeliveryEvent) error
}

func (service *PostgresService) SetDispatchAuthority(authority DispatchAuthority) {
	service.dispatchAuthority = authority
}

func enqueueDeliveryEvent(ctx context.Context, tx pgx.Tx, task DeliveryTask) error {
	if task.Status != "ASSIGNED" && task.Status != "PICKED_UP" && task.Status != "DELIVERED" {
		return nil
	}
	event := DeliveryEvent{ID: fulfillmentUUID("delivery-event", task.ID+":"+strconv.FormatInt(task.Revision, 10)), TenantID: task.tenantID, Country: task.country, TaskID: task.ID, Revision: task.Revision, OrderID: task.OrderID, ShipmentID: task.ShipmentID, CashCollected: task.CashCollected, OrderType: task.OrderType, Status: task.Status, RiderID: task.AssignedRiderID, PhotoAssetID: task.PODBlurredAssetID, SignatureAssetID: task.PODSignatureID, OccurredAt: task.UpdatedAt}
	if err := tx.QueryRow(ctx, `SELECT participant_identity_ids[1]::text,participant_identity_ids[2]::text FROM fulfillment.conversations WHERE tenant_id=$1 AND country=$2 AND order_id=$3 AND shipment_id IS NOT DISTINCT FROM NULLIF($4,'')::uuid`, task.tenantID, task.country, task.OrderID, task.ShipmentID).Scan(&event.CustomerID, &event.CounterpartyID); err != nil {
		return err
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO fulfillment.delivery_sync_outbox (id,tenant_id,country,task_id,task_revision,payload,next_attempt_at,created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$7) ON CONFLICT (task_id,task_revision) DO NOTHING`, event.ID, event.TenantID, event.Country, event.TaskID, event.Revision, payload, event.OccurredAt)
	return err
}

// ProcessDeliveryEvents leases the oldest pending revision per task. Applying a
// sink and acknowledging the lease are separate commits; sinks must be idempotent.
// A crash can repeat an event but cannot skip a previous revision or lose it.
func (service *PostgresService) ProcessDeliveryEvents(ctx context.Context, sink DeliveryEventSink, limit int) (int, error) {
	if sink == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalidRequest
	}
	processed := 0
	var firstFailure error
	for i := 0; i < limit; i++ {
		now := service.Now()
		token := uuid.NewString()
		var id string
		var payload []byte
		var attempts int
		err := service.pool.QueryRow(ctx, `WITH candidate AS (
   SELECT e.id FROM fulfillment.delivery_sync_outbox e
   WHERE e.completed_at IS NULL AND e.next_attempt_at<=$1 AND (e.lease_until IS NULL OR e.lease_until<=$1)
   AND NOT EXISTS (SELECT 1 FROM fulfillment.delivery_sync_outbox prior WHERE prior.task_id=e.task_id AND prior.task_revision<e.task_revision AND prior.completed_at IS NULL)
   ORDER BY e.created_at,e.task_revision LIMIT 1 FOR UPDATE SKIP LOCKED)
   UPDATE fulfillment.delivery_sync_outbox e SET lease_token=$2,lease_until=$3,attempts=e.attempts+1
   FROM candidate c WHERE e.id=c.id RETURNING e.id::text,e.payload,e.attempts`, now, token, now.Add(time.Minute)).Scan(&id, &payload, &attempts)
		if errors.Is(err, pgx.ErrNoRows) {
			break
		}
		if err != nil {
			return processed, err
		}
		var event DeliveryEvent
		applyErr := json.Unmarshal(payload, &event)
		if applyErr == nil {
			applyErr = sink.ApplyDelivery(ctx, event)
		}
		if applyErr == nil {
			result, err := service.pool.Exec(ctx, `UPDATE fulfillment.delivery_sync_outbox SET completed_at=$1,lease_token=NULL,lease_until=NULL WHERE id=$2 AND lease_token=$3`, service.Now(), id, token)
			if err != nil {
				return processed, err
			}
			if result.RowsAffected() != 1 {
				return processed, ErrConflict
			}
			processed++
		} else {
			// Store no provider errors or private payloads in diagnostics. Retry forever
			// with bounded backoff; operations can inspect pending age/attempt counters.
			if firstFailure == nil {
				firstFailure = errors.New("delivery synchronization pending; source lifecycle could not be updated")
			}
			delay := time.Second * time.Duration(1<<min(attempts, 8))
			if _, err := service.pool.Exec(ctx, `UPDATE fulfillment.delivery_sync_outbox SET next_attempt_at=$1,lease_token=NULL,lease_until=NULL WHERE id=$2 AND lease_token=$3`, service.Now().Add(delay), id, token); err != nil {
				return processed, err
			}
		}
	}
	return processed, firstFailure
}
