package order

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// CancellationIntent contains only the durable ownership links needed to resume
// compensation. Provider and wallet authority remain in their own services.
type CancellationIntent struct {
	Scope          Scope
	OrderID, Token string
	Attempts       int
}
type CancellationQueue interface {
	ClaimCancellation(context.Context) (CancellationIntent, bool, error)
	FinishCancellation(context.Context, CancellationIntent, bool) error
}

func queueCancellationCompensation(ctx context.Context, tx pgx.Tx, value Order) error {
	if value.Status != StatusCancelRequested {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO ordering.cancellation_compensations (order_id,tenant_id,country,customer_identity_id,next_attempt_at,created_at) VALUES ($1,$2,$3,$4,$5,$5) ON CONFLICT (order_id) DO NOTHING`, value.ID, value.scope.TenantID, value.scope.Country, value.scope.CustomerID, value.UpdatedAt)
	return err
}
func (service *PostgresService) ClaimCancellation(ctx context.Context) (CancellationIntent, bool, error) {
	if ctx == nil {
		return CancellationIntent{}, false, ErrInvalidRequest
	}
	token := uuid.NewString()
	now := service.clock().UTC()
	value := CancellationIntent{Token: token}
	err := service.pool.QueryRow(ctx, `WITH candidate AS (
 SELECT order_id FROM ordering.cancellation_compensations WHERE completed_at IS NULL AND next_attempt_at<=$1 AND (lease_until IS NULL OR lease_until<=$1) ORDER BY next_attempt_at,created_at LIMIT 1 FOR UPDATE SKIP LOCKED)
 UPDATE ordering.cancellation_compensations c SET attempts=attempts+1,lease_token=$2,lease_until=$3 FROM candidate p WHERE c.order_id=p.order_id
 RETURNING c.order_id::text,c.tenant_id::text,c.country,c.customer_identity_id::text,c.attempts`, now, token, now.Add(time.Minute)).Scan(&value.OrderID, &value.Scope.TenantID, &value.Scope.Country, &value.Scope.CustomerID, &value.Attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return CancellationIntent{}, false, nil
	}
	return value, err == nil, err
}
func (service *PostgresService) FinishCancellation(ctx context.Context, intent CancellationIntent, complete bool) error {
	if ctx == nil {
		return ErrInvalidRequest
	}
	if complete {
		value, err := service.Get(intent.Scope, intent.OrderID)
		if err != nil {
			return err
		}
		if value.Status != StatusCancelled {
			return ErrInvalidTransition
		}
	}
	now := service.clock().UTC()
	var completedAt any
	if complete {
		completedAt = now
	}
	delay := time.Second * time.Duration(1<<min(intent.Attempts, 8))
	result, err := service.pool.Exec(ctx, `UPDATE ordering.cancellation_compensations SET completed_at=$1,next_attempt_at=$2,lease_until=NULL,lease_token=NULL WHERE order_id=$3 AND tenant_id=$4 AND country=$5 AND customer_identity_id=$6 AND lease_token=$7`, completedAt, now.Add(delay), intent.OrderID, intent.Scope.TenantID, intent.Scope.Country, intent.Scope.CustomerID, intent.Token)
	if err == nil && result.RowsAffected() != 1 {
		return ErrRevisionConflict
	}
	return err
}

// The memory implementation is used only by local fixtures. It uses the same
// pending/lease semantics as PostgreSQL so recovery tests exercise the boundary.
type memoryCancellation struct {
	intent           CancellationIntent
	due, leasedUntil time.Time
	complete         bool
}

func (service *Service) queueCancellationLocked(value Order) {
	if value.Status != StatusCancelRequested {
		return
	}
	if _, exists := service.cancellations[value.ID]; !exists {
		service.cancellations[value.ID] = memoryCancellation{intent: CancellationIntent{Scope: value.scope, OrderID: value.ID}, due: value.UpdatedAt}
	}
}
func (service *Service) ClaimCancellation(ctx context.Context) (CancellationIntent, bool, error) {
	if ctx == nil {
		return CancellationIntent{}, false, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return CancellationIntent{}, false, err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	now := service.clock().UTC()
	for id, record := range service.cancellations {
		if record.complete || record.due.After(now) || record.leasedUntil.After(now) {
			continue
		}
		record.intent.Token = uuid.NewString()
		record.intent.Attempts++
		record.leasedUntil = now.Add(time.Minute)
		service.cancellations[id] = record
		return record.intent, true, nil
	}
	return CancellationIntent{}, false, nil
}
func (service *Service) FinishCancellation(ctx context.Context, intent CancellationIntent, complete bool) error {
	if ctx == nil {
		return ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	record, exists := service.cancellations[intent.OrderID]
	if !exists || record.intent.Token != intent.Token || record.intent.Scope != intent.Scope {
		return ErrRevisionConflict
	}
	value, found := service.orders[intent.OrderID]
	if !found || value.scope != intent.Scope {
		return ErrOrderNotFound
	}
	if complete && value.Status != StatusCancelled {
		return ErrInvalidTransition
	}
	record.complete = complete
	record.intent.Token = ""
	record.leasedUntil = time.Time{}
	record.due = service.clock().UTC().Add(time.Second * time.Duration(1<<min(intent.Attempts, 8)))
	service.cancellations[intent.OrderID] = record
	return nil
}
