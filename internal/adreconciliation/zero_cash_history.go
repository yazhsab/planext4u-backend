package adreconciliation

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

type ZeroCashBalance struct {
	ZeroCashReceipt
	RemainingMinor int64
}

// ListZeroCash keeps final no-transfer earnings distinct from collected cash.
// Every page and cursor is scoped by the current tenant/country authority.
func (s *Service) ListZeroCash(ctx context.Context, tenant, country, before string, limit int, guard Guard) ([]ZeroCashBalance, error) {
	if guard == nil {
		return nil, ErrForbidden
	}
	if !validScope(tenant, country) || (before != "" && !ValidChangeID(before)) || limit < 1 || limit > 100 {
		return nil, ErrInvalid
	}
	if s == nil || s.pool == nil {
		return nil, ErrUnavailable
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err = guard(ctx, tx); err != nil {
		return nil, err
	}
	var cursor *time.Time
	if before != "" {
		var at time.Time
		err = tx.QueryRow(ctx, `SELECT recorded_at FROM configuration.advertising_zero_cash_settlements WHERE change_id=$1 AND tenant_id=$2 AND country_code=$3`, before, tenant, country).Scan(&at)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrInvalid
		}
		if err != nil {
			return nil, err
		}
		cursor = &at
	}
	rows, err := tx.Query(ctx, `SELECT `+zeroCashColumns+`,b.remaining_minor FROM configuration.advertising_zero_cash_settlements z
 JOIN configuration.advertising_cash_receipt_balances b ON b.original_change_id=z.change_id
 WHERE z.tenant_id=$1 AND z.country_code=$2 AND ($3::timestamptz IS NULL OR(z.recorded_at,z.change_id)<($3,$4))
 ORDER BY z.recorded_at DESC,z.change_id DESC LIMIT $5`, tenant, country, cursor, before, limit)
	if err != nil {
		return nil, err
	}
	items := []ZeroCashBalance{}
	for rows.Next() {
		var remaining int64
		r, _, scanErr := scanZeroCash(rows, &remaining)
		if scanErr != nil {
			rows.Close()
			return nil, scanErr
		}
		items = append(items, ZeroCashBalance{r, remaining})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if err = guard(ctx, tx); err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return items, nil
}
