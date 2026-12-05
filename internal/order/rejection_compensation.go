package order

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// RejectionIntent contains only the durable ownership links needed to resume
// compensation. Provider and wallet authority remain in their own services.
type RejectionIntent struct {
	Scope          Scope
	OrderID, Token string
	Attempts       int
}
type RejectionQueue interface {
	ClaimRejection(context.Context) (RejectionIntent, bool, error)
	FinishRejection(context.Context, RejectionIntent, bool) error
}

func queueRejectionCompensation(ctx context.Context, tx pgx.Tx, value Order) error {
	if len(value.Shipments) > 0 || value.Status != StatusRejected {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO ordering.rejection_compensations (order_id,tenant_id,country,customer_identity_id,next_attempt_at,created_at) VALUES ($1,$2,$3,$4,$5,$5) ON CONFLICT (order_id) DO NOTHING`, value.ID, value.scope.TenantID, value.scope.Country, value.scope.CustomerID, value.UpdatedAt)
	return err
}
func (service *PostgresService) ClaimRejection(ctx context.Context) (RejectionIntent, bool, error) {
	token := uuid.NewString()
	now := service.clock().UTC()
	value := RejectionIntent{Token: token}
	err := service.pool.QueryRow(ctx, `WITH candidate AS (
 SELECT order_id FROM ordering.rejection_compensations WHERE completed_at IS NULL AND next_attempt_at<=$1 AND (lease_until IS NULL OR lease_until<=$1) ORDER BY next_attempt_at,created_at LIMIT 1 FOR UPDATE SKIP LOCKED)
 UPDATE ordering.rejection_compensations c SET attempts=attempts+1,lease_token=$2,lease_until=$3 FROM candidate p WHERE c.order_id=p.order_id
 RETURNING c.order_id::text,c.tenant_id::text,c.country,c.customer_identity_id::text,c.attempts`, now, token, now.Add(time.Minute)).Scan(&value.OrderID, &value.Scope.TenantID, &value.Scope.Country, &value.Scope.CustomerID, &value.Attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return RejectionIntent{}, false, nil
	}
	return value, err == nil, err
}
func (service *PostgresService) FinishRejection(ctx context.Context, intent RejectionIntent, complete bool) error {
	now := service.clock().UTC()
	var completedAt any
	if complete {
		completedAt = now
	}
	delay := time.Second * time.Duration(1<<min(intent.Attempts, 8))
	result, err := service.pool.Exec(ctx, `UPDATE ordering.rejection_compensations SET completed_at=$1,next_attempt_at=$2,lease_until=NULL,lease_token=NULL WHERE order_id=$3 AND tenant_id=$4 AND country=$5 AND customer_identity_id=$6 AND lease_token=$7`, completedAt, now.Add(delay), intent.OrderID, intent.Scope.TenantID, intent.Scope.Country, intent.Scope.CustomerID, intent.Token)
	if err == nil && result.RowsAffected() != 1 {
		return ErrRevisionConflict
	}
	return err
}

// The memory implementation is used only by local fixtures. It uses the same
// pending/lease semantics as PostgreSQL so recovery tests exercise the boundary.
type memoryRejection struct {
	intent           RejectionIntent
	due, leasedUntil time.Time
	complete         bool
}

func (service *Service) queueRejectionLocked(value Order) {
	if len(value.Shipments) > 0 || value.Status != StatusRejected {
		return
	}
	if _, exists := service.rejections[value.ID]; !exists {
		service.rejections[value.ID] = memoryRejection{intent: RejectionIntent{Scope: value.scope, OrderID: value.ID}, due: value.UpdatedAt}
	}
}
func (service *Service) ClaimRejection(ctx context.Context) (RejectionIntent, bool, error) {
	if err := ctx.Err(); err != nil {
		return RejectionIntent{}, false, err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	now := service.clock().UTC()
	for id, record := range service.rejections {
		if record.complete || record.due.After(now) || record.leasedUntil.After(now) {
			continue
		}
		record.intent.Token = uuid.NewString()
		record.intent.Attempts++
		record.leasedUntil = now.Add(time.Minute)
		service.rejections[id] = record
		return record.intent, true, nil
	}
	return RejectionIntent{}, false, nil
}
func (service *Service) FinishRejection(ctx context.Context, intent RejectionIntent, complete bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	record, exists := service.rejections[intent.OrderID]
	if !exists || record.intent.Token != intent.Token || record.intent.Scope != intent.Scope {
		return ErrRevisionConflict
	}
	record.complete = complete
	record.intent.Token = ""
	record.leasedUntil = time.Time{}
	record.due = service.clock().UTC().Add(time.Second * time.Duration(1<<min(intent.Attempts, 8)))
	service.rejections[intent.OrderID] = record
	return nil
}
