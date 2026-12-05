package adreconciliation

import (
	"context"
	"errors"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	NettingIncoming = "INCOMING"
	NettingOutgoing = "OUTGOING"
)

var nettingLineID = regexp.MustCompile(`^[a-f0-9]{64}$`)

type NettingHistoryRequest struct {
	TenantID, CountryCode, ReceiptChangeID, Direction, BeforeID string
	Limit                                                       int
}

type NettingHistoryLine struct {
	ID, NettingChangeID, OriginalChangeID, Currency string
	SettlementKind                                  string
	AmountMinor                                     int64
	FinalizedAt, RecordedAt                         time.Time
}

// The opaque line ID is stable across restores and does not disclose provider
// references. Both ends are independently scoped, including cursor lookup.
const nettingHistoryScope = `WITH recoveries AS (
 SELECT netting_change_id AS settlement_change_id,'CASH_NETTING'::text AS settlement_kind,original_change_id,reference,amount_minor,finalized_at
 FROM configuration.advertising_cash_netting_deductions
 UNION ALL SELECT settlement_change_id,settlement_kind,original_change_id,reference,amount_minor,finalized_at FROM configuration.advertising_zero_cash_recoveries
 UNION ALL SELECT settlement_change_id,'SPLIT_CREDIT_SETTLEMENT',original_change_id,reference,amount_minor,finalized_at FROM configuration.advertising_split_credit_recoveries
), headers AS (
 SELECT change_id,recorded_at FROM configuration.advertising_cash_nettings
 UNION ALL SELECT change_id,recorded_at FROM configuration.advertising_zero_cash_settlements
 UNION ALL SELECT change_id,recorded_at FROM configuration.advertising_split_credit_settlements
), scoped AS (
 SELECT encode(sha256(convert_to(d.settlement_change_id||E'\n'||d.reference,'UTF8')),'hex') AS id,
 d.settlement_change_id AS netting_change_id,d.original_change_id,c.currency,d.amount_minor,d.finalized_at,n.recorded_at,d.settlement_kind
 FROM recoveries d JOIN headers n ON n.change_id=d.settlement_change_id
 JOIN configuration.advertising_accounting_receipts c ON c.change_id=d.settlement_change_id
 JOIN configuration.advertising_accounting_receipts o ON o.change_id=d.original_change_id
 WHERE c.tenant_id=$1 AND c.country_code=$2 AND o.tenant_id=$1 AND o.country_code=$2
 AND(c.provider,c.publisher_id,c.settlement_account_id,c.currency,c.publisher_authority_id,c.account_authority_id)
 =(o.provider,o.publisher_id,o.settlement_account_id,o.currency,o.publisher_authority_id,o.account_authority_id)
 AND($4='INCOMING' AND d.settlement_change_id=$3 OR $4='OUTGOING' AND d.original_change_id=$3)
) `

// ListNetting remains available with new reconciliation disabled. It returns
// only published operation IDs, exact amounts and timestamps; source references,
// account aliases, signatures and evidence bodies stay private.
func (s *Service) ListNetting(ctx context.Context, r NettingHistoryRequest, guard Guard) ([]NettingHistoryLine, error) {
	if guard == nil {
		return nil, ErrForbidden
	}
	if !validScope(r.TenantID, r.CountryCode) || !ValidChangeID(r.ReceiptChangeID) ||
		(r.Direction != NettingIncoming && r.Direction != NettingOutgoing) ||
		(r.BeforeID != "" && !nettingLineID.MatchString(r.BeforeID)) || r.Limit < 1 || r.Limit > 100 {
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
	var exists bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM configuration.advertising_accounting_receipts
		WHERE change_id=$1 AND tenant_id=$2 AND country_code=$3)`, r.ReceiptChangeID, r.TenantID, r.CountryCode).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrNotFound
	}
	var before *time.Time
	if r.BeforeID != "" {
		var at time.Time
		err = tx.QueryRow(ctx, nettingHistoryScope+`SELECT recorded_at FROM scoped WHERE id=$5`,
			r.TenantID, r.CountryCode, r.ReceiptChangeID, r.Direction, r.BeforeID).Scan(&at)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrInvalid
		}
		if err != nil {
			return nil, err
		}
		before = &at
	}
	rows, err := tx.Query(ctx, nettingHistoryScope+`SELECT id,netting_change_id,original_change_id,currency,amount_minor,finalized_at,recorded_at,settlement_kind
		FROM scoped WHERE ($5::timestamptz IS NULL OR (recorded_at,id)<($5,$6)) ORDER BY recorded_at DESC,id DESC LIMIT $7`,
		r.TenantID, r.CountryCode, r.ReceiptChangeID, r.Direction, before, r.BeforeID, r.Limit)
	if err != nil {
		return nil, err
	}
	result := []NettingHistoryLine{}
	for rows.Next() {
		var line NettingHistoryLine
		if err = rows.Scan(&line.ID, &line.NettingChangeID, &line.OriginalChangeID, &line.Currency, &line.AmountMinor, &line.FinalizedAt, &line.RecordedAt, &line.SettlementKind); err != nil {
			rows.Close()
			return nil, err
		}
		result = append(result, line)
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
