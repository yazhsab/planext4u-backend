package wallet

import (
	"context"
	"errors"
	"math"
	"sort"

	"github.com/jackc/pgx/v5"
)

// FullDebitRefund is a read-only attestation from the original scoped points
// ledger. A requested reversal or a caller-provided success flag is not proof.
type FullDebitRefund struct {
	Scope     Scope
	Debit     LedgerEntry
	Reversals []LedgerEntry
}

type DebitRefundAuthority interface {
	VerifyFullDebitRefund(context.Context, Scope, string, string) (FullDebitRefund, error)
}

func ValidFullDebitRefund(value FullDebitRefund, scope Scope, debitID, source string) bool {
	if value.Scope != scope || value.Debit.ID != debitID || value.Debit.Type != EntryDebit || value.Debit.SourceReference != source || value.Debit.DeltaPoints >= 0 || value.Debit.DeltaPoints == math.MinInt64 || len(value.Reversals) == 0 {
		return false
	}
	var total int64
	seen := map[string]bool{}
	for _, entry := range value.Reversals {
		if entry.ID == "" || seen[entry.ID] || entry.Type != EntryReversal || entry.ReversesEntryID != debitID || entry.SourceReference != source || entry.DeltaPoints <= 0 || entry.DeltaPoints > math.MaxInt64-total {
			return false
		}
		seen[entry.ID] = true
		total += entry.DeltaPoints
	}
	return total == -value.Debit.DeltaPoints
}

func (service *PostgresService) VerifyFullDebitRefund(ctx context.Context, scope Scope, debitID, source string) (FullDebitRefund, error) {
	if ctx == nil || !postgresWalletScope(scope) || !walletUUID(debitID) || !safeID(source) {
		return FullDebitRefund{}, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, walletOperationTimeout)
	defer cancel()
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return FullDebitRefund{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	value := FullDebitRefund{Scope: scope}
	value.Debit, err = scanWalletEntry(tx.QueryRow(ctx, `SELECT id::text,entry_type,category,source_reference,COALESCE(reverses_entry_id::text,''),delta_points,balance_after,original_expiry_at,created_at FROM wallet.ledger_entries WHERE id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4`, debitID, scope.TenantID, scope.Country, scope.CustomerID))
	if errors.Is(err, pgx.ErrNoRows) {
		return FullDebitRefund{}, ErrEntryNotFound
	}
	if err != nil {
		return FullDebitRefund{}, err
	}
	var allocated, refunded int64
	if err = tx.QueryRow(ctx, `SELECT COALESCE(sum(allocated_points),0),COALESCE(sum(refunded_points),0) FROM wallet.debit_allocations WHERE debit_entry_id=$1`, debitID).Scan(&allocated, &refunded); err != nil {
		return FullDebitRefund{}, err
	}
	if value.Debit.DeltaPoints >= 0 || value.Debit.DeltaPoints == math.MinInt64 || allocated != -value.Debit.DeltaPoints || refunded != allocated {
		return FullDebitRefund{}, ErrAlreadyReversed
	}
	rows, err := tx.Query(ctx, `SELECT id::text,entry_type,category,source_reference,COALESCE(reverses_entry_id::text,''),delta_points,balance_after,original_expiry_at,created_at FROM wallet.ledger_entries WHERE reverses_entry_id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4 ORDER BY id`, debitID, scope.TenantID, scope.Country, scope.CustomerID)
	if err != nil {
		return FullDebitRefund{}, err
	}
	for rows.Next() {
		entry, err := scanWalletEntry(rows)
		if err != nil {
			rows.Close()
			return FullDebitRefund{}, err
		}
		value.Reversals = append(value.Reversals, entry)
	}
	rows.Close()
	if rows.Err() != nil {
		return FullDebitRefund{}, rows.Err()
	}
	if !ValidFullDebitRefund(value, scope, debitID, source) {
		return FullDebitRefund{}, ErrEntryNotFound
	}
	if err = tx.Commit(ctx); err != nil {
		return FullDebitRefund{}, err
	}
	return value, nil
}

func (service *Service) VerifyFullDebitRefund(ctx context.Context, scope Scope, debitID, source string) (FullDebitRefund, error) {
	if ctx == nil || !validScope(scope) || !safeID(debitID) || !safeID(source) {
		return FullDebitRefund{}, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return FullDebitRefund{}, err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	state := service.accounts[scopeKey(scope)]
	if state == nil {
		return FullDebitRefund{}, ErrEntryNotFound
	}
	value := FullDebitRefund{Scope: scope}
	for _, entry := range state.entries {
		if entry.ID == debitID {
			value.Debit = entry
		}
		if entry.ReversesEntryID == debitID {
			value.Reversals = append(value.Reversals, entry)
		}
	}
	var allocated int64
	for _, allocation := range state.allocations[debitID] {
		if allocation.points < 0 || allocation.points > math.MaxInt64-allocated {
			return FullDebitRefund{}, ErrEntryNotFound
		}
		allocated += allocation.points
	}
	if value.Debit.DeltaPoints >= 0 || value.Debit.DeltaPoints == math.MinInt64 || allocated != -value.Debit.DeltaPoints || state.refunded[debitID] != allocated || !ValidFullDebitRefund(value, scope, debitID, source) {
		return FullDebitRefund{}, ErrEntryNotFound
	}
	sort.Slice(value.Reversals, func(i, j int) bool { return value.Reversals[i].ID < value.Reversals[j].ID })
	for index := range value.Reversals {
		if value.Reversals[index].OriginalExpiryAt != nil {
			expiry := *value.Reversals[index].OriginalExpiryAt
			value.Reversals[index].OriginalExpiryAt = &expiry
		}
	}
	return value, nil
}
