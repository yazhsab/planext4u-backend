package order

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
)

// StagedOrders lets checkout persist its process and stock outcome before
// publishing a vendor-visible order, including cash-on-delivery orders.
type StagedOrders interface {
	CreatePending(Scope, string, CheckoutSnapshot) (Order, bool, error)
	FindByCreationCommand(Scope, string) (Order, bool, error)
}

func (service *Service) FindByCreationCommand(scope Scope, key string) (Order, bool, error) {
	if !validScope(scope) || !safeID(key) || len(key) < 16 {
		return Order{}, false, ErrInvalidRequest
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	receipt, found := service.requests[scopeKey(scope)+"\x00"+key]
	if !found {
		return Order{}, false, nil
	}
	if !creationReceipt(receipt.value) {
		return Order{}, false, ErrIdempotencyConflict
	}
	value, found := service.orders[receipt.value.ID]
	if !found || value.scope != scope {
		return Order{}, false, ErrOrderNotFound
	}
	return cloneOrder(value), true, nil
}
func (service *PostgresService) FindByCreationCommand(scope Scope, key string) (Order, bool, error) {
	if !postgresOrderScope(scope) || !safeID(key) || len(key) < 16 {
		return Order{}, false, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(context.Background(), orderOperationTimeout)
	defer cancel()
	var payload []byte
	err := service.pool.QueryRow(ctx, `SELECT response_payload FROM ordering.idempotency_records WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND idempotency_key=$4`, scope.TenantID, scope.Country, scope.CustomerID, key).Scan(&payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return Order{}, false, nil
	}
	if err != nil {
		return Order{}, false, err
	}
	var receipt Order
	if json.Unmarshal(payload, &receipt) != nil || !creationReceipt(receipt) {
		return Order{}, false, ErrIdempotencyConflict
	}
	value, found, err := loadPostgresOrder(ctx, service.pool, scope, receipt.ID, false)
	if err != nil {
		return Order{}, false, err
	}
	if !found {
		return Order{}, false, ErrOrderNotFound
	}
	return value, true, nil
}
func creationReceipt(value Order) bool {
	return value.Revision == 1 && len(value.Timeline) == 1 && value.Timeline[0].Actor == "PLATFORM" && (value.Status == StatusPendingPayment || value.Status == StatusPlaced) && value.Return == nil && value.Proof == nil
}
