package payment

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// FindPaymentByCommand never initializes or retries a provider operation. The
// durable row can be found even when the original provider response was lost.
func (service *PostgresService) FindPaymentByCommand(ctx context.Context, scope Scope, key string) (Payment, bool, error) {
	if ctx == nil || !postgresPaymentScope(scope) || !safeID(key) || len(key) < 16 {
		return Payment{}, false, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, paymentOperationTimeout)
	defer cancel()
	var id string
	err := service.pool.QueryRow(ctx, `SELECT id::text FROM payment.payments WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND idempotency_key=$4`, scope.TenantID, scope.Country, scope.CustomerID, key).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Payment{}, false, nil
	}
	if err != nil {
		return Payment{}, false, err
	}
	return loadPostgresPayment(ctx, service.pool, scope, id, false)
}
func (service *Service) FindPaymentByCommand(ctx context.Context, scope Scope, key string) (Payment, bool, error) {
	if ctx == nil || !validScope(scope) || !safeID(key) || len(key) < 16 {
		return Payment{}, false, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return Payment{}, false, err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	command, found := service.requests[scopeKey(scope)+"\x00"+key]
	if !found {
		return Payment{}, false, nil
	}
	value, found := service.payments[command.value.ID]
	if !found || value.scope != scope {
		return Payment{}, false, ErrPaymentNotFound
	}
	return clonePayment(value), true, nil
}
