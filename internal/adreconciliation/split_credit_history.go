package adreconciliation

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// SplitCreditSummary contains only operator-safe accounting facts. Neither the
// complete private evidence bodies nor any publisher/bank references are read.
type SplitCreditSummary struct {
	ChangeID, Provider, Currency                         string
	CashAmountMinor, GrossAmountMinor, RemainingMinor    int64
	CreditCount                                          int
	PublisherFinalizedAt, AccountFinalizedAt, RecordedAt time.Time
}

func (s *Service) ListSplitCredits(ctx context.Context, tenant, country, before string, limit int, guard Guard) ([]SplitCreditSummary, error) {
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
	var beforeAt *time.Time
	if before != "" {
		var at time.Time
		err = tx.QueryRow(ctx, `SELECT recorded_at FROM configuration.advertising_split_credit_settlements WHERE change_id=$1 AND tenant_id=$2 AND country_code=$3`, before, tenant, country).Scan(&at)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrInvalid
		}
		if err != nil {
			return nil, err
		}
		beforeAt = &at
	}
	rows, err := tx.Query(ctx, `SELECT s.change_id,s.provider,s.currency,s.cash_amount_minor,s.gross_amount_minor,b.remaining_minor,
 jsonb_array_length(s.account_claims->'credits'),s.publisher_finalized_at,s.account_finalized_at,s.recorded_at
 FROM configuration.advertising_split_credit_settlements s JOIN configuration.advertising_cash_receipt_balances b ON b.original_change_id=s.change_id
 WHERE s.tenant_id=$1 AND s.country_code=$2 AND ($3::timestamptz IS NULL OR(s.recorded_at,s.change_id)<($3,$4))
 ORDER BY s.recorded_at DESC,s.change_id DESC LIMIT $5`, tenant, country, beforeAt, before, limit)
	if err != nil {
		return nil, err
	}
	result := []SplitCreditSummary{}
	for rows.Next() {
		var v SplitCreditSummary
		if err = rows.Scan(&v.ChangeID, &v.Provider, &v.Currency, &v.CashAmountMinor, &v.GrossAmountMinor, &v.RemainingMinor, &v.CreditCount, &v.PublisherFinalizedAt, &v.AccountFinalizedAt, &v.RecordedAt); err != nil {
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

type SplitCreditHistoryRequest struct {
	TenantID, CountryCode, SettlementChangeID, BeforeID string
	Limit                                               int
}

type SplitBankCredit struct {
	ID, SettlementChangeID, Currency string
	AmountMinor                      int64
	SettledAt                        time.Time
}

const splitBankCreditHistory = `WITH scoped AS(
 SELECT encode(sha256(convert_to(b.settlement_change_id||E'\n'||b.transfer_reference,'UTF8')),'hex') AS id,
 b.settlement_change_id,s.currency,b.amount_minor,b.settled_at
 FROM configuration.advertising_split_bank_credits b JOIN configuration.advertising_split_credit_settlements s ON s.change_id=b.settlement_change_id
 WHERE s.tenant_id=$1 AND s.country_code=$2 AND s.change_id=$3
) `

// ListSplitBankCredits returns each actual movement with a stable opaque ID;
// the bundle confirmation is never presented as an aggregate bank movement.
func (s *Service) ListSplitBankCredits(ctx context.Context, r SplitCreditHistoryRequest, guard Guard) ([]SplitBankCredit, error) {
	if guard == nil {
		return nil, ErrForbidden
	}
	if !validScope(r.TenantID, r.CountryCode) || !ValidChangeID(r.SettlementChangeID) || (r.BeforeID != "" && !nettingLineID.MatchString(r.BeforeID)) || r.Limit < 1 || r.Limit > 100 {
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
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM configuration.advertising_split_credit_settlements WHERE change_id=$1 AND tenant_id=$2 AND country_code=$3)`, r.SettlementChangeID, r.TenantID, r.CountryCode).Scan(&found); err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrNotFound
	}
	var beforeAt *time.Time
	if r.BeforeID != "" {
		var at time.Time
		err = tx.QueryRow(ctx, splitBankCreditHistory+`SELECT settled_at FROM scoped WHERE id=$4`, r.TenantID, r.CountryCode, r.SettlementChangeID, r.BeforeID).Scan(&at)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrInvalid
		}
		if err != nil {
			return nil, err
		}
		beforeAt = &at
	}
	rows, err := tx.Query(ctx, splitBankCreditHistory+`SELECT id,settlement_change_id,currency,amount_minor,settled_at FROM scoped
 WHERE($4::timestamptz IS NULL OR(settled_at,id)<($4,$5)) ORDER BY settled_at DESC,id DESC LIMIT $6`, r.TenantID, r.CountryCode, r.SettlementChangeID, beforeAt, r.BeforeID, r.Limit)
	if err != nil {
		return nil, err
	}
	result := []SplitBankCredit{}
	for rows.Next() {
		var v SplitBankCredit
		if err = rows.Scan(&v.ID, &v.SettlementChangeID, &v.Currency, &v.AmountMinor, &v.SettledAt); err != nil {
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
