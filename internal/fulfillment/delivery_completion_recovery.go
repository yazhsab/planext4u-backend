package fulfillment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/jackc/pgx/v5"
)

// DeliveryCompletionRecovery reports whether the exact command committed.
// A changed or foreign assignment never supplies private task details.
type DeliveryCompletionRecovery struct {
	State string        `json:"state"`
	Task  *DeliveryTask `json:"task,omitempty"`
}

func validateDeliveryCompletionRecovery(key, taskID string, revision int64) error {
	if !validKey(key) || !canonicalRiderTaskID(taskID) || revision < 1 || revision == math.MaxInt64 {
		return ErrInvalidRequest
	}
	return nil
}

func riderTaskOperation(taskID, status string) string { return "task:" + status + ":" + taskID }

func deliveryCompletionState(actor Actor, task DeliveryTask, revision int64, committed bool) DeliveryCompletionRecovery {
	if task.AssignedRiderID != actor.Subject {
		return DeliveryCompletionRecovery{State: "CHANGED"}
	}
	if committed && task.Status == "DELIVERED" && task.Revision > revision {
		task.AllowedActions = []string{}
		return DeliveryCompletionRecovery{State: "CONFIRMED", Task: &task}
	}
	if task.Status == "PICKED_UP" && task.Revision == revision {
		return DeliveryCompletionRecovery{State: "OPEN", Task: &task}
	}
	return DeliveryCompletionRecovery{State: "CHANGED"}
}

func (service *Service) RecoverDeliveryCompletion(actor Actor, key, taskID string, revision int64) (DeliveryCompletionRecovery, error) {
	if !validActor(actor) || !hasRole(actor, "RIDER") {
		return DeliveryCompletionRecovery{}, ErrForbidden
	}
	if err := validateDeliveryCompletionRecovery(key, taskID, revision); err != nil {
		return DeliveryCompletionRecovery{}, err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	value := service.tasks[taskID]
	if value == nil || value.tenantID != actor.TenantID || value.country != actor.Country || value.AssignedRiderID != actor.Subject {
		return DeliveryCompletionRecovery{State: "CHANGED"}, nil
	}
	record, found := service.idempotency[idempotencyScope(actor, riderTaskOperation(taskID, "DELIVERED"), key)]
	if found && record.fingerprint != digest(struct {
		Revision int64
		Status   string
	}{revision, "DELIVERED"}) {
		return DeliveryCompletionRecovery{}, ErrIdempotencyConflict
	}
	return deliveryCompletionState(actor, cloneTask(*value), revision, found), nil
}

func (service *PostgresService) RecoverDeliveryCompletion(actor Actor, key, taskID string, revision int64) (DeliveryCompletionRecovery, error) {
	if !postgresFulfillmentActor(actor) || !hasRole(actor, "RIDER") {
		return DeliveryCompletionRecovery{}, ErrForbidden
	}
	if err := validateDeliveryCompletionRecovery(key, taskID, revision); err != nil {
		return DeliveryCompletionRecovery{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), fulfillmentOperationTimeout)
	defer cancel()
	// Read Committed takes the receipt snapshot after waiting for the same
	// command lock used by submission. This check writes no state.
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return DeliveryCompletionRecovery{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	operation := riderTaskOperation(taskID, "DELIVERED")
	if err := fulfillmentCommandLock(ctx, tx, actor, operation, key); err != nil {
		return DeliveryCompletionRecovery{}, err
	}
	value, err := loadPostgresTask(ctx, tx, actor.TenantID, actor.Country, taskID, false)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && value.AssignedRiderID != actor.Subject {
		return DeliveryCompletionRecovery{State: "CHANGED"}, nil
	}
	if err != nil {
		return DeliveryCompletionRecovery{}, err
	}
	var payload []byte
	err = tx.QueryRow(ctx, `SELECT response_payload FROM fulfillment.idempotency_records
		WHERE tenant_id=$1 AND country=$2 AND subject_id=$3 AND operation=$4 AND idempotency_key=$5`,
		actor.TenantID, actor.Country, actor.Subject, operation, key).Scan(&payload)
	found := err == nil
	if found {
		var receipt DeliveryTask
		if err := json.Unmarshal(payload, &receipt); err != nil {
			return DeliveryCompletionRecovery{}, fmt.Errorf("decode delivery completion receipt: %w", err)
		}
		if receipt.ID != taskID || receipt.AssignedRiderID != actor.Subject || receipt.Status != "DELIVERED" || receipt.Revision != revision+1 {
			return DeliveryCompletionRecovery{}, ErrIdempotencyConflict
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return DeliveryCompletionRecovery{}, err
	}
	result := deliveryCompletionState(actor, value, revision, found)
	if result.Task != nil {
		route, err := taskRouting(ctx, tx, actor.TenantID, actor.Country, taskID)
		if err != nil {
			return DeliveryCompletionRecovery{}, err
		}
		if route != nil {
			result.Task.FacilityID = route.FacilityID
		}
	}
	return result, nil
}
