package adreconciliation

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

type SplitDebitHistoryRequest struct {
	TenantID, CountryCode, OriginalChangeID, BeforeChangeID string
	Limit                                                   int
}

// SplitCreditDebitSummary exposes the same opaque credit identity as the
// original credit inventory. Raw source references and capacity claims remain
// private, including when execution is paused or the source is unavailable.
type SplitCreditDebitSummary struct {
	ChangeID, OriginalChangeID, OriginalCreditID, Provider, Currency string
	AmountMinor                                                      int64
	PublisherFinalizedAt, BankSettledAt, RecordedAt                  time.Time
}

func (s *Service) ListSplitCreditAdjustments(ctx context.Context, r SplitDebitHistoryRequest, guard Guard) ([]SplitCreditDebitSummary, error) {
	if guard == nil {
		return nil, ErrForbidden
	}
	if !validScope(r.TenantID, r.CountryCode) || !ValidChangeID(r.OriginalChangeID) || (r.BeforeChangeID != "" && !ValidChangeID(r.BeforeChangeID)) || r.Limit < 1 || r.Limit > 100 {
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
	var found bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM configuration.advertising_split_credit_settlements WHERE change_id=$1 AND tenant_id=$2 AND country_code=$3)`, r.OriginalChangeID, r.TenantID, r.CountryCode).Scan(&found); err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrNotFound
	}
	var beforeAt *time.Time
	if r.BeforeChangeID != "" {
		var at time.Time
		err = tx.QueryRow(ctx, `SELECT recorded_at FROM configuration.advertising_split_credit_adjustments WHERE change_id=$1 AND tenant_id=$2 AND country_code=$3 AND original_change_id=$4`, r.BeforeChangeID, r.TenantID, r.CountryCode, r.OriginalChangeID).Scan(&at)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrInvalid
		}
		if err != nil {
			return nil, err
		}
		beforeAt = &at
	}
	rows, err := tx.Query(ctx, `SELECT change_id,original_change_id,
 encode(sha256(convert_to(original_change_id||E'\n'||original_transfer_reference,'UTF8')),'hex'),provider,currency,amount_minor,remittance_finalized_at,bank_settled_at,recorded_at
 FROM configuration.advertising_split_credit_adjustments
 WHERE tenant_id=$1 AND country_code=$2 AND original_change_id=$3
 AND($4::timestamptz IS NULL OR(recorded_at,change_id)<($4,$5))
 ORDER BY recorded_at DESC,change_id DESC LIMIT $6`, r.TenantID, r.CountryCode, r.OriginalChangeID, beforeAt, r.BeforeChangeID, r.Limit)
	if err != nil {
		return nil, err
	}
	result := []SplitCreditDebitSummary{}
	for rows.Next() {
		var v SplitCreditDebitSummary
		if err = rows.Scan(&v.ChangeID, &v.OriginalChangeID, &v.OriginalCreditID, &v.Provider, &v.Currency, &v.AmountMinor, &v.PublisherFinalizedAt, &v.BankSettledAt, &v.RecordedAt); err != nil {
			rows.Close()
			return nil, err
		}
		result = append(result, v)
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
	return result, nil
}
