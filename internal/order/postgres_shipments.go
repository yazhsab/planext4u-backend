package order

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func (service *PostgresService) GetShipment(scope Scope, orderID, id string) (Shipment, error) {
	value, err := service.Get(scope, orderID)
	if err != nil {
		return Shipment{}, err
	}
	index := shipmentIndex(value, id)
	if index < 0 {
		return Shipment{}, ErrOrderNotFound
	}
	return cloneShipment(value.Shipments[index]), nil
}

func (service *PostgresService) EnsureShipments(scope Scope, orderID string) (Order, error) {
	if !postgresOrderScope(scope) || !orderUUID(orderID) {
		return Order{}, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(context.Background(), orderOperationTimeout)
	defer cancel()
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Order{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	value, found, err := loadPostgresOrder(ctx, tx, scope, orderID, true)
	if err != nil {
		return Order{}, err
	}
	if !found {
		return Order{}, ErrOrderNotFound
	}
	if len(value.Shipments) > 0 || (value.Status != StatusPendingPayment && value.Status != StatusPlaced) || (value.Snapshot.WalletApplied.AmountMinor > 0 && (value.Snapshot.WalletPointValueMinor <= 0 || value.Snapshot.WalletAllocationVersion != WalletAllocationPerUnit)) {
		return value, nil
	}
	shipments, err := PlanShipments(value.Snapshot, value.ID, value.Status, service.clock().UTC())
	if err != nil {
		return Order{}, err
	}
	if len(shipments) == 0 {
		return value, nil
	}
	value.Shipments = shipments
	applyPlannedWalletSnapshot(&value)
	value.Revision++
	value.UpdatedAt = service.clock().UTC()
	if err := persistPostgresOrder(ctx, tx, value, false); err != nil {
		return Order{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Order{}, err
	}
	return value, nil
}
func (service *PostgresService) TransitionShipment(scope Scope, key, orderID, id string, revision int64, target Status, actor, reason string) (Order, bool, error) {
	if !postgresOrderScope(scope) || !orderUUID(orderID) || !orderUUID(id) || !validShipmentCommand(scope, key, orderID, id, revision, actor, reason) {
		return Order{}, false, ErrInvalidRequest
	}
	return service.mutateShipment(scope, key, orderID, id, revision, target, actor, reason, nil)
}
func (service *PostgresService) RecordShipmentPOD(scope Scope, key, orderID, id string, revision int64, proof Proof) (Order, bool, error) {
	if !postgresOrderScope(scope) || !orderUUID(orderID) || !orderUUID(id) || !validShipmentCommand(scope, key, orderID, id, revision, "RIDER", "") || !validProof(proof) || (proof.PhotoAssetID != "" && !orderUUID(proof.PhotoAssetID)) {
		return Order{}, false, ErrProofRequired
	}
	return service.mutateShipment(scope, key, orderID, id, revision, StatusDeliveredPendingConfirmation, "RIDER", "", &proof)
}
func (service *PostgresService) mutateShipment(scope Scope, key, orderID, id string, revision int64, target Status, actor, reason string, proof *Proof) (Order, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), orderOperationTimeout)
	defer cancel()
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Order{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockOrderCommand(ctx, tx, scope, key); err != nil {
		return Order{}, false, err
	}
	fingerprint := orderFingerprint(shipmentFingerprint(orderID, id, revision, target, actor, reason, proof))
	if replay, found, err := loadOrderReplay(ctx, tx, scope, key, fingerprint); err != nil {
		return Order{}, false, err
	} else if found {
		return replay, true, nil
	}
	value, found, err := loadPostgresOrder(ctx, tx, scope, orderID, true)
	if err != nil {
		return Order{}, false, err
	}
	if !found {
		return Order{}, false, ErrOrderNotFound
	}
	if err := applyShipmentTransition(&value, id, revision, target, actor, reason, proof, service.clock().UTC()); err != nil {
		return Order{}, false, err
	}
	value.Revision++
	value.UpdatedAt = service.clock().UTC()
	value.AllowedActions = orderActions(value)
	if err := persistPostgresOrder(ctx, tx, value, false); err != nil {
		return Order{}, false, err
	}
	if err := queueShipmentRejections(ctx, tx, value); err != nil {
		return Order{}, false, err
	}
	if err := storeOrderReplay(ctx, tx, scope, key, fingerprint, value, value.UpdatedAt); err != nil {
		return Order{}, false, err
	}
	if err := queuePostgresOrderNotification(ctx, tx, value, value.UpdatedAt); err != nil {
		return Order{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Order{}, false, err
	}
	return value, false, nil
}

func persistShipments(ctx context.Context, tx pgx.Tx, value Order) error {
	for _, shipment := range value.Shipments {
		payload, err := json.Marshal(shipment)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO ordering.shipments(id,order_id,tenant_id,country,customer_identity_id,vendor_identity_id,revision,status,state_snapshot,created_at,updated_at)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
 ON CONFLICT(id) DO UPDATE SET revision=EXCLUDED.revision,status=EXCLUDED.status,state_snapshot=EXCLUDED.state_snapshot,updated_at=EXCLUDED.updated_at
 WHERE ordering.shipments.order_id=EXCLUDED.order_id AND ordering.shipments.tenant_id=EXCLUDED.tenant_id AND ordering.shipments.country=EXCLUDED.country AND ordering.shipments.customer_identity_id=EXCLUDED.customer_identity_id AND ordering.shipments.vendor_identity_id=EXCLUDED.vendor_identity_id`, shipment.ID, value.ID, value.scope.TenantID, value.scope.Country, value.scope.CustomerID, shipment.VendorID, shipment.Revision, shipment.Status, payload, shipment.CreatedAt, shipment.UpdatedAt)
		if err != nil {
			return err
		}
	}
	return nil
}

func queueShipmentRejections(ctx context.Context, tx pgx.Tx, value Order) error {
	for _, shipment := range value.Shipments {
		if shipment.Status != StatusRejected {
			continue
		}
		if _, err := tx.Exec(ctx, `INSERT INTO ordering.shipment_rejection_compensations(shipment_id,order_id,tenant_id,country,customer_identity_id,vendor_identity_id,next_attempt_at,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$7) ON CONFLICT(shipment_id) DO NOTHING`, shipment.ID, value.ID, value.scope.TenantID, value.scope.Country, value.scope.CustomerID, shipment.VendorID, shipment.UpdatedAt); err != nil {
			return err
		}
	}
	return nil
}
func (service *PostgresService) ClaimShipmentRejection(ctx context.Context) (ShipmentRejectionIntent, bool, error) {
	if ctx == nil {
		return ShipmentRejectionIntent{}, false, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, orderOperationTimeout)
	defer cancel()
	token := uuid.NewString()
	now := service.clock().UTC()
	value := ShipmentRejectionIntent{Token: token}
	err := service.pool.QueryRow(ctx, `WITH candidate AS (SELECT shipment_id FROM ordering.shipment_rejection_compensations WHERE completed_at IS NULL AND next_attempt_at<=$1 AND (lease_until IS NULL OR lease_until<=$1) ORDER BY next_attempt_at,created_at,shipment_id LIMIT 1 FOR UPDATE SKIP LOCKED)
 UPDATE ordering.shipment_rejection_compensations c SET attempts=attempts+1,lease_token=$2,lease_until=$3 FROM candidate p WHERE c.shipment_id=p.shipment_id
 RETURNING c.order_id::text,c.shipment_id::text,c.tenant_id::text,c.country,c.customer_identity_id::text,c.vendor_identity_id::text,c.attempts`, now, token, now.Add(time.Minute)).Scan(&value.OrderID, &value.ShipmentID, &value.Scope.TenantID, &value.Scope.Country, &value.Scope.CustomerID, &value.VendorID, &value.Attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return ShipmentRejectionIntent{}, false, nil
	}
	return value, err == nil, err
}
func (service *PostgresService) FinishShipmentRejection(ctx context.Context, intent ShipmentRejectionIntent, complete bool) error {
	if ctx == nil {
		return ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, orderOperationTimeout)
	defer cancel()
	now := service.clock().UTC()
	var completedAt any
	if complete {
		completedAt = now
	}
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	value, found, err := loadPostgresOrder(ctx, tx, intent.Scope, intent.OrderID, true)
	if err != nil {
		return err
	}
	if !found {
		return ErrOrderNotFound
	}
	result, err := tx.Exec(ctx, `UPDATE ordering.shipment_rejection_compensations SET completed_at=$1,next_attempt_at=$2,lease_until=NULL,lease_token=NULL WHERE shipment_id=$3 AND order_id=$4 AND tenant_id=$5 AND country=$6 AND customer_identity_id=$7 AND vendor_identity_id=$8 AND lease_token=$9`, completedAt, now.Add(time.Second*time.Duration(1<<min(intent.Attempts, 8))), intent.ShipmentID, intent.OrderID, intent.Scope.TenantID, intent.Scope.Country, intent.Scope.CustomerID, intent.VendorID, intent.Token)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return ErrRevisionConflict
	}
	if complete {
		index := shipmentIndex(value, intent.ShipmentID)
		if index < 0 || value.Shipments[index].VendorID != intent.VendorID || value.Shipments[index].Status != StatusRejected {
			return ErrInvalidTransition
		}
		markShipmentRefund(&value, index, now)
		if err := persistPostgresOrder(ctx, tx, value, false); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
