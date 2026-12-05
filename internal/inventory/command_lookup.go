package inventory

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// FindReservationByCommand is read-only, including after the original expiry.
// It recovers an acknowledged-lost reservation without risking a new reserve.
func (service *PostgresService) FindReservationByCommand(ctx context.Context, scope Scope, key string) (Reservation, bool, error) {
	if ctx == nil || !postgresInventoryScope(scope) || !safeID(key) || len(key) < 16 {
		return Reservation{}, false, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, inventoryOperationTimeout)
	defer cancel()
	var id string
	err := service.pool.QueryRow(ctx, `SELECT id::text FROM inventory.reservations WHERE tenant_id=$1 AND country=$2 AND idempotency_key=$3`, scope.TenantID, scope.Country, key).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Reservation{}, false, nil
	}
	if err != nil {
		return Reservation{}, false, err
	}
	return loadPostgresReservation(ctx, service.pool, scope, id, false)
}
func (service *Service) FindReservationByCommand(ctx context.Context, scope Scope, key string) (Reservation, bool, error) {
	if ctx == nil || !validScope(scope) || !safeID(key) || len(key) < 16 {
		return Reservation{}, false, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return Reservation{}, false, err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	command, found := service.requests[scopeKey(scope)+"\x00"+key]
	if !found {
		return Reservation{}, false, nil
	}
	value, found := service.reservations[command.value.ID]
	if !found || value.TenantID != scope.TenantID || value.Country != scope.Country {
		return Reservation{}, false, ErrReservationNotFound
	}
	return cloneReservation(value), true, nil
}
