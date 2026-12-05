package order

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type ReturnRecoveryIntent struct {
	Scope                    Scope
	OrderID, ReturnID, Token string
	Attempts                 int
}
type ReturnRecoveryQueue interface {
	ClaimReturnRecovery(context.Context) (ReturnRecoveryIntent, bool, error)
	FinishReturnRecovery(context.Context, ReturnRecoveryIntent, bool) error
}
type memoryReturnRecovery struct {
	intent           ReturnRecoveryIntent
	due, leasedUntil time.Time
	complete         bool
}

func FindReturnCase(value Order, id string) (ReturnCase, bool) {
	if value.Return != nil && value.Return.ID == id {
		return cloneReturnCase(*value.Return), true
	}
	for _, c := range value.Returns {
		if c.ID == id {
			return cloneReturnCase(c), true
		}
	}
	return ReturnCase{}, false
}

func queueReturnRecovery(ctx context.Context, tx pgx.Tx, value Order) error {
	if value.Return == nil || value.Return.Status != StatusReturnApproved {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO ordering.return_compensations(return_id,order_id,tenant_id,country,customer_identity_id,next_attempt_at,created_at) VALUES($1,$2,$3,$4,$5,$6,$6) ON CONFLICT(return_id) DO NOTHING`, value.Return.ID, value.ID, value.scope.TenantID, value.scope.Country, value.scope.CustomerID, value.UpdatedAt)
	return err
}
func (service *PostgresService) ClaimReturnRecovery(ctx context.Context) (ReturnRecoveryIntent, bool, error) {
	if ctx == nil {
		return ReturnRecoveryIntent{}, false, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, orderOperationTimeout)
	defer cancel()
	now := service.clock().UTC()
	value := ReturnRecoveryIntent{Token: uuid.NewString()}
	err := service.pool.QueryRow(ctx, `WITH candidate AS (SELECT return_id FROM ordering.return_compensations WHERE completed_at IS NULL AND next_attempt_at<=$1 AND (lease_until IS NULL OR lease_until<=$1) ORDER BY next_attempt_at,created_at,return_id LIMIT 1 FOR UPDATE SKIP LOCKED)
 UPDATE ordering.return_compensations c SET attempts=attempts+1,lease_token=$2,lease_until=$3 FROM candidate p WHERE c.return_id=p.return_id RETURNING c.return_id::text,c.order_id::text,c.tenant_id::text,c.country,c.customer_identity_id::text,c.attempts`, now, value.Token, now.Add(time.Minute)).Scan(&value.ReturnID, &value.OrderID, &value.Scope.TenantID, &value.Scope.Country, &value.Scope.CustomerID, &value.Attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return ReturnRecoveryIntent{}, false, nil
	}
	return value, err == nil, err
}
func (service *PostgresService) FinishReturnRecovery(ctx context.Context, intent ReturnRecoveryIntent, complete bool) error {
	if ctx == nil {
		return ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, orderOperationTimeout)
	defer cancel()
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
	c, found := FindReturnCase(value, intent.ReturnID)
	if !found {
		return ErrReturnNotFound
	}
	if complete && c.Status != StatusRefunded {
		return ErrInvalidTransition
	}
	now := service.clock().UTC()
	var completedAt any
	if complete {
		completedAt = now
	}
	result, err := tx.Exec(ctx, `UPDATE ordering.return_compensations SET completed_at=$1,next_attempt_at=$2,lease_until=NULL,lease_token=NULL WHERE return_id=$3 AND order_id=$4 AND tenant_id=$5 AND country=$6 AND customer_identity_id=$7 AND lease_token=$8`, completedAt, now.Add(time.Second*time.Duration(1<<min(intent.Attempts, 8))), intent.ReturnID, intent.OrderID, intent.Scope.TenantID, intent.Scope.Country, intent.Scope.CustomerID, intent.Token)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return ErrRevisionConflict
	}
	return tx.Commit(ctx)
}

func (service *Service) queueReturnRecoveryLocked(value Order) {
	if value.Return == nil || value.Return.Status != StatusReturnApproved {
		return
	}
	if _, exists := service.returnRecoveries[value.Return.ID]; !exists {
		service.returnRecoveries[value.Return.ID] = memoryReturnRecovery{intent: ReturnRecoveryIntent{Scope: value.scope, OrderID: value.ID, ReturnID: value.Return.ID}, due: value.UpdatedAt}
	}
}
func (service *Service) ClaimReturnRecovery(ctx context.Context) (ReturnRecoveryIntent, bool, error) {
	if ctx == nil {
		return ReturnRecoveryIntent{}, false, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return ReturnRecoveryIntent{}, false, err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	now := service.clock().UTC()
	for id, record := range service.returnRecoveries {
		if record.complete || record.due.After(now) || record.leasedUntil.After(now) {
			continue
		}
		record.intent.Token = uuid.NewString()
		record.intent.Attempts++
		record.leasedUntil = now.Add(time.Minute)
		service.returnRecoveries[id] = record
		return record.intent, true, nil
	}
	return ReturnRecoveryIntent{}, false, nil
}
func (service *Service) FinishReturnRecovery(ctx context.Context, intent ReturnRecoveryIntent, complete bool) error {
	if ctx == nil {
		return ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	record, exists := service.returnRecoveries[intent.ReturnID]
	if !exists || record.intent.Token != intent.Token || record.intent.Scope != intent.Scope || record.intent.OrderID != intent.OrderID {
		return ErrRevisionConflict
	}
	value, found := service.orders[intent.OrderID]
	if !found || value.scope != intent.Scope {
		return ErrOrderNotFound
	}
	c, found := FindReturnCase(value, intent.ReturnID)
	if !found {
		return ErrReturnNotFound
	}
	if complete && c.Status != StatusRefunded {
		return ErrInvalidTransition
	}
	record.complete = complete
	record.intent.Token = ""
	record.leasedUntil = time.Time{}
	record.due = service.clock().UTC().Add(time.Second * time.Duration(1<<min(intent.Attempts, 8)))
	service.returnRecoveries[intent.ReturnID] = record
	return nil
}
