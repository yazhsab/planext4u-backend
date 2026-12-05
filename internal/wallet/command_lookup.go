package wallet

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// FindDebitByCommand looks up an immutable redemption receipt without creating
// another debit. It is safe to use after checkout's authorization window ends.
func (service *PostgresService) FindDebitByCommand(ctx context.Context, scope Scope, key string) (LedgerEntry, bool, error) {
	if ctx == nil || !postgresWalletScope(scope) || !safeID(key) || len(key) < 16 {
		return LedgerEntry{}, false, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, walletOperationTimeout)
	defer cancel()
	value, err := scanWalletEntry(service.pool.QueryRow(ctx, `SELECT id::text,entry_type,category,source_reference,COALESCE(reverses_entry_id::text,''),delta_points,balance_after,original_expiry_at,created_at FROM wallet.ledger_entries WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND idempotency_key=$4 AND entry_type='DEBIT'`, scope.TenantID, scope.Country, scope.CustomerID, key))
	if errors.Is(err, pgx.ErrNoRows) {
		return LedgerEntry{}, false, nil
	}
	if err != nil {
		return LedgerEntry{}, false, err
	}
	return value, true, nil
}
func (service *Service) FindDebitByCommand(ctx context.Context, scope Scope, key string) (LedgerEntry, bool, error) {
	if ctx == nil || !validScope(scope) || !safeID(key) || len(key) < 16 {
		return LedgerEntry{}, false, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return LedgerEntry{}, false, err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	value, found := service.requests[scopeKey(scope)+"\x00"+key]
	if !found || value.entry.Type != EntryDebit {
		return LedgerEntry{}, false, nil
	}
	return value.entry, true, nil
}

// FindCreditByCommand returns an existing immutable receipt even after its lot
// expired. Recovery must not mint a replacement or extend the original expiry.
func (service *PostgresService) FindCreditByCommand(ctx context.Context, scope Scope, key string) (LedgerEntry, bool, error) {
	if ctx == nil || !postgresWalletScope(scope) || !safeID(key) || len(key) < 16 {
		return LedgerEntry{}, false, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, walletOperationTimeout)
	defer cancel()
	value, err := scanWalletEntry(service.pool.QueryRow(ctx, `SELECT id::text,entry_type,category,source_reference,COALESCE(reverses_entry_id::text,''),delta_points,balance_after,original_expiry_at,created_at FROM wallet.ledger_entries WHERE tenant_id=$1 AND country=$2 AND customer_identity_id=$3 AND idempotency_key=$4 AND entry_type='CREDIT'`, scope.TenantID, scope.Country, scope.CustomerID, key))
	if errors.Is(err, pgx.ErrNoRows) {
		return LedgerEntry{}, false, nil
	}
	return value, err == nil, err
}
func (service *Service) FindCreditByCommand(ctx context.Context, scope Scope, key string) (LedgerEntry, bool, error) {
	if ctx == nil || !validScope(scope) || !safeID(key) || len(key) < 16 {
		return LedgerEntry{}, false, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return LedgerEntry{}, false, err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	value, found := service.requests[scopeKey(scope)+"\x00"+key]
	if !found || value.entry.Type != EntryCredit {
		return LedgerEntry{}, false, nil
	}
	entry := value.entry
	if entry.OriginalExpiryAt != nil {
		expiry := *entry.OriginalExpiryAt
		entry.OriginalExpiryAt = &expiry
	}
	return entry, true, nil
}
